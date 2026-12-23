package clientquota

import (
	"context"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
	log "github.com/sirupsen/logrus"
)

// limitRetryDelay spaces the retries of a failed account within its quarter: at
// most three, because the upstream usage endpoints are rate limited. It exceeds
// cacheTTL, so a retry never reads the failure back from the cache.
const limitRetryDelay = 4 * time.Minute

// StartSampler records the quota windows of every eligible account into store
// once per wall-clock quarter, starting now for accounts the current quarter has
// no sample of. It works independently of quota-endpoint.enabled. The returned
// stop waits for the sampler to let go of store, so the store can close next.
func (s *Service) StartSampler(store *usagestore.Store) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runSampler(ctx, store)
	}()
	return func() {
		cancel()
		<-done
	}
}

func (s *Service) runSampler(ctx context.Context, store *usagestore.Store) {
	for {
		complete, err := s.sample(ctx, store)
		if err != nil && ctx.Err() == nil {
			log.WithError(err).Warn("limits history: failed to record a sample")
		}
		// Computing the wait from the wall clock every time realigns the sampler
		// after a suspend or a clock change. Waking slightly early is harmless:
		// the finished quarter already has its samples.
		now := s.now()
		wait := usagestore.LimitQuarter(now).Add(usagestore.LimitInterval).Sub(now)
		if !complete {
			wait = min(wait, limitRetryDelay)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.after(wait):
		}
	}
}

// sample records the current quarter for the accounts it has no sample of yet.
// It leaves out accounts whose fetch failed and then reports complete as false;
// if the quarter ends that way, their history has a gap.
func (s *Service) sample(ctx context.Context, store *usagestore.Store) (complete bool, err error) {
	cfg := s.config()
	if cfg == nil {
		return true, nil
	}
	quarter := usagestore.LimitQuarter(s.now())
	sampled, err := store.SampledLimitAccounts(ctx, quarter)
	if err != nil {
		return false, err
	}
	missing := map[string]bool{}
	for _, qa := range s.eligibleAuths() {
		if !sampled[qa.id] {
			missing[qa.id] = true
		}
	}
	if len(missing) == 0 {
		return true, nil
	}

	type outcome struct {
		snap *snapshot
		err  error
	}
	result := make(chan outcome, 1)
	// The refresh may be shared with /v1/quota callers and has its own deadline,
	// so stopping the sampler abandons it instead of waiting for the upstream.
	go func() {
		snap, errSnapshot := s.limitSnapshot(cfg, missing, len(sampled) > 0)
		result <- outcome{snap: snap, err: errSnapshot}
	}()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case out := <-result:
		if out.err != nil {
			return false, out.err
		}
		var readings []usagestore.LimitReading
		for _, reading := range out.snap.readings {
			if missing[reading.Account] {
				readings = append(readings, reading)
			}
		}
		at := out.snap.at
		if at.Before(quarter) {
			// A response cached just before the quarter began still counts for it.
			at = quarter
		}
		if err = store.RecordLimits(ctx, at, readings); err != nil {
			return false, err
		}
		return len(readings) == len(missing), nil
	}
}

// limitSnapshot returns a snapshot with the accounts in missing. It shares the
// refresh and cache of /v1/quota unless that is stale and partial is set: then
// it fetches only those accounts, so a broken one costs the others nothing.
func (s *Service) limitSnapshot(cfg *config.Config, missing map[string]bool, partial bool) (*snapshot, error) {
	if _, ok := s.fresh(); ok || !partial {
		return s.snapshot(cfg)
	}
	_, readings := s.refresh(cfg, missing)
	return &snapshot{at: s.now(), readings: readings}, nil
}

// limitReading converts one successful fetch into its stored form.
func limitReading(qa quotaAuth, label string, windows []Window) usagestore.LimitReading {
	reading := usagestore.LimitReading{
		Account:  qa.id,
		Provider: qa.provider,
		Label:    label,
		AuthID:   qa.auth.ID,
		Windows:  make([]usagestore.LimitWindowReading, 0, len(windows)),
	}
	for _, window := range windows {
		reading.Windows = append(reading.Windows, usagestore.LimitWindowReading{
			ID:          window.ID,
			Kind:        window.Kind,
			Label:       window.Label,
			UsedPercent: window.UsedPercent,
			ResetsAt:    parseISOTime(window.ResetsAt),
		})
	}
	return reading
}
