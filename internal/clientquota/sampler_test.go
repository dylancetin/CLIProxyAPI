package clientquota

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// samplerTimer replaces the sampler's timer. Each wait the sampler starts is
// reported on waits, after the sample before it is stored; fire ends it.
type samplerTimer struct {
	waits chan time.Duration
	fire  chan time.Time
}

func newSamplerTimer(svc *Service) *samplerTimer {
	timer := &samplerTimer{waits: make(chan time.Duration), fire: make(chan time.Time)}
	svc.after = func(d time.Duration) <-chan time.Time {
		timer.waits <- d
		return timer.fire
	}
	return timer
}

// next advances the clock by the pending wait, fires it, and returns the wait that follows.
func (s *samplerTimer) next(clock *testClock, wait time.Duration) time.Duration {
	clock.Advance(wait)
	s.fire <- clock.Now()
	return <-s.waits
}

func openSampleStore(t *testing.T, path string, clock *testClock) *usagestore.Store {
	t.Helper()
	store, err := usagestore.Open(context.Background(), usagestore.Options{Path: path, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errClose := store.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	return store
}

// weeklySamples returns the stored seven_day samples as "15:04:05 percent".
func weeklySamples(t *testing.T, store *usagestore.Store, clock *testClock) []string {
	t.Helper()
	now := clock.Now()
	result, err := store.QueryLimits(context.Background(), now.Add(-24*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, account := range result.Accounts {
		for _, window := range account.Windows {
			if window.ID != "seven_day" {
				continue
			}
			for _, sample := range window.Samples {
				out = append(out, fmt.Sprintf("%s %v", time.Unix(sample.At, 0).UTC().Format(time.TimeOnly), sample.UsedPercent))
			}
		}
	}
	return out
}

func weeklyUsage(percent float64) string {
	return fmt.Sprintf(`{"seven_day":{"utilization":%v,"resets_at":"2026-12-24T06:00:00Z"}}`, percent)
}

func TestSamplerAlignsToQuartersAndSurvivesRestart(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusOK, weeklyUsage(20))
	// The quota endpoint is disabled; sampling does not depend on it.
	svc, clock, _ := newTestService(t, upstream, false, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	store := openSampleStore(t, path, clock)
	clock.Advance(7*time.Minute + 30*time.Second)

	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	if wait := <-timer.waits; wait != 7*time.Minute+30*time.Second {
		t.Fatalf("first wait = %s, want 7m30s until :15", wait)
	}
	stub.set("tok", http.StatusOK, weeklyUsage(21))
	if wait := timer.next(clock, 7*time.Minute+30*time.Second); wait != 15*time.Minute {
		t.Fatalf("wait at :15 = %s, want 15m", wait)
	}
	stop()
	want := []string{"12:07:30 20", "12:15:00 21"}
	if got := weeklySamples(t, store, clock); !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %v, want %v", got, want)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// A restart in the same quarter neither fetches nor stores again.
	clock.Advance(4 * time.Minute)
	stub.set("tok", http.StatusOK, weeklyUsage(22))
	restarted, _, _ := newTestService(t, upstream, false, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	restarted.now = clock.Now
	store = openSampleStore(t, path, clock)
	timer = newSamplerTimer(restarted)
	stop = restarted.StartSampler(store)
	if wait := <-timer.waits; wait != 11*time.Minute {
		t.Fatalf("wait after restart = %s, want 11m", wait)
	}
	if hits := stub.hits.Load(); hits != 2 {
		t.Fatalf("upstream hits after restart = %d, want 2", hits)
	}
	// A timer firing early finds the quarter done and waits out the rest.
	if wait := timer.next(clock, 11*time.Minute-time.Second); wait != time.Second {
		t.Fatalf("wait after an early timer = %s, want 1s", wait)
	}
	timer.next(clock, time.Second)
	stop()
	want = append(want, "12:30:00 22")
	if got := weeklySamples(t, store, clock); !reflect.DeepEqual(got, want) {
		t.Fatalf("samples after restart = %v, want %v", got, want)
	}
}

func TestSamplerFailedFetchLeavesGap(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusOK, weeklyUsage(20))
	svc, clock, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	defer stop()
	<-timer.waits

	// A poll refreshes the last good windows, so /v1/quota still shows them at 12:15.
	clock.Advance(10 * time.Minute)
	get(t, engine)
	stub.set("tok", http.StatusInternalServerError, "oops")
	wait := timer.next(clock, 5*time.Minute)
	if _, raw, resp := get(t, engine); len(resp.Accounts) != 1 || len(resp.Accounts[0].Windows) != 1 {
		t.Fatalf("last good windows not served: %s", raw)
	}
	// The retries stay within the quarter. None of them stores the last good windows.
	hits := stub.hits.Load()
	for i, want := range []time.Duration{4 * time.Minute, 4 * time.Minute, 4 * time.Minute, 3 * time.Minute} {
		if wait != want {
			t.Fatalf("wait %d after the failure = %s, want %s", i, wait, want)
		}
		if i == 3 {
			break
		}
		wait = timer.next(clock, wait)
	}
	if got := stub.hits.Load() - hits; got != 3 {
		t.Fatalf("retries hit the upstream %d times, want 3", got)
	}
	stub.set("tok", http.StatusOK, weeklyUsage(23))
	if wait = timer.next(clock, wait); wait != 15*time.Minute {
		t.Fatalf("wait after recovery = %s, want 15m", wait)
	}

	want := []string{"12:00:00 20", "12:30:00 23"}
	if got := weeklySamples(t, store, clock); !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %v, want %v", got, want)
	}
}

func TestSamplerRetryFillsTheQuarter(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusServiceUnavailable, "")
	svc, clock, _ := newTestService(t, upstream, false, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)
	// The proxy boots two minutes into the quarter, before the network is up.
	clock.Advance(2 * time.Minute)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	defer stop()
	if wait := <-timer.waits; wait != 4*time.Minute {
		t.Fatalf("wait after the failed start = %s, want 4m", wait)
	}
	stub.set("tok", http.StatusOK, weeklyUsage(20))
	if wait := timer.next(clock, 4*time.Minute); wait != 9*time.Minute {
		t.Fatalf("wait after the retry = %s, want 9m until :15", wait)
	}
	// Later readings of a quarter that has its sample are neither fetched nor stored.
	stub.set("tok", http.StatusOK, weeklyUsage(21))
	timer.next(clock, 5*time.Minute)
	if hits := stub.hits.Load(); hits != 2 {
		t.Fatalf("upstream hits = %d, want 2", hits)
	}
	want := []string{"12:06:00 20"}
	if got := weeklySamples(t, store, clock); !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %v, want %v", got, want)
	}
}

func TestSamplerRetriesOnlyTheFailedAccount(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok-a", http.StatusOK, weeklyUsage(20))
	stub.set("tok-b", http.StatusOK, weeklyUsage(50))
	auths := []*coreauth.Auth{claudeAuth("claude-a.json", "tok-a", "alice@example.com"), claudeAuth("claude-b.json", "tok-b", "bob@example.com")}
	svc, clock, _ := newTestService(t, upstream, false, auths...)
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	defer stop()
	<-timer.waits
	accounts := func() map[string]usagestore.LimitAccount {
		t.Helper()
		result, err := store.QueryLimits(context.Background(), clock.Now().Add(-time.Hour), clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]usagestore.LimitAccount{}
		for _, account := range result.Accounts {
			out[account.AuthID] = account
		}
		return out
	}
	label := accounts()["claude-b.json"].Label

	stub.set("tok-b", http.StatusBadGateway, "")
	hits := stub.hits.Load()
	timer.next(clock, 15*time.Minute)
	timer.next(clock, 4*time.Minute)
	timer.next(clock, 4*time.Minute)
	stub.set("tok-a", http.StatusOK, weeklyUsage(21))
	stub.set("tok-b", http.StatusOK, weeklyUsage(51))
	if wait := timer.next(clock, 4*time.Minute); wait != 3*time.Minute {
		t.Fatalf("wait after the last retry = %s, want 3m", wait)
	}
	// Both at :15, then three times the broken one.
	if got := stub.hits.Load() - hits; got != 5 {
		t.Fatalf("upstream hits = %d, want 5", got)
	}
	got := accounts()
	if samples := got["claude-a.json"].Windows[0].Samples; len(samples) != 2 || samples[1].UsedPercent != 20 || time.Unix(samples[1].At, 0).Minute() != 15 {
		t.Fatalf("healthy account = %+v, want its reading of :15 only", samples)
	}
	if samples := got["claude-b.json"].Windows[0].Samples; len(samples) != 2 || samples[1].UsedPercent != 51 || time.Unix(samples[1].At, 0).Minute() != 27 {
		t.Fatalf("failed account = %+v, want the reading of :27", samples)
	}
	// The number that tells the accounts apart survives a fetch of one of them.
	if now := got["claude-b.json"].Label; now != label || !strings.Contains(label, "#") {
		t.Fatalf("label = %q, want %q with a number", now, label)
	}
}

func TestSamplerRetryUsesQuotaPoll(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusBadGateway, "")
	svc, clock, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	defer stop()
	<-timer.waits
	stub.set("tok", http.StatusOK, weeklyUsage(20))
	clock.Advance(3*time.Minute + 30*time.Second)
	get(t, engine)
	timer.next(clock, 30*time.Second)
	if hits := stub.hits.Load(); hits != 2 {
		t.Fatalf("upstream hits = %d, want the failure and the poll", hits)
	}
	want := []string{"12:03:30 20"}
	if got := weeklySamples(t, store, clock); !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %v, want %v", got, want)
	}
}

func TestSamplerStopsWhileWaitingToRetry(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusBadGateway, "")
	svc, clock, _ := newTestService(t, upstream, false, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	if wait := <-timer.waits; wait != 4*time.Minute {
		t.Fatalf("wait = %s, want a retry in 4m", wait)
	}
	// The timer never fires, so this returns only if stop ends the wait.
	stop()
	if hits := stub.hits.Load(); hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits)
	}
}

func TestSamplerSharesQuotaCache(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusOK, weeklyUsage(20))
	svc, clock, engine := newTestService(t, upstream, true, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)

	get(t, engine)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	defer stop()
	<-timer.waits
	if hits := stub.hits.Load(); hits != 1 {
		t.Fatalf("hits with a fresh quota response = %d, want 1", hits)
	}

	// A poll 30 s before the quarter serves the sample, which still belongs to the new quarter.
	clock.Advance(14*time.Minute + 30*time.Second)
	get(t, engine)
	timer.next(clock, 30*time.Second)
	if hits := stub.hits.Load(); hits != 2 {
		t.Fatalf("hits after the quarter = %d, want 2", hits)
	}
	// The other way round, a sample serves the next poll.
	timer.next(clock, 15*time.Minute)
	get(t, engine)
	if hits := stub.hits.Load(); hits != 3 {
		t.Fatalf("hits after a sampled quarter = %d, want 3", hits)
	}
	want := []string{"12:00:00 20", "12:15:00 20", "12:30:00 20"}
	if got := weeklySamples(t, store, clock); !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %v, want %v", got, want)
	}
}

func TestSamplerStopDoesNotWaitForUpstream(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusOK, weeklyUsage(20))
	stub.holdToken(t, "tok")
	svc, clock, _ := newTestService(t, upstream, false, claudeAuth("claude-a.json", "tok", "alice@example.com"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)

	stop := svc.StartSampler(store)
	<-stub.tokenEntered
	// The upstream answers only after the test, so this returns only if stop abandons the fetch.
	stop()
	if got := weeklySamples(t, store, clock); len(got) != 0 {
		t.Fatalf("samples = %v, want none", got)
	}
}

func TestSamplerStopWaitsForRunningSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		// Reading the config is the first step of a sample; without one it ends there.
		svc := NewService(func() *config.Config {
			<-release
			return nil
		}, nil)
		stop := svc.StartSampler(nil)
		stopped := make(chan struct{})
		go func() {
			stop()
			close(stopped)
		}()
		// Returns once the sampler is held and stop has either returned or is waiting for it.
		synctest.Wait()
		select {
		case <-stopped:
			t.Error("stop returned while a sample was running; the store would close under it")
		default:
		}
		close(release)
		<-stopped
	})
}

func TestSamplerStoresReadings(t *testing.T) {
	stub, upstream := newUpstreamStub(t)
	stub.set("tok", http.StatusOK, claudeUsageBody)
	stub.set("tok-broken", http.StatusUnauthorized, `{}`)
	auth := claudeAuth("claude-a.json", "tok", "alice@example.com")
	svc, clock, _ := newTestService(t, upstream, false, auth, codexAuth("codex-b.json", "tok-broken", "bob@example.com", "acct-9"))
	store := openSampleStore(t, filepath.Join(t.TempDir(), "usage.sqlite"), clock)
	timer := newSamplerTimer(svc)
	stop := svc.StartSampler(store)
	defer stop()
	<-timer.waits

	result, err := store.QueryLimits(context.Background(), clock.Now().Add(-time.Hour), clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Accounts) != 1 {
		t.Fatalf("accounts = %+v, want only the one that answered", result.Accounts)
	}
	account := result.Accounts[0]
	if account.ID != publicAccountID("claude", auth) || account.Provider != "claude" || account.Label != "Claude Max" || account.AuthID != "claude-a.json" {
		t.Fatalf("account = %+v", account)
	}
	if len(account.Windows) != 2 {
		t.Fatalf("windows = %+v", account.Windows)
	}
	session := account.Windows[0]
	want := usagestore.LimitSample{At: clock.Now().Unix(), UsedPercent: 42.5, ResetsAt: time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC).Unix()}
	if session.ID != "five_hour" || session.Kind != "session" || session.Label != "5-hour" || session.Latest != want {
		t.Fatalf("session window = %+v, want latest %+v", session, want)
	}
	if account.Windows[1].ID != "weekly_scoped:fable-5.2" {
		t.Fatalf("scoped window = %+v", account.Windows[1])
	}
}

func TestWindowModels(t *testing.T) {
	for _, tc := range []struct {
		window, model string
		counts        bool
	}{
		{"seven_day", "claude-opus-5-6", true},
		{"session", "gpt-6.1-sol", true},
		{"weekly_scoped:fable", "claude-fable-5-2", true},
		{"weekly_scoped:fable", "claude-5-fable", true},
		{"weekly_scoped:fable", "Claude-Fable-5.2[1m]", true},
		{"weekly_scoped:fable", "claude-opus-5-6", false},
		{"weekly_scoped:fable", "claude-fabled-1", false},
		{"weekly_scoped:fable-5.2", "claude-fable-5-2-20261201", true},
		{"weekly_scoped:fable-5.2", "claude-fable-5-1", false},
		{"weekly_scoped:fable-5.2", "claude-fable-5", false},
		{"weekly_scoped:fable", "", false},
	} {
		counts, ok := WindowModels(tc.window)
		if !ok || counts(tc.model) != tc.counts {
			t.Errorf("WindowModels(%q) ok=%v, %q counts=%v, want %v", tc.window, ok, tc.model, !tc.counts, tc.counts)
		}
	}
	for _, window := range []string{"weekly_scoped#3", "weekly_scoped:", "weekly_scoped"} {
		if _, ok := WindowModels(window); ok {
			t.Errorf("WindowModels(%q) claims to know its model", window)
		}
	}
}
