package usagestore_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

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
	reset := quarters(4)
	next := reset.Add(7 * 24 * time.Hour)
	later := t0.Add(300 * 24 * time.Hour)
	type cycle struct {
		resets            time.Time
		ended, early      bool
		from, to          int
		start, peak, last float64
	}
	for _, tc := range []struct {
		name   string
		points []limitPoint
		now    time.Time
		// want lists cycles newest first.
		want []cycle
	}{
		{
			name:   "running cycle",
			points: []limitPoint{{quarters(0), 10, reset}, {quarters(1), 12, reset}},
			now:    quarters(1),
			want:   []cycle{{resets: reset, from: 0, to: 1, start: 10, peak: 12, last: 12}},
		},
		{
			name:   "ends when the reset passes without a newer cycle",
			points: []limitPoint{{quarters(0), 10, reset}},
			now:    reset,
			want:   []cycle{{resets: reset, ended: true, start: 10, peak: 10, last: 10}},
		},
		{
			name:   "normal reset",
			points: []limitPoint{{quarters(2), 80, reset}, {quarters(3), 87, reset}, {quarters(4), 1, next}, {quarters(5), 3, next}},
			now:    quarters(5),
			want: []cycle{
				{resets: next, from: 4, to: 5, start: 1, peak: 3, last: 3},
				{resets: reset, ended: true, from: 2, to: 3, start: 80, peak: 87, last: 87},
			},
		},
		{
			name: "reset time jitter and small drops stay in the cycle",
			points: []limitPoint{
				{quarters(0), 40, next}, {quarters(1), 41, next.Add(10 * time.Minute)},
				{quarters(2), 36.5, next.Add(-3 * time.Second)}, {quarters(3), 42, next.Add(2 * time.Second)},
			},
			now:  quarters(3),
			want: []cycle{{resets: next.Add(2 * time.Second), from: 0, to: 3, start: 40, peak: 42, last: 42}},
		},
		{
			name:   "early reset keeps resets_at",
			points: []limitPoint{{quarters(0), 85, next}, {quarters(1), 87, next}, {quarters(2), 21, next}, {quarters(3), 22, next}},
			now:    quarters(3),
			want: []cycle{
				{resets: next, early: true, from: 2, to: 3, start: 21, peak: 22, last: 22},
				{resets: next, ended: true, from: 0, to: 1, start: 85, peak: 87, last: 87},
			},
		},
		{
			name:   "a drop of exactly 5 points is a reset",
			points: []limitPoint{{quarters(0), 5, next}, {quarters(1), 0, next}},
			now:    quarters(1),
			want: []cycle{
				{resets: next, early: true, from: 1, to: 1},
				{resets: next, ended: true, start: 5, peak: 5, last: 5},
			},
		},
		{
			name:   "upstream reports the old reset time just after a scheduled reset",
			points: []limitPoint{{quarters(3), 87, reset}, {quarters(4), 0, reset}, {quarters(5), 1, next}},
			now:    quarters(5),
			want: []cycle{
				{resets: next, from: 4, to: 5, start: 0, peak: 1, last: 1},
				{resets: reset, ended: true, from: 3, to: 3, start: 87, peak: 87, last: 87},
			},
		},
		{
			name:   "window without a reset time between uses",
			points: []limitPoint{{quarters(3), 40, reset}, {quarters(5), 0, time.Time{}}, {quarters(6), 0, time.Time{}}, {quarters(7), 2, next}},
			now:    quarters(7),
			want: []cycle{
				{resets: next, from: 5, to: 7, start: 0, peak: 2, last: 2},
				{resets: reset, ended: true, from: 3, to: 3, start: 40, peak: 40, last: 40},
			},
		},
		{
			name: "unused window whose end slides is one cycle",
			points: []limitPoint{
				{quarters(0), 0, quarters(20)}, {quarters(1), 0, quarters(21)}, {quarters(2), 0, quarters(22)},
				{quarters(3), 4, quarters(22)}, {quarters(22), 0, quarters(42)},
			},
			now: quarters(22),
			want: []cycle{
				{resets: quarters(42), from: 22, to: 22},
				{resets: quarters(22), ended: true, from: 0, to: 3, start: 0, peak: 4, last: 4},
			},
		},
		{
			name:   "unused cycles still end at their reset",
			points: []limitPoint{{quarters(3), 0, reset}, {quarters(4), 0, next}},
			now:    later,
			want: []cycle{
				{resets: next, ended: true, from: 4, to: 4},
				{resets: reset, ended: true, from: 3, to: 3},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock(t0)
			s, _ := openStore(t, usagestore.Options{Now: clock.Now})
			recordLimits(t, s, tc.points...)
			clock.Set(tc.now)
			want := make([]usagestore.LimitCycle, 0, len(tc.want))
			for _, c := range tc.want {
				cycle := usagestore.LimitCycle{
					Ended: c.ended, EarlyReset: c.early, ResetsAt: c.resets.Unix(),
					ObservedFrom: quarters(c.from).Unix(), ObservedTo: quarters(c.to).Unix(),
					StartPercent: c.start, PeakPercent: c.peak, LastPercent: c.last,
				}
				want = append(want, cycle)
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
