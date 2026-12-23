// Package clientquota serves GET /v1/quota: a read-only summary of the
// subscription quota windows of the Claude and Codex OAuth credentials, in the
// format T3 Code's HTTP quota sources poll. It is authenticated with a normal
// client API key, so the output never carries emails, account IDs or tokens.
// The same fetches feed the limits history that StartSampler records.
package clientquota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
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

	// refreshTimeout bounds one whole refresh (queueing plus every upstream
	// usage call) so the endpoint answers within T3's 10 s client limit.
	// Accounts that do not finish in time fall back to their last good windows.
	// This and fetchTimeout are intentional exceptions to the no-timeout rule
	// in AGENTS.md.
	refreshTimeout = 8 * time.Second

	// fetchTimeout bounds one upstream usage call inside the refresh budget.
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

// snapshot is one refresh of every account.
type snapshot struct {
	// body is the encoded /v1/quota response.
	body []byte
	at   time.Time
	// readings holds only the accounts whose upstream fetch succeeded, never
	// last good fallbacks.
	readings []usagestore.LimitReading
}

// Service computes and caches the /v1/quota response.
type Service struct {
	config func() *config.Config
	auths  func() []*coreauth.Auth

	// Overridable in tests.
	now            func() time.Time
	after          func(time.Duration) <-chan time.Time
	claudeUsageURL string
	codexUsageURL  string
	// refreshContext returns the context bounding one refresh. It is detached
	// from every caller so one caller's cancellation cannot abort the refresh
	// the other waiting callers share.
	refreshContext func() (context.Context, context.CancelFunc)

	group singleflight.Group

	mu       sync.Mutex
	cached   *snapshot
	lastGood map[string]lastGood
}

// NewService builds a Service reading the live config and auth list on demand.
func NewService(cfg func() *config.Config, auths func() []*coreauth.Auth) *Service {
	return &Service{
		config:         cfg,
		auths:          auths,
		now:            time.Now,
		after:          time.After,
		claudeUsageURL: defaultClaudeUsageURL,
		codexUsageURL:  defaultCodexUsageURL,
		refreshContext: func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), refreshTimeout)
		},
		lastGood: make(map[string]lastGood),
	}
}

// Handle serves GET /v1/quota. It returns 404 unless quota-endpoint.enabled is
// set, and 401 unless the client API-key middleware authenticated the request.
func (s *Service) Handle(c *gin.Context) {
	var cfg *config.Config
	if s != nil && s.config != nil {
		cfg = s.config()
	}
	if cfg == nil || !cfg.QuotaEndpoint.Enabled {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	// The access middleware lets every request through when no client keys are
	// configured, so require the principal it sets on success.
	if !authenticated(c) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid API key"})
		return
	}
	snap, err := s.snapshot(cfg)
	if err != nil {
		log.WithError(err).Warn("quota endpoint: failed to build response")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "quota unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/json; charset=utf-8", snap.body)
}

// snapshot returns the cached refresh when fresh, otherwise runs a new one.
// Concurrent refreshes collapse into one.
func (s *Service) snapshot(cfg *config.Config) (*snapshot, error) {
	if snap, ok := s.fresh(); ok {
		return snap, nil
	}
	out, err, _ := s.group.Do("quota", func() (any, error) {
		if snap, ok := s.fresh(); ok {
			return snap, nil
		}
		resp, readings := s.refresh(cfg, nil)
		body, errMarshal := json.Marshal(resp)
		if errMarshal != nil {
			return nil, errMarshal
		}
		snap := &snapshot{body: body, at: s.now(), readings: readings}
		s.mu.Lock()
		s.cached = snap
		s.mu.Unlock()
		return snap, nil
	})
	if err != nil {
		return nil, err
	}
	return out.(*snapshot), nil
}

// authenticated reports whether the access middleware set a client principal.
func authenticated(c *gin.Context) bool {
	value, ok := c.Get("userApiKey")
	if !ok {
		return false
	}
	principal, ok := value.(string)
	return ok && strings.TrimSpace(principal) != ""
}

func (s *Service) fresh() (*snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached == nil {
		return nil, false
	}
	age := s.now().Sub(s.cached.at)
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
		// SIWC credentials authenticate with a nested token and account; the
		// usage call would send the wrong ones, so leave them out.
		if provider == providerCodex && coreauth.IsCodexUseSIWC(auth) {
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
// The whole refresh shares one deadline; accounts still pending when it expires
// count as failed and fall back to their last good windows. The readings cover
// only the accounts that did not fail. A non-nil only limits the fetches to
// those accounts; the others keep their last good windows.
func (s *Service) refresh(cfg *config.Config, only map[string]bool) (Response, []usagestore.LimitReading) {
	auths := s.eligibleAuths()
	results := s.fetchAll(cfg, auths, only)

	now := s.now()
	resp := Response{Version: 1, Accounts: make([]Account, 0, len(auths))}
	s.mu.Lock()
	seen := make(map[string]struct{}, len(auths))
	for i, qa := range auths {
		res := results[i]
		seen[qa.id] = struct{}{}
		windows, plan := res.windows, res.plan
		if res.err != nil {
			if !errors.Is(res.err, errNotFetched) {
				log.WithFields(log.Fields{"provider": qa.provider, "account": qa.id}).
					WithError(res.err).Warn("quota endpoint: usage fetch failed")
			}
			windows = nil
			if prev, ok := s.lastGood[qa.id]; ok {
				if now.Sub(prev.at) <= lastGoodTTL {
					windows = prev.windows
				}
				// Unlike the windows, the plan does not go stale. Keeping it keeps
				// the labels of all accounts, which are numbered when they repeat.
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

	var readings []usagestore.LimitReading
	for i, qa := range auths {
		if results[i].err == nil {
			readings = append(readings, limitReading(qa, resp.Accounts[i].Label, results[i].windows))
		}
	}
	return resp, readings
}

type indexedResult struct {
	index  int
	result fetchResult
}

// errNotFetched is the result of an account the caller did not ask for.
var errNotFetched = errors.New("account left out of this refresh")

// fetchAll runs the upstream usage calls under the refresh deadline and returns
// one result per auth, errNotFetched for those a non-nil only leaves out. It
// returns once every call finished or the deadline passed.
func (s *Service) fetchAll(cfg *config.Config, auths []quotaAuth, only map[string]bool) []fetchResult {
	results := make([]fetchResult, len(auths))
	if len(auths) == 0 {
		return results
	}
	ctx, cancel := s.refreshContext()
	defer cancel()

	// Buffered so late workers never block after the deadline returns.
	done := make(chan indexedResult, len(auths))
	sem := make(chan struct{}, maxConcurrentFetches)
	for i := range auths {
		if only != nil && !only[auths[i].id] {
			done <- indexedResult{index: i, result: fetchResult{err: errNotFetched}}
			continue
		}
		go func(i int) {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				done <- indexedResult{index: i, result: fetchResult{err: ctx.Err()}}
				return
			}
			defer func() { <-sem }()
			fetchCtx, fetchCancel := context.WithTimeout(ctx, fetchTimeout)
			defer fetchCancel()
			done <- indexedResult{index: i, result: s.fetch(fetchCtx, cfg, auths[i])}
		}(i)
	}

	finished := make([]bool, len(auths))
	for remaining := len(auths); remaining > 0; remaining-- {
		select {
		case r := <-done:
			results[r.index] = r.result
			finished[r.index] = true
		case <-ctx.Done():
			for i := range results {
				if !finished[i] {
					results[i] = fetchResult{err: fmt.Errorf("usage fetch unfinished: %w", ctx.Err())}
				}
			}
			return results
		}
	}
	return results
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

// httpClient returns the client the Claude and Codex executors use: the
// credential's (or global) proxy, the provider TLS fingerprint for
// api.anthropic.com and chatgpt.com, and no redirects. The caller's context
// bounds the call.
func httpClient(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) *http.Client {
	client := helps.NewUtlsHTTPClient(ctx, cfg, auth, 0)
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
