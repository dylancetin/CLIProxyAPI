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
}

// claudeQuotaProbeTarget is one credential selected for a probe in a pass.
type claudeQuotaProbeTarget struct {
	authID string
	model  string
}

// startClaudeQuotaProbeLoop runs the Claude credential-quota probe loop until
// ctx is cancelled. It shares the auto-refresh loop's lifecycle.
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

// pruneClaudeQuotaProbeClaims drops throttle entries for credentials that are
// no longer eligible, so the map stays bounded and a later cooldown starts a
// fresh clock.
func (m *Manager) pruneClaudeQuotaProbeClaims(eligible map[string]string) {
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
}

// claudeQuotaProbeEligibleLocked reports whether auth is a Claude OAuth
// credential in an active credential-scoped quota cooldown worth probing.
// Callers must hold m.mu (read or write).
func (m *Manager) claudeQuotaProbeEligibleLocked(auth *Auth, now time.Time, interval time.Duration) bool {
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
	if !auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" || !auth.Quota.NextRecoverAt.After(now) {
		return false
	}
	// Natural recovery is due within one interval; a probe would not help.
	if auth.Quota.NextRecoverAt.Sub(now) <= interval {
		return false
	}
	return !m.cooldownDisabledForAuth(auth)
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
	// Eligible credentials mapped to the model that tripped their cooldown.
	eligible := make(map[string]string)
	m.mu.RLock()
	for id, auth := range m.auths {
		if m.claudeQuotaProbeEligibleLocked(auth, now, interval) {
			eligible[id] = claudeQuotaTrippedModelLocked(auth)
		}
	}
	m.mu.RUnlock()
	m.pruneClaudeQuotaProbeClaims(eligible)

	for authID, model := range eligible {
		if !m.claimClaudeQuotaProbe(authID, now, interval) {
			continue
		}
		if model == "" {
			model = claudeQuotaProbeModel(authID)
		}
		target := claudeQuotaProbeTarget{authID: authID, model: model}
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
// and re-arms it from fresh upstream headers on a credential-scoped 429.
func (m *Manager) probeClaudeCredentialQuota(ctx context.Context, target claudeQuotaProbeTarget) {
	updated, errVerify := m.VerifyInference(ctx, target.authID, target.model)
	if ctx.Err() != nil {
		return
	}
	stillCooling := updated != nil && updated.Quota.Exceeded && updated.Quota.Reason == "credential_quota" &&
		updated.Quota.NextRecoverAt.After(time.Now())
	if errVerify == nil && updated != nil && !stillCooling {
		log.Infof("claude quota probe: cooldown cleared early for auth %s (model %s)", target.authID, displayClaudeQuotaProbeModel(target.model))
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
