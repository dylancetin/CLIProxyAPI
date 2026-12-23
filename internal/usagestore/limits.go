package usagestore

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// LimitInterval is the spacing of stored limit samples, aligned to wall-clock quarters.
	LimitInterval = 15 * time.Minute

	// Ranges longer than limitThinAfter return the last sample of each limitThinStep.
	limitThinAfter = 35 * 24 * time.Hour
	limitThinStep  = time.Hour

	// limitCyclePadding is how far QueryLimits reads beyond the range so that a
	// cycle the range cuts is seen whole. It exceeds the longest quota window
	// (monthly), so only windows without reset times can still be cut.
	limitCyclePadding = 35 * 24 * time.Hour

	// maxLimitCycles caps the cycles returned per window.
	maxLimitCycles = 12

	// limitResetJitter is how many seconds a reset time may move without being a new one.
	limitResetJitter = int64(10 * time.Minute / time.Second)

	// limitResetDrop is the fall in used percent that marks a reset by itself.
	limitResetDrop = 5
)

// LimitReading is one account's quota windows from a successful upstream fetch.
type LimitReading struct {
	// Account is the public account ID, safe to show.
	Account  string
	Provider string
	Label    string
	// AuthID is the credential's Event.Account; it links the limits to usage and must not be shown.
	AuthID  string
	Windows []LimitWindowReading
}

// LimitWindowReading is the state of one quota window at fetch time.
type LimitWindowReading struct {
	ID          string
	Kind        string
	Label       string
	UsedPercent float64
	// ResetsAt is zero when unknown.
	ResetsAt time.Time
}

// LimitSample is one stored reading. Times are unix seconds.
type LimitSample struct {
	At          int64
	UsedPercent float64
	// ResetsAt is 0 when unknown.
	ResetsAt int64
}

// LimitCycle is the part of a window between two resets. Times are unix seconds.
type LimitCycle struct {
	// ResetsAt is the last known reset time, 0 when unknown.
	ResetsAt int64
	// Ended is true once a newer cycle exists or ResetsAt has passed.
	Ended bool
	// EarlyReset marks a cycle that began with a drop in used percent before the
	// previous one was due to reset. A reset time that moved forward does not set it.
	EarlyReset                             bool
	ObservedFrom, ObservedTo               int64
	StartPercent, PeakPercent, LastPercent float64
}

// LimitWindow is the history of one quota window.
type LimitWindow struct {
	ID    string
	Kind  string
	Label string
	// Latest is the last recorded sample, even outside the queried range.
	Latest LimitSample
	// Samples lie within the queried range, oldest first.
	Samples []LimitSample
	// Cycles overlap the queried range, newest first.
	Cycles []LimitCycle
}

// LimitAccount is one account with every window it has samples for.
type LimitAccount struct {
	ID       string
	Provider string
	Label    string
	// AuthID is internal; see LimitReading.
	AuthID  string
	Windows []LimitWindow
}

// LimitsResult is the response of QueryLimits.
type LimitsResult struct {
	// Step is the sample spacing after thinning.
	Step time.Duration
	// FirstSampleAt is the oldest stored sample in unix seconds, 0 without samples.
	FirstSampleAt int64
	Accounts      []LimitAccount
}

// LimitQuarter returns the start of the sampling quarter containing t.
func LimitQuarter(t time.Time) time.Time {
	return t.Truncate(LimitInterval)
}

// SampledLimitAccounts returns the public IDs of the accounts that have a stored
// sample in the quarter containing at.
func (s *Store) SampledLimitAccounts(ctx context.Context, at time.Time) (map[string]bool, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT DISTINCT w.account_id FROM limit_samples s JOIN limit_windows w ON w.id = s.window_ref
		WHERE s.quarter_start = ?`, LimitQuarter(at).Unix())
	if err != nil {
		return nil, s.limitsError("check samples", err)
	}
	defer closeRows(rows)
	accounts := map[string]bool{}
	for rows.Next() {
		var account string
		if err = rows.Scan(&account); err != nil {
			return nil, s.limitsError("check samples", err)
		}
		accounts[account] = true
	}
	if err = rows.Err(); err != nil {
		return nil, s.limitsError("check samples", err)
	}
	return accounts, nil
}

// last_quarter follows every write, also back in time: a sample stored while the
// clock was ahead must not stay the latest one after the clock is corrected.
const upsertLimitWindowSQL = `INSERT INTO limit_windows (
    account_id, window_id, provider, account_label, auth_id, kind, label, last_quarter
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (account_id, window_id) DO UPDATE SET
    provider = excluded.provider,
    account_label = excluded.account_label,
    auth_id = excluded.auth_id,
    kind = excluded.kind,
    label = excluded.label,
    last_quarter = excluded.last_quarter
RETURNING id`

// RecordLimits stores readings taken at at. A window keeps the first sample of each quarter.
func (s *Store) RecordLimits(ctx context.Context, at time.Time, readings []LimitReading) (err error) {
	if s.isClosed() {
		return ErrClosed
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return s.limitsError("begin samples", err)
	}
	defer func() {
		if err == nil {
			return
		}
		if errRollback := tx.Rollback(); errRollback != nil && !errors.Is(errRollback, sql.ErrTxDone) {
			log.WithError(errRollback).Error("usagestore: rollback limit samples")
		}
	}()
	quarter := LimitQuarter(at).Unix()
	for _, reading := range readings {
		for _, window := range reading.Windows {
			var ref int64
			if err = tx.QueryRowContext(ctx, upsertLimitWindowSQL,
				reading.Account, window.ID, reading.Provider, reading.Label, strings.TrimSpace(reading.AuthID),
				window.Kind, window.Label, quarter).Scan(&ref); err != nil {
				return s.limitsError("upsert window", err)
			}
			var resetsAt int64
			if !window.ResetsAt.IsZero() {
				resetsAt = window.ResetsAt.Unix()
			}
			if _, err = tx.ExecContext(ctx,
				`INSERT INTO limit_samples (quarter_start, window_ref, at, used_percent, resets_at)
				VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
				quarter, ref, at.Unix(), window.UsedPercent, resetsAt); err != nil {
				return s.limitsError("insert sample", err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return s.limitsError("commit samples", err)
	}
	return nil
}

// QueryLimits returns every recorded window with its samples within [from, to]
// and the cycles overlapping that range.
func (s *Store) QueryLimits(ctx context.Context, from, to time.Time) (LimitsResult, error) {
	if s.isClosed() {
		return LimitsResult{}, ErrClosed
	}
	if !to.After(from) {
		return LimitsResult{}, fmt.Errorf("%w: to must be after from", ErrInvalidQuery)
	}
	result := LimitsResult{Step: LimitInterval}
	if to.Sub(from) > limitThinAfter {
		result.Step = limitThinStep
	}
	err := s.readDB.QueryRowContext(ctx, `SELECT at FROM limit_samples ORDER BY quarter_start LIMIT 1`).Scan(&result.FirstSampleAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return LimitsResult{}, s.limitsError("query first sample", err)
	}
	samples, err := s.limitSamples(ctx, from.Add(-limitCyclePadding), to.Add(limitCyclePadding))
	if err != nil {
		return LimitsResult{}, s.limitsError("query samples", err)
	}
	result.Accounts, err = s.limitAccounts(ctx, func(ref int64, window *LimitWindow) {
		window.Samples = thinLimitSamples(samples[ref], from.Unix(), to.Unix(), result.Step)
		window.Cycles = recentLimitCycles(splitLimitCycles(samples[ref], s.now().Unix()), from.Unix(), to.Unix())
	})
	if err != nil {
		return LimitsResult{}, s.limitsError("query windows", err)
	}
	return result, nil
}

// limitSamples returns the samples of [from, to] by window row ID, oldest first.
func (s *Store) limitSamples(ctx context.Context, from, to time.Time) (map[int64][]LimitSample, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT window_ref, at, used_percent, resets_at FROM limit_samples
		WHERE quarter_start >= ? AND quarter_start <= ? ORDER BY quarter_start`,
		LimitQuarter(from).Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	out := map[int64][]LimitSample{}
	for rows.Next() {
		var ref int64
		var sample LimitSample
		if err = rows.Scan(&ref, &sample.At, &sample.UsedPercent, &sample.ResetsAt); err != nil {
			return nil, err
		}
		out[ref] = append(out[ref], sample)
	}
	return out, rows.Err()
}

// limitAccounts lists accounts by provider and ID with their windows, shortest
// kind first, and calls fill for each window with its row ID.
func (s *Store) limitAccounts(ctx context.Context, fill func(int64, *LimitWindow)) ([]LimitAccount, error) {
	// The newest row of an account comes last, so its label and credential win.
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT w.id, w.account_id, w.provider, w.account_label, w.auth_id, w.window_id, w.kind, w.label,
		    s.at, s.used_percent, s.resets_at
		FROM limit_windows w JOIN limit_samples s ON s.quarter_start = w.last_quarter AND s.window_ref = w.id
		ORDER BY w.provider, w.account_id, w.last_quarter, w.id`)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var accounts []LimitAccount
	for rows.Next() {
		var ref int64
		var account LimitAccount
		var window LimitWindow
		if err = rows.Scan(&ref, &account.ID, &account.Provider, &account.Label, &account.AuthID,
			&window.ID, &window.Kind, &window.Label,
			&window.Latest.At, &window.Latest.UsedPercent, &window.Latest.ResetsAt); err != nil {
			return nil, err
		}
		fill(ref, &window)
		if n := len(accounts); n > 0 && accounts[n-1].ID == account.ID {
			account.Windows = accounts[n-1].Windows
			accounts = accounts[:n-1]
		}
		account.Windows = append(account.Windows, window)
		accounts = append(accounts, account)
	}
	for _, account := range accounts {
		slices.SortFunc(account.Windows, func(a, b LimitWindow) int {
			return cmp.Or(cmp.Compare(limitKindRank(a.Kind), limitKindRank(b.Kind)), strings.Compare(a.ID, b.ID))
		})
	}
	return accounts, rows.Err()
}

func limitKindRank(kind string) int {
	if i := slices.Index([]string{"session", "weekly", "monthly"}, kind); i >= 0 {
		return i
	}
	return 3
}

// thinLimitSamples returns the samples within [from, to], keeping only the last
// one of each step.
func thinLimitSamples(samples []LimitSample, from, to int64, step time.Duration) []LimitSample {
	seconds := int64(step / time.Second)
	var out []LimitSample
	for _, sample := range samples {
		if sample.At < from || sample.At > to {
			continue
		}
		if n := len(out); n > 0 && out[n-1].At/seconds == sample.At/seconds {
			out[n-1] = sample
			continue
		}
		out = append(out, sample)
	}
	return out
}

// splitLimitCycles splits one window's samples, oldest first, into its cycles, oldest first.
// splitCycles in internal/managementasset/limits.js follows the same rules to place the reset
// marks of its graph; testdata/limit_cycles.json holds the cases both must pass.
func splitLimitCycles(samples []LimitSample, now int64) []LimitCycle {
	var cycles []LimitCycle
	// staleReset is the previous cycle's reset time plus jitter. The upstream can
	// report it for a moment after the reset, when it says nothing about the new cycle.
	var staleReset int64
	for i, sample := range samples {
		starts, early := i == 0, false
		if i > 0 {
			current := &cycles[len(cycles)-1]
			// A reset within the jitter of its schedule is on time.
			due := current.ResetsAt > 0 && sample.At >= current.ResetsAt-limitResetJitter
			switch {
			case current.ResetsAt > 0 && sample.ResetsAt > current.ResetsAt+limitResetJitter:
				// A window nobody has used yet has no fixed end: the upstream reports
				// "now + length" on every fetch. That is still one idle cycle.
				starts = due || current.PeakPercent > 0
			case current.ResetsAt > 0 && sample.ResetsAt == 0 && sample.At >= current.ResetsAt:
				// The upstream drops the reset time of a window that has not been used since its reset.
				starts = true
			case samples[i-1].UsedPercent-sample.UsedPercent >= limitResetDrop:
				starts, early = true, current.ResetsAt > 0 && !due
			}
			if starts {
				current.Ended = true
				staleReset = 0
				if due {
					staleReset = current.ResetsAt + limitResetJitter
				}
			}
		}
		if starts {
			cycles = append(cycles, LimitCycle{EarlyReset: early, ObservedFrom: sample.At, StartPercent: sample.UsedPercent})
		}
		cycle := &cycles[len(cycles)-1]
		cycle.ObservedTo = sample.At
		cycle.LastPercent = sample.UsedPercent
		cycle.PeakPercent = max(cycle.PeakPercent, sample.UsedPercent)
		if sample.ResetsAt > staleReset {
			cycle.ResetsAt = sample.ResetsAt
		}
	}
	if n := len(cycles); n > 0 && cycles[n-1].ResetsAt > 0 && cycles[n-1].ResetsAt <= now {
		cycles[n-1].Ended = true
	}
	return cycles
}

// recentLimitCycles returns the newest cycles overlapping [from, to], newest first.
func recentLimitCycles(cycles []LimitCycle, from, to int64) []LimitCycle {
	var out []LimitCycle
	for _, cycle := range slices.Backward(cycles) {
		if len(out) == maxLimitCycles {
			break
		}
		if cycle.ObservedFrom <= to && cycle.ObservedTo >= from {
			out = append(out, cycle)
		}
	}
	return out
}

// QueryAccountModels returns the totals per model of one credential's attempts
// within [from, to), most tokens first and without cost. It reads raw events
// while they cover the whole span. Otherwise it reads hourly rollups with both
// ends rounded to the nearest hour, so that adjacent spans share no hour; ok is
// false when the span is too short for that.
func (s *Store) QueryAccountModels(ctx context.Context, authID string, from, to time.Time) (rows []BreakdownRow, ok bool, err error) {
	if s.isClosed() {
		return nil, false, ErrClosed
	}
	if !to.After(from) {
		return nil, true, nil
	}
	covered, err := s.rawEventsCover(ctx, from, to)
	if err != nil {
		return nil, false, s.limitsError("check raw events", err)
	}
	if covered {
		rows, err = s.accountModelsFromEvents(ctx, authID, from, to)
		if err != nil {
			return nil, false, s.limitsError("query account models", err)
		}
		return rows, true, nil
	}
	start, end := from.Round(time.Hour), to.Round(time.Hour)
	if !end.After(start) {
		return nil, false, nil
	}
	rows, err = s.QueryBreakdown(ctx, start, end, DimModel, map[Dimension][]string{DimAccount: {authID}}, nil)
	return rows, err == nil, err
}

// rawEventsCover reports whether usage_events still holds every attempt of the
// hours overlapping [from, to]. It counts them against the rollups instead of
// trusting the retention setting, because raising that setting does not bring
// swept rows back.
func (s *Store) rawEventsCover(ctx context.Context, from, to time.Time) (covered bool, err error) {
	start, end := hourStart(from), hourStart(to)
	err = s.readDB.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM usage_events WHERE hour_start >= ? AND hour_start <= ?) >=
		    (SELECT COALESCE(SUM(requests), 0) FROM usage_hourly WHERE hour_start >= ? AND hour_start <= ?)`,
		start, end, start, end).Scan(&covered)
	return covered, err
}

func (s *Store) accountModelsFromEvents(ctx context.Context, authID string, from, to time.Time) ([]BreakdownRow, error) {
	// The hour_start bounds are implied by the timestamp bounds; they select the index.
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT model, COUNT(*), SUM(failed), SUM(input_uncached), SUM(input_cache_read), SUM(input_cache_write),
		    SUM(output_reasoning), SUM(output_other), SUM(unclassified), SUM(total_tokens)
		FROM usage_events
		WHERE hour_start >= ? AND hour_start <= ? AND requested_at_ms >= ? AND requested_at_ms < ? AND account = ?
		GROUP BY model`,
		hourStart(from), hourStart(to), from.UnixMilli(), to.UnixMilli(), authID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []BreakdownRow
	for rows.Next() {
		var row BreakdownRow
		p := &row.Point
		if err = rows.Scan(&row.Value, &p.Requests, &p.Failures, &p.Tokens.InputUncached, &p.Tokens.InputCacheRead,
			&p.Tokens.InputCacheWrite, &p.Tokens.OutputReasoning, &p.Tokens.OutputOther, &p.Tokens.Unclassified,
			&p.Tokens.Total); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b BreakdownRow) int {
		return cmp.Or(comparePoints(a.Point, b.Point), strings.Compare(a.Value, b.Value))
	})
	return out, rows.Err()
}

// limitsError wraps err, or returns ErrClosed when a concurrent Close caused it.
func (s *Store) limitsError(action string, err error) error {
	if s.isClosed() {
		return ErrClosed
	}
	return fmt.Errorf("usagestore: %s: %w", action, err)
}
