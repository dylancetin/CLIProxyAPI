package clientquota

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
	log "github.com/sirupsen/logrus"
)

// StartSampler records the quota windows of every eligible account into store
// once per wall-clock quarter, starting now when the current quarter has no
// sample yet. It works independently of quota-endpoint.enabled. The returned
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
		if err := s.sample(ctx, store); err != nil && ctx.Err() == nil {
			log.WithError(err).Warn("limits history: failed to record a sample")
		}
		// Computing the wait from the wall clock every time realigns the sampler
		// after a suspend or a clock change. Waking slightly early is harmless:
		// the finished quarter already has its sample.
		now := s.now()
		next := usagestore.LimitQuarter(now).Add(usagestore.LimitInterval)
		select {
		case <-ctx.Done():
			return
		case <-s.after(next.Sub(now)):
		}
	}
}

// sample records the current quarter unless it already has a sample. Accounts
// whose fetch failed are left out, which leaves a gap in their history.
func (s *Service) sample(ctx context.Context, store *usagestore.Store) error {
	cfg := s.config()
	if cfg == nil {
		return nil
	}
	quarter := usagestore.LimitQuarter(s.now())
	exists, err := store.HasLimitSamples(ctx, quarter)
	if err != nil || exists {
		return err
	}

	type outcome struct {
		snap *snapshot
		err  error
	}
	result := make(chan outcome, 1)
	// The refresh may be shared with /v1/quota callers and has its own deadline,
	// so stopping the sampler abandons it instead of waiting for the upstream.
	go func() {
		snap, errSnapshot := s.snapshot(cfg)
		result <- outcome{snap: snap, err: errSnapshot}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case out := <-result:
		if out.err != nil {
			return out.err
		}
		at := out.snap.at
		if at.Before(quarter) {
			// A response cached just before the quarter began still counts for it.
			at = quarter
		}
		return store.RecordLimits(ctx, at, out.snap.readings)
	}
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
