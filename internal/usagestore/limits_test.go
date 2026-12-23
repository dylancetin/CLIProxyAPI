package usagestore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
)

const limitAuthID = "claude-user@example.com.json"

// limitPoint is one sample in test terms; a zero resets means unknown.
type limitPoint struct {
	at      time.Time
	percent float64
	resets  time.Time
}

func weeklyReading(p limitPoint) []usagestore.LimitReading {
	return []usagestore.LimitReading{{
		Account: "claude-abc", Provider: "claude", Label: "Claude Max", AuthID: limitAuthID,
		Windows: []usagestore.LimitWindowReading{
			{ID: "seven_day", Kind: "weekly", Label: "Weekly", UsedPercent: p.percent, ResetsAt: p.resets},
		},
	}}
}

func recordLimits(t *testing.T, s *usagestore.Store, points ...limitPoint) {
	t.Helper()
	for _, p := range points {
		if err := s.RecordLimits(context.Background(), p.at, weeklyReading(p)); err != nil {
			t.Fatalf("RecordLimits(%s) error = %v", p.at, err)
		}
	}
}

func queryLimits(t *testing.T, s *usagestore.Store, from, to time.Time) usagestore.LimitsResult {
	t.Helper()
	result, err := s.QueryLimits(context.Background(), from, to)
	if err != nil {
		t.Fatalf("QueryLimits() error = %v", err)
	}
	return result
}

// onlyWindow returns the single window of a single-account result.
func onlyWindow(t *testing.T, result usagestore.LimitsResult) usagestore.LimitWindow {
	t.Helper()
	if len(result.Accounts) != 1 || len(result.Accounts[0].Windows) != 1 {
		t.Fatalf("accounts = %+v, want one account with one window", result.Accounts)
	}
	return result.Accounts[0].Windows[0]
}

// quarters returns t0 plus n sampling intervals.
func quarters(n int) time.Time { return t0.Add(time.Duration(n) * usagestore.LimitInterval) }

func TestOpenAddsLimitTablesToExistingVersion1Database(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := usagestore.Open(context.Background(), usagestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	publish(s, attempt{at: t0, provider: "claude", model: "model-a", in: 10})
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	// Without the limit tables this is the schema of the releases before them.
	db := openRaw(t, path)
	if _, err = db.Exec(`DROP TABLE limit_samples; DROP TABLE limit_windows`); err != nil {
		t.Fatal(err)
	}

	s, _ = openStore(t, usagestore.Options{Path: path})
	recordLimits(t, s, limitPoint{at: t0, percent: 21})
	if got := onlyWindow(t, queryLimits(t, s, t0, t0.Add(time.Hour))); len(got.Samples) != 1 {
		t.Fatalf("samples = %+v, want 1", got.Samples)
	}
	if n := countRows(t, db, "usage_events"); n != 1 {
		t.Fatalf("usage_events = %d, want the existing row", n)
	}
	// The previous binary refuses every other version, so a rollback needs this.
	if n := queryInt(t, db, `SELECT COUNT(*) FROM usage_meta WHERE key = 'schema_version' AND value = '1'`); n != 1 {
		t.Fatal("schema_version is not 1 any more")
	}
}

func TestRecordLimitsKeepsOneSamplePerQuarterAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := usagestore.Open(ctx, usagestore.Options{Path: path, Now: newClock(t0).Now})
	if err != nil {
		t.Fatal(err)
	}
	if sampled, errSampled := s.SampledLimitAccounts(ctx, t0); errSampled != nil || len(sampled) != 0 {
		t.Fatalf("SampledLimitAccounts() on an empty store = %v, %v", sampled, errSampled)
	}
	recordLimits(t, s, limitPoint{at: t0.Add(2 * time.Minute), percent: 21})
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	s, _ = openStore(t, usagestore.Options{Path: path})
	for at, want := range map[time.Time]bool{t0: true, t0.Add(15*time.Minute - time.Second): true, quarters(1): false} {
		if sampled, errSampled := s.SampledLimitAccounts(ctx, at); errSampled != nil || sampled["claude-abc"] != want {
			t.Fatalf("SampledLimitAccounts(%s) = %v, %v; want claude-abc %v", at, sampled, errSampled, want)
		}
	}
	recordLimits(t, s, limitPoint{at: t0.Add(9 * time.Minute), percent: 50}, limitPoint{at: quarters(1), percent: 22})
	want := []usagestore.LimitSample{
		{At: t0.Add(2 * time.Minute).Unix(), UsedPercent: 21},
		{At: quarters(1).Unix(), UsedPercent: 22},
	}
	if got := onlyWindow(t, queryLimits(t, s, t0, quarters(4))).Samples; !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %+v, want %+v", got, want)
	}
}

func TestLimitCycles(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "limit_cycles.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name    string
			Now     int64
			Samples [][3]*float64
			Cycles  [][8]any
		}
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("no cases")
	}
	minute := func(n float64) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	unix := func(n any) int64 {
		if n == nil {
			return 0
		}
		return minute(n.(float64)).Unix()
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			clock := newClock(t0)
			s, _ := openStore(t, usagestore.Options{Now: clock.Now})
			for _, sample := range tc.Samples {
				point := limitPoint{at: minute(*sample[0]), percent: *sample[1]}
				if sample[2] != nil {
					point.resets = minute(*sample[2])
				}
				recordLimits(t, s, point)
			}
			clock.Set(minute(float64(tc.Now)))
			want := make([]usagestore.LimitCycle, 0, len(tc.Cycles))
			for _, c := range slices.Backward(tc.Cycles) {
				want = append(want, usagestore.LimitCycle{
					ObservedFrom: unix(c[0]), ObservedTo: unix(c[1]), ResetsAt: unix(c[2]), Ended: c[3].(bool), EarlyReset: c[4].(bool),
					StartPercent: c[5].(float64), PeakPercent: c[6].(float64), LastPercent: c[7].(float64),
				})
			}
			if got := onlyWindow(t, queryLimits(t, s, t0, t0.Add(24*time.Hour))).Cycles; !reflect.DeepEqual(got, want) {
				t.Fatalf("cycles = %+v\nwant     %+v", got, want)
			}
		})
	}
}

func TestLimitCyclesCoverWholeCycleBeyondRange(t *testing.T) {
	s, _ := openStore(t, usagestore.Options{Now: newClock(t0.Add(20 * 24 * time.Hour)).Now})
	day := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
	for n := range 21 {
		week := n / 7
		recordLimits(t, s, limitPoint{at: day(n), percent: float64(10 * (n%7 + 1)), resets: day((week + 1) * 7)})
	}

	// Days 9 to 11 lie inside the second week.
	window := onlyWindow(t, queryLimits(t, s, day(9), day(11)))
	if len(window.Samples) != 3 || window.Samples[0].At != day(9).Unix() || window.Samples[2].At != day(11).Unix() {
		t.Fatalf("samples = %+v, want days 9 to 11 inclusive", window.Samples)
	}
	want := []usagestore.LimitCycle{{
		ResetsAt: day(14).Unix(), Ended: true, ObservedFrom: day(7).Unix(), ObservedTo: day(13).Unix(),
		StartPercent: 10, PeakPercent: 70, LastPercent: 70,
	}}
	if !reflect.DeepEqual(window.Cycles, want) {
		t.Fatalf("cycles = %+v, want %+v", window.Cycles, want)
	}
	if window.Latest.At != day(20).Unix() {
		t.Fatalf("latest = %+v, want the newest sample outside the range", window.Latest)
	}

	// A range without samples still lists the window and its newest sample.
	window = onlyWindow(t, queryLimits(t, s, day(100), day(101)))
	if len(window.Samples) != 0 || len(window.Cycles) != 0 || window.Latest.At != day(20).Unix() {
		t.Fatalf("window outside the range = %+v", window)
	}
}

func TestLimitCyclesAreCappedToTheNewest(t *testing.T) {
	s, _ := openStore(t, usagestore.Options{})
	for n := range 15 {
		recordLimits(t, s, limitPoint{at: quarters(n), percent: 1, resets: quarters(n + 1)})
	}
	cycles := onlyWindow(t, queryLimits(t, s, t0, quarters(15))).Cycles
	if len(cycles) != 12 {
		t.Fatalf("cycles = %d, want 12", len(cycles))
	}
	if cycles[0].ObservedFrom != quarters(14).Unix() || cycles[11].ObservedFrom != quarters(3).Unix() {
		t.Fatalf("cycles run from %d to %d, want the 12 newest first", cycles[0].ObservedFrom, cycles[11].ObservedFrom)
	}
}

func TestLimitSamplesThinAbove35Days(t *testing.T) {
	s, _ := openStore(t, usagestore.Options{})
	for n := range 9 {
		if n != 7 { // a missing sample: the hour falls back to the one before
			recordLimits(t, s, limitPoint{at: quarters(n).Add(3 * time.Second), percent: float64(n)})
		}
	}
	const span = 35 * 24 * time.Hour
	result := queryLimits(t, s, t0, t0.Add(span))
	if got := onlyWindow(t, result); result.Step != usagestore.LimitInterval || len(got.Samples) != 8 {
		t.Fatalf("35 days: step = %s with %d samples, want 15m0s with 8", result.Step, len(got.Samples))
	}

	result = queryLimits(t, s, t0, t0.Add(span+time.Second))
	var percents []float64
	for _, sample := range onlyWindow(t, result).Samples {
		percents = append(percents, sample.UsedPercent)
	}
	if want := []float64{3, 6, 8}; result.Step != time.Hour || !reflect.DeepEqual(percents, want) {
		t.Fatalf("above 35 days: step = %s, percents = %v, want 1h0m0s, %v", result.Step, percents, want)
	}
}

func TestQueryLimitsGroupsAccountsAndSortsWindows(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t, usagestore.Options{})
	if got := queryLimits(t, s, t0, quarters(1)); got.FirstSampleAt != 0 || len(got.Accounts) != 0 {
		t.Fatalf("empty store = %+v", got)
	}
	window := func(id, kind string) usagestore.LimitWindowReading {
		return usagestore.LimitWindowReading{ID: id, Kind: kind, Label: id}
	}
	record := func(at time.Time, readings ...usagestore.LimitReading) {
		t.Helper()
		if err := s.RecordLimits(ctx, at, readings); err != nil {
			t.Fatal(err)
		}
	}
	record(quarters(0),
		usagestore.LimitReading{Account: "codex-1", Provider: "codex", Label: "Codex Pro", AuthID: "c.json", Windows: []usagestore.LimitWindowReading{window("weekly", "weekly")}},
		usagestore.LimitReading{Account: "claude-1", Provider: "claude", Label: "Claude Pro", AuthID: "old.json", Windows: []usagestore.LimitWindowReading{
			window("weekly_scoped:fable", "weekly"), window("other", "other"), window("seven_day", "weekly")}},
	)
	// The plan changed, a window appeared, and others went away.
	record(quarters(1), usagestore.LimitReading{Account: "claude-1", Provider: "claude", Label: "Claude Max", AuthID: "new.json",
		Windows: []usagestore.LimitWindowReading{window("five_hour", "session"), window("seven_day", "weekly")}})

	result := queryLimits(t, s, t0, quarters(4))
	if result.FirstSampleAt != quarters(0).Unix() {
		t.Fatalf("first sample = %d, want %d", result.FirstSampleAt, quarters(0).Unix())
	}
	if len(result.Accounts) != 2 {
		t.Fatalf("accounts = %+v", result.Accounts)
	}
	claude := result.Accounts[0]
	if claude.ID != "claude-1" || claude.Label != "Claude Max" || claude.AuthID != "new.json" || result.Accounts[1].ID != "codex-1" {
		t.Fatalf("accounts = %+v", result.Accounts)
	}
	var ids []string
	for _, w := range claude.Windows {
		ids = append(ids, w.ID)
	}
	if want := []string{"five_hour", "seven_day", "weekly_scoped:fable", "other"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("windows = %v, want %v", ids, want)
	}
	if n := len(claude.Windows[1].Samples); n != 2 {
		t.Fatalf("seven_day samples = %d, want 2", n)
	}
}

func TestLatestLimitFollowsCorrectedClock(t *testing.T) {
	const day = 96 // quarters
	clock := newClock(t0)
	s, path := openStore(t, usagestore.Options{HourlyRetention: 10 * 24 * time.Hour, Now: clock.Now})
	// One sample was stored while the clock was a day ahead.
	recordLimits(t, s, limitPoint{at: quarters(day), percent: 40}, limitPoint{at: quarters(1), percent: 21}, limitPoint{at: quarters(2), percent: 22})
	want := usagestore.LimitSample{At: quarters(2).Unix(), UsedPercent: 22}
	if got := onlyWindow(t, queryLimits(t, s, t0, quarters(4))).Latest; got != want {
		t.Fatalf("latest = %+v, want %+v from after the correction", got, want)
	}

	// The window outlives its last recorded sample while the one from the wrong
	// clock is retained; a sample without its window could end up in a new one.
	// The sweep keeps an hour more than the retention.
	db := openRaw(t, path)
	for _, tc := range []struct {
		quarter int
		rows    int64
	}{{10*day + 8, 1}, {11*day + 8, 0}} {
		clock.Set(quarters(tc.quarter))
		if err := s.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if samples, windows := countRows(t, db, "limit_samples"), countRows(t, db, "limit_windows"); samples != tc.rows || windows != tc.rows {
			t.Fatalf("after %d quarters: %d samples, %d windows; want %d of each", tc.quarter, samples, windows, tc.rows)
		}
	}
}

func TestSweepRemovesOldLimits(t *testing.T) {
	clock := newClock(t0)
	s, path := openStore(t, usagestore.Options{HourlyRetention: 10 * 24 * time.Hour, Now: clock.Now})
	recordLimits(t, s, limitPoint{at: t0, percent: 1}, limitPoint{at: t0.Add(5 * 24 * time.Hour), percent: 2})
	db := openRaw(t, path)
	for _, tc := range []struct {
		days             int
		samples, windows int64
	}{{10, 2, 1}, {11, 1, 1}, {16, 0, 0}} {
		clock.Set(t0.Add(time.Duration(tc.days) * 24 * time.Hour))
		if err := s.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if samples, windows := countRows(t, db, "limit_samples"), countRows(t, db, "limit_windows"); samples != tc.samples || windows != tc.windows {
			t.Fatalf("after %d days: %d samples, %d windows; want %d, %d", tc.days, samples, windows, tc.samples, tc.windows)
		}
	}
}

func TestQueryAccountModels(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	clock := newClock(t0)
	s, path := openStore(t, usagestore.Options{Now: clock.Now, RawRetention: 10 * day})
	at := func(d time.Duration, account, model string, tokens int64) attempt {
		return attempt{at: t0.Add(d), provider: "claude", account: account, model: model, in: tokens}
	}
	publish(s,
		at(0, limitAuthID, "model-a", 1),
		at(20*time.Minute, limitAuthID, "model-a", 10),
		at(50*time.Minute, limitAuthID, "model-b", 100),
		at(50*time.Minute, "other.json", "model-a", 5000),
		at(80*time.Minute, limitAuthID, "model-a", 1000),
		at(20*day, limitAuthID, "model-a", 7),
	)
	flush(t, s)

	type totals map[string][2]int64 // model -> requests, tokens
	query := func(from, to time.Duration) (totals, bool) {
		t.Helper()
		rows, ok, err := s.QueryAccountModels(ctx, limitAuthID, t0.Add(from), t0.Add(to))
		if err != nil {
			t.Fatal(err)
		}
		out := totals{}
		for _, row := range rows {
			out[row.Value] = [2]int64{row.Point.Requests, row.Point.Tokens.Total}
		}
		return out, ok
	}
	check := func(name string, from, to time.Duration, want totals, wantOK bool) {
		t.Helper()
		got, ok := query(from, to)
		if ok != wantOK || (ok && !reflect.DeepEqual(got, want)) {
			t.Fatalf("%s: got %v, %v; want %v, %v", name, got, ok, want, wantOK)
		}
	}
	check("raw events use exact bounds", 20*time.Minute, 80*time.Minute, totals{"model-a": {1, 10}, "model-b": {1, 100}}, true)
	check("empty span", 20*time.Minute, 20*time.Minute, totals{}, true)

	clock.Set(t0.Add(20 * day))
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, openRaw(t, path), "usage_events"); n != 1 {
		t.Fatalf("raw events after the sweep = %d, want 1", n)
	}
	// Raising the retention does not bring the swept events back.
	s.SetRetention(0, 0)
	check("rollups round to the nearest hour", 20*time.Minute, 80*time.Minute, totals{"model-a": {2, 11}, "model-b": {1, 100}}, true)
	check("next span does not repeat the hour", 80*time.Minute, 150*time.Minute, totals{"model-a": {1, 1000}}, true)
	check("span too short for rollups", 40*time.Minute, 55*time.Minute, nil, false)
	check("short span without traffic", 5*day, 5*day+15*time.Minute, totals{}, true)
	check("raw events are retained again", 20*day-time.Minute, 20*day+time.Minute, totals{"model-a": {1, 7}}, true)
}

func TestLimitMethodsAfterClose(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t, usagestore.Options{})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	_, errSampled := s.SampledLimitAccounts(ctx, t0)
	_, errQuery := s.QueryLimits(ctx, t0, quarters(1))
	_, _, errModels := s.QueryAccountModels(ctx, limitAuthID, t0, quarters(1))
	errRecord := s.RecordLimits(ctx, t0, weeklyReading(limitPoint{at: t0}))
	for name, err := range map[string]error{"SampledLimitAccounts": errSampled, "QueryLimits": errQuery, "QueryAccountModels": errModels, "RecordLimits": errRecord} {
		if !errors.Is(err, usagestore.ErrClosed) {
			t.Fatalf("%s after Close = %v, want ErrClosed", name, err)
		}
	}
}
