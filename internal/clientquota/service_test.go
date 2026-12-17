package clientquota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// upstreamStub serves both usage endpoints. Responses are keyed by bearer token.
type upstreamStub struct {
	mu       sync.Mutex
	bodies   map[string]string
	statuses map[string]int
	headers  map[string]http.Header
	hits     atomic.Int64
	block    chan struct{}
	entered  chan struct{}
	// tokenBlocks holds requests for a token until the channel closes or the
	// request is cancelled; tokenEntered reports such held tokens.
	tokenBlocks  map[string]chan struct{}
	tokenEntered chan string
}

func newUpstreamStub(t *testing.T) (*upstreamStub, *httptest.Server) {
	t.Helper()
	stub := &upstreamStub{bodies: map[string]string{}, statuses: map[string]int{}, headers: map[string]http.Header{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.hits.Add(1)
		if stub.entered != nil {
			select {
			case stub.entered <- struct{}{}:
			default:
			}
		}
		if stub.block != nil {
			<-stub.block
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		stub.mu.Lock()
		hold := stub.tokenBlocks[token]
		stub.mu.Unlock()
		if hold != nil {
			stub.tokenEntered <- token
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		stub.mu.Lock()
		stub.headers[token] = r.Header.Clone()
		body, status := stub.bodies[token], stub.statuses[token]
		stub.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return stub, server
}

func (u *upstreamStub) set(token string, status int, body string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.statuses[token] = status
	u.bodies[token] = body
}

// holdToken makes requests for token block until the test ends or they are cancelled.
func (u *upstreamStub) holdToken(t *testing.T, token string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tokenBlocks == nil {
		u.tokenBlocks = map[string]chan struct{}{}
		u.tokenEntered = make(chan string, 16)
	}
	hold := make(chan struct{})
	u.tokenBlocks[token] = hold
	t.Cleanup(func() { close(hold) })
}

func (u *upstreamStub) header(token string) http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers[token]
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestService(t *testing.T, upstream *httptest.Server, enabled bool, auths ...*coreauth.Auth) (*Service, *testClock, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{QuotaEndpoint: config.QuotaEndpointConfig{Enabled: enabled}}
	svc := NewService(func() *config.Config { return cfg }, func() []*coreauth.Auth {
		out := make([]*coreauth.Auth, 0, len(auths))
		for _, a := range auths {
			out = append(out, a.Clone())
		}
		return out
	})
	clock := &testClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	svc.now = clock.Now
	if upstream != nil {
		svc.claudeUsageURL = upstream.URL + "/api/oauth/usage"
		svc.codexUsageURL = upstream.URL + "/backend-api/wham/usage"
	}
	engine := gin.New()
	// Stands in for the client API-key middleware.
	engine.GET("/v1/quota", func(c *gin.Context) { c.Set("userApiKey", "client-key") }, svc.Handle)
	return svc, clock, engine
}

func claudeAuth(file, token, email string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:         file,
		Provider:   "claude",
		FileName:   file,
		Attributes: map[string]string{"path": "/auths/" + file},
		Metadata: map[string]any{
			"type": "claude", "access_token": token, "refresh_token": "rt-" + token,
			"email": email, "organization_type": "claude_max", "account_uuid": "acct-uuid-" + token,
		},
	}
}

func codexAuth(file, token, email, accountID string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:         file,
		Provider:   "codex",
		FileName:   file,
		Attributes: map[string]string{"path": "/auths/" + file},
		Metadata: map[string]any{
			"type": "codex", "access_token": token, "refresh_token": "rt-" + token,
			"email": email, "account_id": accountID,
		},
	}
}

func get(t *testing.T, engine *gin.Engine) (int, string, Response) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/quota", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	var resp Response
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v: %s", err, rec.Body.String())
		}
	}
	return rec.Code, rec.Body.String(), resp
}

const claudeUsageBody = `{
  "five_hour": {"utilization": 42.5, "resets_at": "2026-12-17T20:00:00.123456+02:00"},
  "seven_day": null,
  "seven_day_opus": null,
  "limits": [
    {"kind": "weekly_scoped", "percent": 130, "resets_at": "2026-12-20T00:00:00Z", "scope": {"model": {"display_name": "Fable 5.2"}}},
    {"kind": "weekly_scoped", "percent": 5, "scope": {}},
    {"kind": "weekly", "percent": 7, "scope": {"model": {"display_name": "Other"}}}
  ]
}`

func TestClaudeMapping(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude", http.StatusOK, claudeUsageBody)
	_, _, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok-claude", "alice@example.com"))

	code, raw, resp := get(t, engine)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, raw)
	}
	if resp.Version != 1 || len(resp.Accounts) != 1 {
		t.Fatalf("response = %s", raw)
	}
	account := resp.Accounts[0]
	if account.Label != "Claude Max" || account.ProviderInstanceID != "claudeAgent" || !strings.HasPrefix(account.ID, "claude-") {
		t.Fatalf("account = %+v", account)
	}
	want := []Window{
		{ID: "five_hour", Kind: "session", Label: "5-hour", UsedPercent: 42.5, ResetsAt: "2026-12-17T18:00:00Z"},
		{ID: "weekly_scoped:fable-5.2", Kind: "weekly", Label: "Weekly (Fable 5.2)", UsedPercent: 100, ResetsAt: "2026-12-20T00:00:00Z"},
	}
	if len(account.Windows) != len(want) {
		t.Fatalf("windows = %+v", account.Windows)
	}
	for i := range want {
		if account.Windows[i] != want[i] {
			t.Fatalf("window %d = %+v, want %+v", i, account.Windows[i], want[i])
		}
	}

	h := stub.header("tok-claude")
	if h.Get("anthropic-beta") != "oauth-2025-04-20" || !strings.HasPrefix(h.Get("User-Agent"), "claude-code/2.") {
		t.Fatalf("claude headers = %v", h)
	}
}

func TestClaudeMappingNullsOmitResetsAt(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude", http.StatusOK, `{"five_hour":{"utilization":3,"resets_at":null},"seven_day":{"utilization":null},"limits":null}`)
	_, _, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok-claude", "alice@example.com"))

	_, raw, resp := get(t, engine)
	if len(resp.Accounts) != 1 || len(resp.Accounts[0].Windows) != 1 {
		t.Fatalf("response = %s", raw)
	}
	if strings.Contains(raw, "resetsAt") || strings.Contains(raw, "null") {
		t.Fatalf("unknown reset must be omitted, got %s", raw)
	}
}

func TestCodexMapping(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-codex", http.StatusOK, `{
	  "plan_type": "pro",
	  "rate_limit": {
	    "primary_window": {"used_percent": 12, "limit_window_seconds": 18000, "reset_at": 1797000000},
	    "secondary_window": {"used_percent": -3, "limit_window_seconds": 604800, "reset_after_seconds": 3600}
	  }
	}`)
	_, clock, engine := newTestService(t, upstream, true, codexAuth("codex-a.json", "tok-codex", "bob@example.com", "acct-123"))

	_, raw, resp := get(t, engine)
	if len(resp.Accounts) != 1 {
		t.Fatalf("response = %s", raw)
	}
	account := resp.Accounts[0]
	if account.Label != "Codex Pro" || account.ProviderInstanceID != "codex" {
		t.Fatalf("account = %+v", account)
	}
	want := []Window{
		{ID: "session", Kind: "session", Label: "5-hour", UsedPercent: 12, ResetsAt: time.Unix(1797000000, 0).UTC().Format(time.RFC3339)},
		{ID: "weekly", Kind: "weekly", Label: "Weekly", UsedPercent: 0, ResetsAt: clock.Now().Add(time.Hour).Format(time.RFC3339)},
	}
	if len(account.Windows) != len(want) {
		t.Fatalf("windows = %+v", account.Windows)
	}
	for i := range want {
		if account.Windows[i] != want[i] {
			t.Fatalf("window %d = %+v, want %+v", i, account.Windows[i], want[i])
		}
	}
	h := stub.header("tok-codex")
	if h.Get("Chatgpt-Account-Id") != "acct-123" || h.Get("OpenAI-Beta") != "codex-1" || h.Get("Originator") != "Codex Desktop" {
		t.Fatalf("codex headers = %v", h)
	}
}

func TestClassifyWindow(t *testing.T) {
	cases := []struct {
		seconds     int64
		kind, label string
	}{
		{0, "other", "Primary"},
		{1800, "session", "30-minute"},
		{18000, "session", "5-hour"},
		{604800, "weekly", "Weekly"},
		{2592000, "monthly", "Monthly"},
		{172800, "other", "2-day"},
		{43200, "other", "12-hour"},
	}
	for _, tc := range cases {
		kind, label := classifyWindow(tc.seconds, "Primary")
		if kind != tc.kind || label != tc.label {
			t.Fatalf("classifyWindow(%d) = %s %q, want %s %q", tc.seconds, kind, label, tc.kind, tc.label)
		}
	}
}

func TestDisabledReturns404(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	_, _, engine := newTestService(t, upstream, false, claudeAuth("claude-a.json", "tok-claude", "alice@example.com"))
	if code, raw, _ := get(t, engine); code != http.StatusNotFound {
		t.Fatalf("status = %d: %s", code, raw)
	}
	if stub.hits.Load() != 0 {
		t.Fatalf("disabled endpoint called upstream")
	}
}

func TestCacheHitWithinTTL(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude", http.StatusOK, claudeUsageBody)
	_, clock, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok-claude", "alice@example.com"))

	get(t, engine)
	clock.Advance(59 * time.Second)
	get(t, engine)
	if hits := stub.hits.Load(); hits != 1 {
		t.Fatalf("hits within TTL = %d, want 1", hits)
	}
	clock.Advance(2 * time.Second)
	get(t, engine)
	if hits := stub.hits.Load(); hits != 2 {
		t.Fatalf("hits after TTL = %d, want 2", hits)
	}
}

func TestConcurrentRequestsShareOneRefresh(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude", http.StatusOK, claudeUsageBody)
	stub.block = make(chan struct{})
	stub.entered = make(chan struct{}, 1)
	_, _, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok-claude", "alice@example.com"))

	var wg sync.WaitGroup
	codes := make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/quota", nil))
			codes[i] = rec.Code
		}(i)
	}
	<-stub.entered
	close(stub.block)
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d status = %d", i, code)
		}
	}
	// Late requests either joined the flight or hit the fresh cache.
	if hits := stub.hits.Load(); hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
}

func TestFailedAccountServesLastGoodThenEmpty(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude", http.StatusOK, claudeUsageBody)
	stub.set("tok-broken", http.StatusUnauthorized, `{"error":"expired tok-broken"}`)
	_, clock, engine := newTestService(t, upstream, true,
		claudeAuth("claude-a.json", "tok-claude", "alice@example.com"),
		codexAuth("codex-b.json", "tok-broken", "bob@example.com", "acct-9"),
	)

	_, raw, resp := get(t, engine)
	if len(resp.Accounts) != 2 {
		t.Fatalf("response = %s", raw)
	}
	byProvider := func(resp Response, instance string) Account {
		for _, a := range resp.Accounts {
			if a.ProviderInstanceID == instance {
				return a
			}
		}
		t.Fatalf("no %s account in %+v", instance, resp)
		return Account{}
	}
	if broken := byProvider(resp, "codex"); broken.Windows == nil || len(broken.Windows) != 0 || broken.Label != "Codex" {
		t.Fatalf("failed account = %+v", broken)
	}
	if !strings.Contains(raw, `"windows":[]`) {
		t.Fatalf("failed account must serialize windows as [], got %s", raw)
	}

	// The Claude account starts failing; its last good windows are served.
	stub.set("tok-claude", http.StatusInternalServerError, `oops`)
	clock.Advance(61 * time.Second)
	_, raw, resp = get(t, engine)
	if got := byProvider(resp, "claudeAgent"); len(got.Windows) != 2 {
		t.Fatalf("last good not served: %s", raw)
	}

	// After the last-good window expires the account has no windows.
	clock.Advance(lastGoodTTL)
	_, raw, resp = get(t, engine)
	if got := byProvider(resp, "claudeAgent"); len(got.Windows) != 0 {
		t.Fatalf("stale last good served: %s", raw)
	}
}

func TestOutputHasNoSecretsAndLabelsDisambiguate(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude-1", http.StatusOK, claudeUsageBody)
	stub.set("tok-claude-2", http.StatusOK, claudeUsageBody)
	stub.set("tok-codex", http.StatusOK, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":18000}}}`)

	disabled := claudeAuth("claude-off.json", "tok-off", "off@example.com")
	disabled.Disabled = true
	apiKey := &coreauth.Auth{ID: "claude-key", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-secret"}}
	other := &coreauth.Auth{ID: "gemini.json", Provider: "gemini", Metadata: map[string]any{"access_token": "tok-gemini", "email": "g@example.com"}}
	_, _, engine := newTestService(t, upstream, true,
		claudeAuth("claude-1.json", "tok-claude-1", "alice@example.com"),
		claudeAuth("claude-2.json", "tok-claude-2", "carol@example.com"),
		codexAuth("codex-a.json", "tok-codex", "bob@example.com", "acct-secret-42"),
		disabled, apiKey, other,
	)

	_, raw, resp := get(t, engine)
	if len(resp.Accounts) != 3 {
		t.Fatalf("accounts = %s", raw)
	}
	labels := map[string]bool{}
	ids := map[string]bool{}
	for _, a := range resp.Accounts {
		labels[a.Label] = true
		ids[a.ID] = true
	}
	for _, want := range []string{"Claude Max #1", "Claude Max #2", "Codex Plus"} {
		if !labels[want] {
			t.Fatalf("missing label %q in %s", want, raw)
		}
	}
	if len(ids) != 3 {
		t.Fatalf("ids not unique: %s", raw)
	}
	for _, secret := range []string{"@example.com", "tok-", "rt-", "acct-", "sk-ant", "claude-1.json", "codex-a.json", "/auths/"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("response leaks %q: %s", secret, raw)
		}
	}
	if stub.hits.Load() != 3 {
		t.Fatalf("hits = %d, want 3 (disabled/api-key/other providers skipped)", stub.hits.Load())
	}
}

func TestPlanSuffix(t *testing.T) {
	cases := map[string]string{"pro": " Pro", "claude_max": " Max", "": "", "team_plus": " Team Plus", "<script>": "", "a@b.com": ""}
	for in, want := range cases {
		if got := planSuffix(in); got != want {
			t.Fatalf("planSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnauthenticatedRequestReturns401(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	svc, _, _ := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok-claude", "alice@example.com"))
	// No access middleware principal, as when no client keys are configured.
	engine := gin.New()
	engine.GET("/v1/quota", svc.Handle)
	if code, raw, _ := get(t, engine); code != http.StatusUnauthorized {
		t.Fatalf("status = %d: %s", code, raw)
	}
	if stub.hits.Load() != 0 {
		t.Fatalf("unauthenticated request called upstream")
	}
}

func TestRefreshDeadlineFallsBackToLastGood(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-claude", http.StatusOK, claudeUsageBody)
	stub.set("tok-codex", http.StatusOK, `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000}}}`)
	svc, clock, engine := newTestService(t, upstream, true,
		claudeAuth("claude-a.json", "tok-claude", "alice@example.com"),
		codexAuth("codex-b.json", "tok-codex", "bob@example.com", "acct-1"),
	)
	if code, raw, resp := get(t, engine); code != http.StatusOK || len(resp.Accounts) != 2 {
		t.Fatalf("first refresh = %d %s", code, raw)
	}

	// The refresh deadline fires as soon as the Codex call is stuck upstream.
	stub.holdToken(t, "tok-codex")
	svc.refreshContext = func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for token := range stub.tokenEntered {
				if token == "tok-codex" {
					cancel()
					return
				}
			}
		}()
		return ctx, cancel
	}
	windowsOf := func(resp Response, instance string) []Window {
		for _, a := range resp.Accounts {
			if a.ProviderInstanceID == instance {
				return a.Windows
			}
		}
		t.Fatalf("no %s account in %+v", instance, resp)
		return nil
	}

	clock.Advance(cacheTTL)
	code, raw, resp := get(t, engine)
	if code != http.StatusOK || len(resp.Accounts) != 2 {
		t.Fatalf("deadline refresh = %d %s", code, raw)
	}
	if got := windowsOf(resp, "codex"); len(got) != 1 || got[0].UsedPercent != 12 {
		t.Fatalf("unfinished account did not serve last good: %s", raw)
	}
	if got := windowsOf(resp, "claudeAgent"); len(got) != 2 {
		t.Fatalf("claude windows = %s", raw)
	}

	// Without last good windows an unfinished account reports [].
	clock.Advance(lastGoodTTL + time.Second)
	code, raw, resp = get(t, engine)
	if code != http.StatusOK {
		t.Fatalf("expired refresh = %d %s", code, raw)
	}
	if got := windowsOf(resp, "codex"); got == nil || len(got) != 0 {
		t.Fatalf("unfinished account without last good = %s", raw)
	}
}

func TestCodexSIWCAuthsAreSkipped(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	siwcAttr := codexAuth("codex-siwc.json", "tok-siwc", "s@example.com", "acct-s")
	siwcAttr.Attributes["use_siwc"] = "true"
	siwcMeta := codexAuth("codex-siwc2.json", "tok-siwc2", "s2@example.com", "acct-s2")
	siwcMeta.Metadata["use_siwc"] = true
	_, _, engine := newTestService(t, upstream, true, siwcAttr, siwcMeta)

	code, raw, resp := get(t, engine)
	if code != http.StatusOK || len(resp.Accounts) != 0 {
		t.Fatalf("response = %d %s", code, raw)
	}
	if stub.hits.Load() != 0 {
		t.Fatalf("SIWC auth called upstream")
	}
}

func TestClaudeScopedLimitsAreBounded(t *testing.T) {
	long := strings.Repeat("é", 100)
	var limits []string
	limits = append(limits,
		`{"kind":"weekly_scoped","percent":1,"scope":{"model":{"display_name":"`+long+`"}}}`,
		`{"kind":"weekly_scoped","percent":2,"scope":{"model":{"display_name":"★★"}}}`,
		`{"kind":"weekly_scoped","percent":3,"scope":{"model":{"display_name":"☆"}}}`,
	)
	for i := 0; i < 20; i++ {
		limits = append(limits, `{"kind":"weekly_scoped","percent":4,"scope":{"model":{"display_name":"Model `+strconv.Itoa(i)+`"}}}`)
	}
	body := `{"five_hour":{"utilization":1},"seven_day":{"utilization":2},"limits":[` + strings.Join(limits, ",") + `]}`

	windows := parseClaudeUsage([]byte(body))
	if len(windows) != maxWindowsPerAccount {
		t.Fatalf("windows = %d, want %d", len(windows), maxWindowsPerAccount)
	}
	label := windows[2].Label
	if !utf8.ValidString(label) || label != "Weekly ("+strings.Repeat("é", maxScopedNameRunes)+")" {
		t.Fatalf("long label = %q", label)
	}
	if windows[3].ID != "weekly_scoped#1" || windows[4].ID != "weekly_scoped#2" {
		t.Fatalf("fallback ids = %q %q", windows[3].ID, windows[4].ID)
	}
	ids := map[string]bool{}
	for _, w := range windows {
		if ids[w.ID] {
			t.Fatalf("duplicate id %q", w.ID)
		}
		ids[w.ID] = true
	}
}
