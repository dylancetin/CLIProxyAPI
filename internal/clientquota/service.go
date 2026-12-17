// Package clientquota serves GET /v1/quota: a read-only summary of the
// subscription quota windows of the Claude and Codex OAuth credentials, in the
// format T3 Code's HTTP quota sources poll. It is authenticated with a normal
// client API key, so the output never carries emails, account IDs or tokens.
package clientquota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

const (
	// cacheTTL is how long a computed response is served before refreshing.
	// The upstream usage endpoints are rate limited.
	cacheTTL = 60 * time.Second

	// lastGoodTTL is how long an account's last successful windows are served
	// when a later refresh for that account fails.
	lastGoodTTL = 10 * time.Minute

	// fetchTimeout bounds one upstream usage call so the whole endpoint answers
	// within T3's 10 s client limit. This is an intentional exception to the
	// no-timeout rule in AGENTS.md.
	fetchTimeout = 7 * time.Second

	// maxConcurrentFetches caps parallel upstream calls in one refresh.
	maxConcurrentFetches = 8

	// maxUpstreamBodyBytes caps how much of an upstream usage response is read.
	maxUpstreamBodyBytes = 1 << 20

	defaultClaudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	defaultCodexUsageURL  = "https://chatgpt.com/backend-api/wham/usage"

	providerClaude = "claude"
	providerCodex  = "codex"
)

// Window is one quota window of an account.
type Window struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    string  `json:"resetsAt,omitempty"`
}

// Account is one upstream credential and its quota windows.
type Account struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	ProviderInstanceID string   `json:"providerInstanceId,omitempty"`
	Windows            []Window `json:"windows"`
}

// Response is the /v1/quota body.
type Response struct {
	Version  int       `json:"version"`
	Accounts []Account `json:"accounts"`
}

// fetchResult is the outcome of one account's upstream usage call.
type fetchResult struct {
	windows []Window
	plan    string
	err     error
}

type lastGood struct {
	windows []Window
	plan    string
	at      time.Time
}

// Service computes and caches the /v1/quota response.
type Service struct {
	config func() *config.Config
	auths  func() []*coreauth.Auth

	// Overridable in tests.
	now            func() time.Time
	claudeUsageURL string
	codexUsageURL  string

	group singleflight.Group

	mu       sync.Mutex
	cached   []byte
	cachedAt time.Time
	lastGood map[string]lastGood
}

// NewService builds a Service reading the live config and auth list on demand.
func NewService(cfg func() *config.Config, auths func() []*coreauth.Auth) *Service {
	return &Service{
		config:         cfg,
		auths:          auths,
		now:            time.Now,
		claudeUsageURL: defaultClaudeUsageURL,
		codexUsageURL:  defaultCodexUsageURL,
		lastGood:       make(map[string]lastGood),
	}
}

// Handle serves GET /v1/quota. It returns 404 unless quota-endpoint.enabled is set.
func (s *Service) Handle(c *gin.Context) {
	var cfg *config.Config
	if s != nil && s.config != nil {
		cfg = s.config()
	}
	if cfg == nil || !cfg.QuotaEndpoint.Enabled {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	body, err := s.snapshot(cfg)
	if err != nil {
		log.WithError(err).Warn("quota endpoint: failed to build response")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "quota unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

// snapshot returns the cached response when fresh, otherwise refreshes it.
// Concurrent refreshes collapse into one.
func (s *Service) snapshot(cfg *config.Config) ([]byte, error) {
	if body, ok := s.fresh(); ok {
		return body, nil
	}
	out, err, _ := s.group.Do("quota", func() (any, error) {
		if body, ok := s.fresh(); ok {
			return body, nil
		}
		resp := s.refresh(cfg)
		body, errMarshal := json.Marshal(resp)
		if errMarshal != nil {
			return nil, errMarshal
		}
		s.mu.Lock()
		s.cached = body
		s.cachedAt = s.now()
		s.mu.Unlock()
		return body, nil
	})
	if err != nil {
		return nil, err
	}
	return out.([]byte), nil
}

func (s *Service) fresh() ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached == nil {
		return nil, false
	}
	age := s.now().Sub(s.cachedAt)
	if age < 0 || age >= cacheTTL {
		return nil, false
	}
	return s.cached, true
}

// quotaAuth is an eligible credential with its public identifiers.
type quotaAuth struct {
	auth     *coreauth.Auth
	provider string
	id       string
}

// eligibleAuths returns the enabled Claude and Codex OAuth credentials, sorted
// by provider and public ID so labels and output order are stable.
func (s *Service) eligibleAuths() []quotaAuth {
	if s.auths == nil {
		return nil
	}
	var out []quotaAuth
	for _, auth := range s.auths() {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if provider != providerClaude && provider != providerCodex {
			continue
		}
		if auth.AuthKind() != coreauth.AuthKindOAuth {
			continue
		}
		out = append(out, quotaAuth{auth: auth, provider: provider, id: publicAccountID(provider, auth)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].provider != out[j].provider {
			return out[i].provider < out[j].provider
		}
		return out[i].id < out[j].id
	})
	return out
}

// publicAccountID derives a stable, non-secret account ID from the auth index
// (itself a hash of the credential's file path or identity seed).
func publicAccountID(provider string, auth *coreauth.Auth) string {
	seed := auth.EnsureIndex()
	if seed == "" {
		seed = auth.ID
	}
	sum := sha256.Sum256([]byte("cliproxy-quota\x00" + provider + "\x00" + seed))
	return provider + "-" + hex.EncodeToString(sum[:6])
}

// refresh fetches every eligible account concurrently and builds the response.
func (s *Service) refresh(cfg *config.Config) Response {
	auths := s.eligibleAuths()
	results := make([]fetchResult, len(auths))
	// The refresh is shared by every waiting request, so it must not inherit
	// one caller's cancellation. Each upstream call has its own timeout.
	ctx := context.Background()
	sem := make(chan struct{}, maxConcurrentFetches)
	var wg sync.WaitGroup
	for i := range auths {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = s.fetch(ctx, cfg, auths[i])
		}(i)
	}
	wg.Wait()

	now := s.now()
	resp := Response{Version: 1, Accounts: make([]Account, 0, len(auths))}
	s.mu.Lock()
	seen := make(map[string]struct{}, len(auths))
	for i, qa := range auths {
		res := results[i]
		seen[qa.id] = struct{}{}
		windows, plan := res.windows, res.plan
		if res.err != nil {
			log.WithFields(log.Fields{"provider": qa.provider, "account": qa.id}).
				WithError(res.err).Warn("quota endpoint: usage fetch failed")
			windows = nil
			if prev, ok := s.lastGood[qa.id]; ok && now.Sub(prev.at) <= lastGoodTTL {
				windows = prev.windows
				if plan == "" {
					plan = prev.plan
				}
			}
		} else {
			s.lastGood[qa.id] = lastGood{windows: windows, plan: plan, at: now}
		}
		if plan == "" {
			plan = storedPlan(qa)
		}
		if windows == nil {
			windows = []Window{}
		}
		resp.Accounts = append(resp.Accounts, Account{
			ID:                 qa.id,
			Label:              providerTitle(qa.provider) + planSuffix(plan),
			ProviderInstanceID: providerInstanceID(qa.provider),
			Windows:            windows,
		})
	}
	for id := range s.lastGood {
		if _, ok := seen[id]; !ok {
			delete(s.lastGood, id)
		}
	}
	s.mu.Unlock()
	disambiguateLabels(resp.Accounts)
	return resp
}

func (s *Service) fetch(ctx context.Context, cfg *config.Config, qa quotaAuth) fetchResult {
	switch qa.provider {
	case providerClaude:
		return s.fetchClaude(ctx, cfg, qa.auth)
	case providerCodex:
		return s.fetchCodex(ctx, cfg, qa.auth)
	}
	return fetchResult{}
}

// httpClient returns a client that uses the credential's proxy settings the way
// normal upstream requests do, bounded by fetchTimeout and never following redirects.
func httpClient(cfg *config.Config, auth *coreauth.Auth) *http.Client {
	client := helps.NewProxyAwareHTTPClient(context.Background(), cfg, auth, fetchTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func providerTitle(provider string) string {
	switch provider {
	case providerClaude:
		return "Claude"
	case providerCodex:
		return "Codex"
	}
	return provider
}

func providerInstanceID(provider string) string {
	switch provider {
	case providerClaude:
		return "claudeAgent"
	case providerCodex:
		return "codex"
	}
	return ""
}

// storedPlan reads the plan recorded on the credential when the usage
// response did not report one.
func storedPlan(qa quotaAuth) string {
	auth := qa.auth
	switch qa.provider {
	case providerCodex:
		if v := strings.TrimSpace(auth.Attributes["plan_type"]); v != "" {
			return v
		}
		v, _ := auth.Metadata["plan_type"].(string)
		return v
	case providerClaude:
		v, _ := auth.Metadata["organization_type"].(string)
		return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), "claude_")
	}
	return ""
}

// planSuffix formats a plan identifier such as "pro" or "claude_max" as " Pro"
// / " Max". Unknown shapes are dropped rather than echoed.
func planSuffix(plan string) string {
	plan = strings.ToLower(strings.TrimSpace(plan))
	plan = strings.TrimPrefix(plan, "claude_")
	if plan == "" || len(plan) > 24 {
		return ""
	}
	words := strings.FieldsFunc(plan, func(r rune) bool { return r == '_' || r == '-' || r == ' ' })
	for i, word := range words {
		for _, r := range word {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
				return ""
			}
		}
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	if len(words) == 0 {
		return ""
	}
	return " " + strings.Join(words, " ")
}

// disambiguateLabels appends " #n" to labels shared by several accounts.
func disambiguateLabels(accounts []Account) {
	counts := make(map[string]int, len(accounts))
	for _, account := range accounts {
		counts[account.Label]++
	}
	next := make(map[string]int, len(counts))
	for i := range accounts {
		label := accounts[i].Label
		if counts[label] < 2 {
			continue
		}
		next[label]++
		accounts[i].Label = label + " #" + strconv.Itoa(next[label])
	}
}

// clampPercent bounds a utilization value to 0..100.
func clampPercent(v float64) float64 {
	switch {
	case v != v || v < 0:
		return 0
	case v > 100:
		return 100
	}
	return v
}

// formatReset normalizes an upstream reset time to an ISO-8601 UTC string.
func formatReset(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
