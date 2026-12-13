package auth

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

// claudeQuotaProbeTick is how often the probe loop re-evaluates eligible
// credentials. The per-credential probe rate is bounded by the configured
// upstream.claude.quota-probe-interval-seconds, not by this tick.
const claudeQuotaProbeTick = 30 * time.Second

// claudeQuotaProbeState throttles background quota probes per credential. It
// lives on the Manager rather than on Auth because Auth values are cloned and
// replaced on every state transition. The zero value is ready to use.
type claudeQuotaProbeState struct {
	mu       sync.Mutex
	lastAt   map[string]time.Time
	inFlight map[string]struct{}
	// lastModel remembers the model last probed for a model-scoped cooldown so
	// a credential with several cooling models rotates through them, one probe
	// per interval in total.
	lastModel map[string]string
}

// claudeQuotaProbeTarget is one credential selected for a probe in a pass.
type claudeQuotaProbeTarget struct {
	authID string
	model  string
	// modelScoped marks a probe for a long model-scoped quota cooldown rather
	// than a credential_quota cooldown; models lists every eligible model.
	modelScoped bool
	models      []string
}

// startClaudeQuotaProbeLoop runs the Claude quota probe loop, which covers
// credential_quota cooldowns and long model-scoped quota cooldowns, until ctx
// is cancelled. It shares the auto-refresh loop's lifecycle.
func (m *Manager) startClaudeQuotaProbeLoop(ctx context.Context) {
	if m == nil || ctx == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(claudeQuotaProbeTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.runClaudeQuotaProbePass(ctx, time.Now())
			}
		}
	}()
}

// claudeQuotaProbeInterval reads the effective probe interval from the current
// runtime config snapshot so hot reloads take effect on the next tick.
func (m *Manager) claudeQuotaProbeInterval() time.Duration {
	if m == nil {
		return 0
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		return internalconfig.ClaudeConfig{}.QuotaProbeInterval()
	}
	return cfg.Claude.QuotaProbeInterval()
}

// claimClaudeQuotaProbe reports whether a probe for authID may start at now.
// The first call for a credential only records now; later claims succeed when
// no probe for the credential is in flight and the last claim is at least
// interval old. A successful claim marks the probe in flight until
// finishClaudeQuotaProbe is called.
func (m *Manager) claimClaudeQuotaProbe(authID string, now time.Time, interval time.Duration) bool {
	if m == nil || authID == "" || interval <= 0 {
		return false
	}
	state := &m.claudeQuotaProbe
	state.mu.Lock()
	defer state.mu.Unlock()
	if _, busy := state.inFlight[authID]; busy {
		return false
	}
	if state.lastAt == nil {
		state.lastAt = make(map[string]time.Time)
	}
	last, ok := state.lastAt[authID]
	if !ok {
		// First sighting of this cooldown only starts the clock: a probe sent
		// right after the upstream 429 would almost certainly be rejected too.
		state.lastAt[authID] = now
		return false
	}
	if now.Sub(last) < interval {
		return false
	}
	if state.inFlight == nil {
		state.inFlight = make(map[string]struct{})
	}
	state.lastAt[authID] = now
	state.inFlight[authID] = struct{}{}
	return true
}

// finishClaudeQuotaProbe clears the in-flight marker set by claimClaudeQuotaProbe.
func (m *Manager) finishClaudeQuotaProbe(authID string) {
	if m == nil || authID == "" {
		return
	}
	state := &m.claudeQuotaProbe
	state.mu.Lock()
	delete(state.inFlight, authID)
	state.mu.Unlock()
}

// nextClaudeModelQuotaProbeModel picks the model to probe for a credential
// with model-scoped cooldowns: the first sorted model after the one probed
// last, wrapping around, so every cooling model is eventually re-checked.
func (m *Manager) nextClaudeModelQuotaProbeModel(authID string, models []string) string {
	if len(models) == 0 {
		return ""
	}
	state := &m.claudeQuotaProbe
	state.mu.Lock()
	defer state.mu.Unlock()
	picked := models[0]
	if last, ok := state.lastModel[authID]; ok {
		for _, model := range models {
			if model > last {
				picked = model
				break
			}
		}
	}
	if state.lastModel == nil {
		state.lastModel = make(map[string]string)
	}
	state.lastModel[authID] = picked
	return picked
}

// pruneClaudeQuotaProbeClaims drops throttle entries for credentials that are
// no longer eligible, so the maps stay bounded and a later cooldown starts a
// fresh clock.
func (m *Manager) pruneClaudeQuotaProbeClaims(eligible map[string]claudeQuotaProbeTarget) {
	state := &m.claudeQuotaProbe
	state.mu.Lock()
	defer state.mu.Unlock()
	for id := range state.lastAt {
		if _, busy := state.inFlight[id]; busy {
			continue
		}
		if _, ok := eligible[id]; !ok {
			delete(state.lastAt, id)
		}
	}
	for id := range state.lastModel {
		if _, busy := state.inFlight[id]; busy {
			continue
		}
		if target, ok := eligible[id]; !ok || !target.modelScoped {
			delete(state.lastModel, id)
		}
	}
}

// claudeQuotaProbeEligibleLocked reports whether auth is a Claude OAuth
// credential in an active credential-scoped quota cooldown worth probing.
// Callers must hold m.mu (read or write).
func (m *Manager) claudeQuotaProbeEligibleLocked(auth *Auth, now time.Time, interval time.Duration) bool {
	if !m.claudeQuotaProbeCredentialUsableLocked(auth) {
		return false
	}
	if !auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" || !auth.Quota.NextRecoverAt.After(now) {
		return false
	}
	// Natural recovery is due within one interval; a probe would not help.
	return auth.Quota.NextRecoverAt.Sub(now) > interval
}

// claudeQuotaProbeCredentialUsableLocked applies the credential guards shared
// by credential-scoped and model-scoped probes. Callers must hold m.mu.
func (m *Manager) claudeQuotaProbeCredentialUsableLocked(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	if isAPIKeyAuth(auth) {
		// Unified subscription limits (and their early resets) only apply to OAuth credentials.
		return false
	}
	if auth.Disabled || auth.Status == StatusDisabled || auth.RequiresSignIn || hasUnauthorizedAuthFailure(auth) {
		return false
	}
	return !m.cooldownDisabledForAuth(auth)
}

// claudeModelQuotaProbeModelsLocked returns, sorted, the models of a Claude
// OAuth credential that sit in a long model-scoped quota cooldown, such as a
// model-specific weekly limit that the user may reset early upstream. Only
// cooldowns outlasting both the probe interval and the maximum exponential
// quota backoff qualify, so ordinary backoff is left to expire on its own. A
// live credential_quota cooldown takes precedence and yields no models.
// Callers must hold m.mu.
func (m *Manager) claudeModelQuotaProbeModelsLocked(auth *Auth, now time.Time, interval time.Duration) []string {
	if !m.claudeQuotaProbeCredentialUsableLocked(auth) || len(auth.ModelStates) == 0 {
		return nil
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" &&
		(auth.Quota.NextRecoverAt.IsZero() || auth.Quota.NextRecoverAt.After(now)) {
		return nil
	}
	minRemaining := interval
	if minRemaining < quotaBackoffMax {
		minRemaining = quotaBackoffMax
	}
	var models []string
	for model, state := range auth.ModelStates {
		if state == nil || strings.TrimSpace(model) == "" || state.Status == StatusDisabled || state.credentialQuotaPropagated {
			continue
		}
		if !state.Quota.Exceeded || state.Quota.Reason != "quota" || state.Quota.NextRecoverAt.IsZero() {
			continue
		}
		if state.Quota.NextRecoverAt.Sub(now) <= minRemaining {
			continue
		}
		models = append(models, model)
	}
	sort.Strings(models)
	return models
}

// claudeQuotaTrippedModelLocked returns the model whose own upstream 429 put
// the credential into credential_quota. markResult marks every model in the
// wrap as propagated, but only siblings are relabeled "credential_quota"; the
// reporting model keeps its own quota reason. Probing that model avoids
// releasing the credential on a model that a model-family limit does not
// cover. Callers must hold m.mu.
func claudeQuotaTrippedModelLocked(auth *Auth) string {
	var tripped []string
	for model, state := range auth.ModelStates {
		if state == nil || !state.credentialQuotaPropagated || strings.TrimSpace(model) == "" {
			continue
		}
		if state.Quota.Exceeded && state.Quota.Reason != "credential_quota" {
			tripped = append(tripped, model)
		}
	}
	if len(tripped) == 0 {
		return ""
	}
	sort.Strings(tripped)
	return tripped[0]
}

// claudeQuotaProbeModel prefers a cheap registered haiku model for the probe.
// An empty result lets VerifyInference choose a registered model itself.
func claudeQuotaProbeModel(authID string) string {
	models := registry.GetGlobalRegistry().GetModelsForClient(authID)
	ids := make([]string, 0, len(models))
	for _, info := range models {
		if info == nil {
			continue
		}
		id := strings.TrimSpace(info.ID)
		if id != "" && strings.Contains(strings.ToLower(id), "haiku") {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	// Deterministic choice; the lexicographically greatest id tends to be the newest family.
	sort.Strings(ids)
	return ids[len(ids)-1]
}

// runClaudeQuotaProbePass starts one probe per eligible credential that wins
// its throttle claim. Probes run asynchronously with ctx and no timeout; the
// returned WaitGroup completes when every probe started by this pass returns.
func (m *Manager) runClaudeQuotaProbePass(ctx context.Context, now time.Time) *sync.WaitGroup {
	var wg sync.WaitGroup
	if m == nil || ctx == nil || ctx.Err() != nil || m.HomeEnabled() {
		return &wg
	}
	interval := m.claudeQuotaProbeInterval()
	if interval <= 0 {
		return &wg
	}
	// At most one target per credential: a credential_quota cooldown first,
	// otherwise its long model-scoped quota cooldowns. The per-credential
	// throttle below then allows one probe per interval in total.
	eligible := make(map[string]claudeQuotaProbeTarget)
	m.mu.RLock()
	for id, auth := range m.auths {
		if m.claudeQuotaProbeEligibleLocked(auth, now, interval) {
			eligible[id] = claudeQuotaProbeTarget{authID: id, model: claudeQuotaTrippedModelLocked(auth)}
		} else if models := m.claudeModelQuotaProbeModelsLocked(auth, now, interval); len(models) > 0 {
			eligible[id] = claudeQuotaProbeTarget{authID: id, modelScoped: true, models: models}
		}
	}
	m.mu.RUnlock()
	m.pruneClaudeQuotaProbeClaims(eligible)

	for authID, target := range eligible {
		if !m.claimClaudeQuotaProbe(authID, now, interval) {
			continue
		}
		if target.modelScoped {
			// The limit is model-specific, so only that exact model proves a reset.
			target.model = m.nextClaudeModelQuotaProbeModel(authID, target.models)
		} else if target.model == "" {
			target.model = claudeQuotaProbeModel(authID)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer m.finishClaudeQuotaProbe(target.authID)
			m.probeClaudeCredentialQuota(ctx, target)
		}()
	}
	return &wg
}

// probeClaudeCredentialQuota sends one credential-pinned verification request.
// VerifyInference releases the credential_quota cooldown on a completed response
// and re-arms it from fresh upstream headers on a credential-scoped 429. For a
// model-scoped target, a completed response resets that model's state and a
// model-scoped 429 re-arms only that model's cooldown.
func (m *Manager) probeClaudeCredentialQuota(ctx context.Context, target claudeQuotaProbeTarget) {
	updated, errVerify := m.VerifyInference(ctx, target.authID, target.model)
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	stillCooling := updated != nil && updated.Quota.Exceeded && updated.Quota.Reason == "credential_quota" &&
		updated.Quota.NextRecoverAt.After(now)
	if target.modelScoped && updated != nil && !stillCooling {
		state := existingModelState(updated, target.model)
		stillCooling = state != nil && state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now)
	}
	if errVerify == nil && updated != nil && !stillCooling {
		scope := "credential"
		if target.modelScoped {
			scope = "model"
		}
		log.Infof("claude quota probe: %s cooldown cleared early for auth %s (model %s)", scope, target.authID, displayClaudeQuotaProbeModel(target.model))
		return
	}
	if errVerify != nil {
		log.Debugf("claude quota probe: auth %s (model %s) still unavailable: %v", target.authID, displayClaudeQuotaProbeModel(target.model), errVerify)
		return
	}
	log.Debugf("claude quota probe: auth %s (model %s) completed but cooldown retained", target.authID, displayClaudeQuotaProbeModel(target.model))
}

func displayClaudeQuotaProbeModel(model string) string {
	if model == "" {
		return "auto"
	}
	return model
}
