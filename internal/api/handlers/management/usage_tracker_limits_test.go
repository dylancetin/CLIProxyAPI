package management

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const limitsTestAuthID = "claude-alice@example.com.json"

// limitsTestStart is a quarter boundary.
var limitsTestStart = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

type limitsTestStore struct {
	*usagestore.Store
	t *testing.T
}

func newLimitsTestStore(t *testing.T, now time.Time) limitsTestStore {
	t.Helper()
	store, errOpen := usagestore.Open(context.Background(), usagestore.Options{
		Path: filepath.Join(t.TempDir(), "usage.sqlite"),
		Now:  func() time.Time { return now },
	})
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() {
		if errClose := store.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	return limitsTestStore{Store: store, t: t}
}

func (s limitsTestStore) sample(at time.Time, windows ...usagestore.LimitWindowReading) {
	s.t.Helper()
	errRecord := s.RecordLimits(context.Background(), at, []usagestore.LimitReading{{
		Account: "claude-5a6d8a27062f", Provider: "claude", Label: "Claude Max", AuthID: limitsTestAuthID, Windows: windows,
	}})
	if errRecord != nil {
		s.t.Fatal(errRecord)
	}
}

func (s limitsTestStore) request(at time.Time, authID, model string, input int64) {
	s.t.Helper()
	s.Plugin().HandleUsage(context.Background(), usage.Record{
		RequestedAt: at, Provider: "claude", Model: model, AuthID: authID,
		Detail: usage.Detail{TokenBreakdown: usage.NewIndependentTokenBreakdown(input, 0, 0, 0, 0, 0)},
	})
	if errFlush := s.Flush(context.Background()); errFlush != nil {
		s.t.Fatal(errFlush)
	}
}

func weeklyWindow(id, label string, percent float64, resets time.Time) usagestore.LimitWindowReading {
	return usagestore.LimitWindowReading{ID: id, Kind: "weekly", Label: label, UsedPercent: percent, ResetsAt: resets}
}

func TestUsageLimitsResponse(t *testing.T) {
	start, end := limitsTestStart, limitsTestStart.Add(15*time.Minute)
	resets := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	store := newLimitsTestStore(t, end)
	store.sample(start,
		weeklyWindow("seven_day", "Weekly", 20, resets), weeklyWindow("weekly_scoped:fable", "Weekly (Fable)", 0, resets),
		weeklyWindow("weekly_scoped#2", "Weekly (★)", 1, time.Time{}))
	store.sample(end,
		weeklyWindow("seven_day", "Weekly", 21.5, resets), weeklyWindow("weekly_scoped:fable", "Weekly (Fable)", 1, resets),
		weeklyWindow("weekly_scoped#2", "Weekly (★)", 1, time.Time{}))
	store.request(start.Add(-time.Second), limitsTestAuthID, "claude-opus-5-6", 7_000_000)
	store.request(start.Add(time.Minute), limitsTestAuthID, "claude-opus-5-6", 2_000_000)
	store.request(start.Add(2*time.Minute), limitsTestAuthID, "claude-opus-5-6", 1_000_000)
	store.request(start.Add(3*time.Minute), limitsTestAuthID, "claude-fable-5-2", 500_000)
	store.request(start.Add(3*time.Minute), "claude-bob@example.com.json", "claude-opus-5-6", 9_000_000)

	h, prices := newUsageTrackerHandler(store.Store)
	if errPut := prices.Put(usagestore.Prices{"claude-opus-5-6": {Input: 5}}); errPut != nil {
		t.Fatal(errPut)
	}
	rec := serveUsageTracker(t, h, http.MethodGet, "/usage/limits?from=2026-12-20T00:00:00Z&to=2026-12-20T12:15:00Z", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	s, e, r := start.Unix(), end.Unix(), resets.Unix()
	opus := `{"model": "claude-opus-5-6", "requests": 2, "tokens": 3000000, "cost_usd": 15}`
	fable := `{"model": "claude-fable-5-2", "requests": 1, "tokens": 500000, "cost_usd": null}`
	assertJSONEqual(t, "limits", decodeUsageJSON(t, rec), fmt.Sprintf(`{
		"interval_seconds": 900, "step_seconds": 900,
		"from": "2026-12-20T00:00:00Z", "to": "2026-12-20T12:15:00Z",
		"first_sample_at": %[1]d,
		"accounts": [{
			"id": "claude-5a6d8a27062f", "provider": "claude", "label": "Claude Max",
			"windows": [{
				"id": "seven_day", "kind": "weekly", "label": "Weekly",
				"latest": {"at": %[2]d, "used_percent": 21.5, "resets_at": %[3]d},
				"samples": [[%[1]d, 20, %[3]d], [%[2]d, 21.5, %[3]d]],
				"cycles": [{
					"resets_at": %[3]d, "ended": false, "early_reset": false, "observed_from": %[1]d, "observed_to": %[2]d,
					"start_percent": 20, "peak_percent": 21.5, "last_percent": 21.5,
					"usage": {"requests": 3, "tokens": 3500000, "cost_usd": 15, "unpriced_models": ["claude-fable-5-2"], "models": [%[4]s, %[5]s]}
				}]
			}, {
				"id": "weekly_scoped#2", "kind": "weekly", "label": "Weekly (★)",
				"latest": {"at": %[2]d, "used_percent": 1, "resets_at": null},
				"samples": [[%[1]d, 1, null], [%[2]d, 1, null]],
				"cycles": [{
					"resets_at": null, "ended": false, "early_reset": false, "observed_from": %[1]d, "observed_to": %[2]d,
					"start_percent": 1, "peak_percent": 1, "last_percent": 1, "usage": null
				}]
			}, {
				"id": "weekly_scoped:fable", "kind": "weekly", "label": "Weekly (Fable)",
				"latest": {"at": %[2]d, "used_percent": 1, "resets_at": %[3]d},
				"samples": [[%[1]d, 0, %[3]d], [%[2]d, 1, %[3]d]],
				"cycles": [{
					"resets_at": %[3]d, "ended": false, "early_reset": false, "observed_from": %[1]d, "observed_to": %[2]d,
					"start_percent": 0, "peak_percent": 1, "last_percent": 1,
					"usage": {"requests": 1, "tokens": 500000, "cost_usd": null, "unpriced_models": ["claude-fable-5-2"], "models": [%[5]s]}
				}]
			}]
		}]
	}`, s, e, r, opus, fable))
	for _, secret := range []string{limitsTestAuthID, "example.com", ".json", "alice", "bob"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("response leaks %q: %s", secret, rec.Body.String())
		}
	}
}

func TestUsageLimitsEmptyAndFirstSample(t *testing.T) {
	now := limitsTestStart.Add(5 * time.Second)
	withUsageTrackerNow(t, now)
	store := newLimitsTestStore(t, now)
	h, _ := newUsageTrackerHandler(store.Store)

	rec := serveUsageTracker(t, h, http.MethodGet, "/usage/limits", "")
	assertJSONEqual(t, "empty limits", decodeUsageJSON(t, rec), `{
		"interval_seconds": 900, "step_seconds": 900,
		"from": "2026-12-19T12:00:05Z", "to": "2026-12-20T12:00:05Z", "first_sample_at": null, "accounts": []
	}`)

	// A sample taken this very second is already part of the default range.
	store.sample(now, weeklyWindow("seven_day", "Weekly", 21, now.Add(time.Hour)))
	body := decodeUsageJSON(t, serveUsageTracker(t, h, http.MethodGet, "/usage/limits", ""))
	window := body["accounts"].([]any)[0].(map[string]any)["windows"].([]any)[0].(map[string]any)
	if samples := window["samples"].([]any); len(samples) != 1 {
		t.Fatalf("samples = %v, want the first one", samples)
	}
	cycle := window["cycles"].([]any)[0].(map[string]any)
	assertJSONEqual(t, "usage of a single sample", cycle["usage"], `{"requests": 0, "tokens": 0, "cost_usd": 0, "unpriced_models": [], "models": []}`)

	from := now.Add(-36 * 24 * time.Hour).Unix()
	body = decodeUsageJSON(t, serveUsageTracker(t, h, http.MethodGet, fmt.Sprintf("/usage/limits?from=%d", from), ""))
	assertJSONEqual(t, "step above 35 days", body["step_seconds"], `3600`)
}
