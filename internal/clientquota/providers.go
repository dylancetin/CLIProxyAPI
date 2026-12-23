package clientquota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var errNoAccessToken = errors.New("credential has no access token")

const (
	// maxWindowsPerAccount caps the windows reported for one account so an
	// unexpectedly long upstream limits list cannot bloat the response.
	maxWindowsPerAccount = 8

	// maxScopedNameRunes caps the model display name used in scoped labels.
	maxScopedNameRunes = 64

	// scopedWindowKind is the upstream kind of a weekly limit on one model. Its
	// window ID appends ":" and the model name slug, or "#" and a position when
	// the name has no ID-safe characters.
	scopedWindowKind = "weekly_scoped"
)

// getUsage performs one upstream usage GET and returns the body of a 2xx response.
func getUsage(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, url string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build usage request: %w", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := httpClient(ctx, cfg, auth).Do(req)
	if err != nil {
		return nil, fmt.Errorf("usage request: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("quota endpoint: close usage response body")
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read usage response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("usage request returned status %d", resp.StatusCode)
	}
	if !ojson.ValidBytes(body) {
		return nil, errors.New("usage response is not valid JSON")
	}
	return body, nil
}

// fetchClaude reads GET /api/oauth/usage for a Claude OAuth credential.
func (s *Service) fetchClaude(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) fetchResult {
	token := util.AccessTokenFromMetadata(auth.Metadata)
	if token == "" {
		return fetchResult{err: errNoAccessToken}
	}
	body, err := getUsage(ctx, cfg, auth, s.claudeUsageURL, map[string]string{
		"Authorization":  "Bearer " + token,
		"anthropic-beta": "oauth-2025-04-20",
		"User-Agent":     "claude-code/" + helps.DefaultClaudeVersion(cfg),
		"Accept":         "application/json",
	})
	if err != nil {
		return fetchResult{err: err}
	}
	return fetchResult{windows: parseClaudeUsage(body)}
}

// parseClaudeUsage maps five_hour, seven_day and per-model weekly_scoped limits.
func parseClaudeUsage(body []byte) []Window {
	root := ojson.ParseBytes(body)
	windows := []Window{}
	addFixed := func(field, kind, label string) {
		node := root.Get(field)
		if !node.IsObject() {
			return
		}
		used := node.Get("utilization")
		if used.Type != ojson.Number {
			return
		}
		windows = append(windows, Window{
			ID:          field,
			Kind:        kind,
			Label:       label,
			UsedPercent: clampPercent(used.Float()),
			ResetsAt:    formatReset(parseISOTime(node.Get("resets_at").String())),
		})
	}
	addFixed("five_hour", "session", "5-hour")
	addFixed("seven_day", "weekly", "Weekly")

	seen := map[string]struct{}{}
	for i, limit := range root.Get("limits").Array() {
		if len(windows) >= maxWindowsPerAccount {
			break
		}
		if !strings.EqualFold(strings.TrimSpace(limit.Get("kind").String()), scopedWindowKind) {
			continue
		}
		name := truncateRunes(limit.Get("scope.model.display_name").String(), maxScopedNameRunes)
		used := limit.Get("percent")
		if name == "" || used.Type != ojson.Number {
			continue
		}
		// Names with no ID-safe characters get a positional ID; the "#" keeps
		// it apart from every slug-based ID.
		id := scopedWindowKind + ":" + slug(name)
		if id == scopedWindowKind+":" {
			id = scopedWindowKind + "#" + strconv.Itoa(i)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		windows = append(windows, Window{
			ID:          id,
			Kind:        "weekly",
			Label:       "Weekly (" + name + ")",
			UsedPercent: clampPercent(used.Float()),
			ResetsAt:    formatReset(parseISOTime(limit.Get("resets_at").String())),
		})
	}
	return windows
}

// WindowModels returns a filter for the models whose traffic counts towards the
// window with this ID. ok is false for a model-scoped window whose ID does not
// tell the model.
func WindowModels(windowID string) (counts func(model string) bool, ok bool) {
	name, scoped := strings.CutPrefix(windowID, scopedWindowKind)
	if !scoped {
		return func(string) bool { return true }, true
	}
	want := nameTokens(name)
	if !strings.HasPrefix(name, ":") || len(want) == 0 {
		return nil, false
	}
	return func(model string) bool {
		// "fable-5.2" counts claude-fable-5-2 and claude-fable-5.2, not claude-fable-5-1.
		have := nameTokens(model)
		for i := 0; i+len(want) <= len(have); i++ {
			if slices.Equal(have[i:i+len(want)], want) {
				return true
			}
		}
		return false
	}, true
}

// nameTokens splits a model name into its lowercase alphanumeric parts.
func nameTokens(name string) []string {
	return strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// fetchCodex reads GET /backend-api/wham/usage for a Codex OAuth credential.
func (s *Service) fetchCodex(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) fetchResult {
	token := util.AccessTokenFromMetadata(auth.Metadata)
	if token == "" {
		return fetchResult{err: errNoAccessToken}
	}
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"Accept":        "application/json",
		"OpenAI-Beta":   "codex-1",
		"Originator":    "Codex Desktop",
	}
	if accountID, ok := auth.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		headers["Chatgpt-Account-Id"] = strings.TrimSpace(accountID)
	}
	body, err := getUsage(ctx, cfg, auth, s.codexUsageURL, headers)
	if err != nil {
		return fetchResult{err: err}
	}
	windows, plan := parseCodexUsage(body, s.now())
	return fetchResult{windows: windows, plan: plan}
}

// parseCodexUsage maps rate_limit.primary_window / secondary_window by duration.
func parseCodexUsage(body []byte, now time.Time) ([]Window, string) {
	root := ojson.ParseBytes(body)
	windows := []Window{}
	seen := map[string]struct{}{}
	for _, slot := range []struct{ field, id, fallback string }{
		{"rate_limit.primary_window", "primary", "Primary"},
		{"rate_limit.secondary_window", "secondary", "Secondary"},
	} {
		node := root.Get(slot.field)
		if !node.IsObject() {
			continue
		}
		used := node.Get("used_percent")
		if used.Type != ojson.Number {
			continue
		}
		kind, label := classifyWindow(node.Get("limit_window_seconds").Int(), slot.fallback)
		id := slot.id
		if _, dup := seen[kind]; !dup && kind != "other" {
			// Prefer a duration-based ID so it stays stable if the upstream
			// swaps which slot carries which window.
			id = kind
		}
		seen[kind] = struct{}{}
		var reset time.Time
		if at := node.Get("reset_at"); at.Type == ojson.Number && at.Int() > 0 {
			reset = time.Unix(at.Int(), 0)
		} else if after := node.Get("reset_after_seconds"); after.Type == ojson.Number && after.Int() > 0 {
			reset = now.Add(time.Duration(after.Int()) * time.Second)
		}
		windows = append(windows, Window{
			ID:          id,
			Kind:        kind,
			Label:       label,
			UsedPercent: clampPercent(used.Float()),
			ResetsAt:    formatReset(reset),
		})
	}
	return windows, strings.TrimSpace(root.Get("plan_type").String())
}

// classifyWindow maps a window length to a T3 window kind and label.
func classifyWindow(seconds int64, fallback string) (kind, label string) {
	const hour, day = int64(3600), int64(86400)
	switch {
	case seconds <= 0:
		return "other", fallback
	case seconds <= 6*hour:
		if seconds < hour {
			return "session", strconv.FormatInt(seconds/60, 10) + "-minute"
		}
		return "session", strconv.FormatInt(int64(math.Round(float64(seconds)/float64(hour))), 10) + "-hour"
	case seconds >= 6*day && seconds <= 8*day:
		return "weekly", "Weekly"
	case seconds >= 28*day && seconds <= 31*day:
		return "monthly", "Monthly"
	case seconds%day == 0:
		return "other", strconv.FormatInt(seconds/day, 10) + "-day"
	default:
		return "other", strconv.FormatInt(int64(math.Round(float64(seconds)/float64(hour))), 10) + "-hour"
	}
}

// parseISOTime parses an upstream ISO-8601 timestamp; the zero time means unknown.
func parseISOTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return t
}

// truncateRunes trims value and cuts it to at most limit runes, never splitting
// a multi-byte character. Invalid UTF-8 is dropped.
func truncateRunes(value string, limit int) string {
	value = strings.TrimSpace(strings.ToValidUTF8(value, ""))
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return strings.TrimSpace(string([]rune(value)[:limit]))
}

// slug lowercases a display name into an ID fragment.
func slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}
