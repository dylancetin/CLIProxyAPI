package management

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clientquota"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
)

// Times below accounts, and first_sample_at, are unix seconds; null means unknown.

type usageLimitsResponse struct {
	IntervalSeconds int64                   `json:"interval_seconds"`
	StepSeconds     int64                   `json:"step_seconds"`
	From            string                  `json:"from"`
	To              string                  `json:"to"`
	FirstSampleAt   *int64                  `json:"first_sample_at"`
	Accounts        []usageLimitAccountJSON `json:"accounts"`
}

type usageLimitAccountJSON struct {
	ID       string                 `json:"id"`
	Provider string                 `json:"provider"`
	Label    string                 `json:"label"`
	Windows  []usageLimitWindowJSON `json:"windows"`
}

type usageLimitWindowJSON struct {
	ID     string               `json:"id"`
	Kind   string               `json:"kind"`
	Label  string               `json:"label"`
	Latest usageLimitLatestJSON `json:"latest"`
	// Samples are [at, used_percent, resets_at] triples.
	Samples [][3]any              `json:"samples"`
	Cycles  []usageLimitCycleJSON `json:"cycles"`
}

type usageLimitLatestJSON struct {
	At          int64   `json:"at"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    *int64  `json:"resets_at"`
}

type usageLimitCycleJSON struct {
	ResetsAt     *int64  `json:"resets_at"`
	Ended        bool    `json:"ended"`
	EarlyReset   bool    `json:"early_reset"`
	ObservedFrom int64   `json:"observed_from"`
	ObservedTo   int64   `json:"observed_to"`
	StartPercent float64 `json:"start_percent"`
	PeakPercent  float64 `json:"peak_percent"`
	LastPercent  float64 `json:"last_percent"`
	// Usage is null when the window's traffic cannot be told from the stored usage.
	Usage *usageLimitTrafficJSON `json:"usage"`
}

type usageLimitTrafficJSON struct {
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
	// CostUSD is null when there was traffic but none of its models has a price.
	CostUSD        *float64              `json:"cost_usd"`
	UnpricedModels []string              `json:"unpriced_models"`
	Models         []usageLimitModelJSON `json:"models"`
}

type usageLimitModelJSON struct {
	Model    string   `json:"model"`
	Requests int64    `json:"requests"`
	Tokens   int64    `json:"tokens"`
	CostUSD  *float64 `json:"cost_usd"`
}

// GetUsageLimits returns the recorded history of every subscription limit.
func (h *Handler) GetUsageLimits(c *gin.Context) {
	store, source, ok := h.requireUsageTracker(c)
	if !ok {
		return
	}
	from, to, errRange := parseUsageRange(c)
	if errRange != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errRange.Error()})
		return
	}
	ctx := c.Request.Context()
	result, errLimits := store.QueryLimits(ctx, from, to)
	if errLimits != nil {
		usageQueryFailed(c, "limits", errLimits)
		return
	}
	traffic := limitTraffic{store: store, prices: source.Get(), spans: map[limitSpan]limitSpanModels{}}
	resp := usageLimitsResponse{
		IntervalSeconds: int64(usagestore.LimitInterval / time.Second),
		StepSeconds:     int64(result.Step / time.Second),
		From:            formatUsageTime(from),
		To:              formatUsageTime(to),
		FirstSampleAt:   unixOrNull(result.FirstSampleAt),
		Accounts:        make([]usageLimitAccountJSON, 0, len(result.Accounts)),
	}
	for _, account := range result.Accounts {
		// AuthID stays out of the response; it only selects the traffic.
		item := usageLimitAccountJSON{
			ID:       account.ID,
			Provider: account.Provider,
			Label:    account.Label,
			Windows:  make([]usageLimitWindowJSON, 0, len(account.Windows)),
		}
		for _, window := range account.Windows {
			windowJSON, errTraffic := buildUsageLimitWindow(ctx, &traffic, account.AuthID, window)
			if errTraffic != nil {
				usageQueryFailed(c, "limits", errTraffic)
				return
			}
			item.Windows = append(item.Windows, windowJSON)
		}
		resp.Accounts = append(resp.Accounts, item)
	}
	c.JSON(http.StatusOK, resp)
}

func buildUsageLimitWindow(ctx context.Context, traffic *limitTraffic, authID string, window usagestore.LimitWindow) (usageLimitWindowJSON, error) {
	out := usageLimitWindowJSON{
		ID:    window.ID,
		Kind:  window.Kind,
		Label: window.Label,
		Latest: usageLimitLatestJSON{
			At:          window.Latest.At,
			UsedPercent: window.Latest.UsedPercent,
			ResetsAt:    unixOrNull(window.Latest.ResetsAt),
		},
		Samples: make([][3]any, 0, len(window.Samples)),
		Cycles:  make([]usageLimitCycleJSON, 0, len(window.Cycles)),
	}
	for _, sample := range window.Samples {
		out.Samples = append(out.Samples, [3]any{sample.At, sample.UsedPercent, unixOrNull(sample.ResetsAt)})
	}
	for _, cycle := range window.Cycles {
		usage, errUsage := traffic.of(ctx, authID, window.ID, cycle)
		if errUsage != nil {
			return usageLimitWindowJSON{}, errUsage
		}
		out.Cycles = append(out.Cycles, usageLimitCycleJSON{
			ResetsAt:     unixOrNull(cycle.ResetsAt),
			Ended:        cycle.Ended,
			EarlyReset:   cycle.EarlyReset,
			ObservedFrom: cycle.ObservedFrom,
			ObservedTo:   cycle.ObservedTo,
			StartPercent: cycle.StartPercent,
			PeakPercent:  cycle.PeakPercent,
			LastPercent:  cycle.LastPercent,
			Usage:        usage,
		})
	}
	return out, nil
}

type limitSpan struct {
	authID   string
	from, to int64
}

type limitSpanModels struct {
	rows []usagestore.BreakdownRow
	ok   bool
}

// limitTraffic computes cycle traffic. The windows of one account often share
// their cycles, so it loads each span once per request.
type limitTraffic struct {
	store  usageSeriesStore
	prices usagestore.Prices
	spans  map[limitSpan]limitSpanModels
}

// of returns the traffic the window counts during the observed part of cycle,
// or nil when it cannot be computed.
func (t *limitTraffic) of(ctx context.Context, authID, windowID string, cycle usagestore.LimitCycle) (*usageLimitTrafficJSON, error) {
	counts, ok := clientquota.WindowModels(windowID)
	if !ok || authID == "" {
		return nil, nil
	}
	span := limitSpan{authID: authID, from: cycle.ObservedFrom, to: cycle.ObservedTo}
	models, loaded := t.spans[span]
	if !loaded {
		var errModels error
		models.rows, models.ok, errModels = t.store.QueryAccountModels(ctx, authID, time.Unix(span.from, 0), time.Unix(span.to, 0))
		if errModels != nil {
			return nil, errModels
		}
		t.spans[span] = models
	}
	if !models.ok {
		return nil, nil
	}
	out := &usageLimitTrafficJSON{UnpricedModels: []string{}, Models: []usageLimitModelJSON{}}
	var total float64
	for _, row := range models.rows {
		if !counts(row.Value) {
			continue
		}
		item := usageLimitModelJSON{Model: row.Value, Requests: row.Point.Requests, Tokens: row.Point.Tokens.Total}
		if _, priced := t.prices.Lookup(row.Value); priced {
			cost := t.prices.Cost(row.Value, row.Point.Tokens)
			item.CostUSD = &cost
			total += cost
		} else {
			out.UnpricedModels = append(out.UnpricedModels, row.Value)
		}
		out.Requests += item.Requests
		out.Tokens += item.Tokens
		out.Models = append(out.Models, item)
	}
	if len(out.Models) == 0 || len(out.UnpricedModels) < len(out.Models) {
		out.CostUSD = &total
	}
	return out, nil
}

// unixOrNull maps the store's 0 for an unknown time to null.
func unixOrNull(seconds int64) *int64 {
	if seconds == 0 {
		return nil
	}
	return &seconds
}
