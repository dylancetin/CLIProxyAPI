package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClassifyClaudeUpstreamError_FableOnlyRejectionIsModelScoped(t *testing.T) {
	// Given
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
		"Retry-After": []string{"120"},
	}

	// When
	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

	// Then
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("Fable-only 7d_oi rejection was credential-scoped; want model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_FableOnlyAllowedWarningIsModelScoped(t *testing.T) {
	// Given: 7d window is in allowed_warning, 7d_oi is rejected
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed_warning"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
		"Retry-After": []string{"120"},
	}

	// When
	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

	// Then
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("Fable-only 7d_oi rejection with allowed_warning was credential-scoped; want model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_OverageRejectionIsModelScoped_Issue5915(t *testing.T) {
	// Given: exact headers from Issue #5915 (7d allowed, 5h status omitted, overage rejected)
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":                  []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Representative-Claim":    []string{"seven_day_overage_included"},
		"Anthropic-Ratelimit-Unified-7d-Status":               []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Utilization":          []string{"0.69"},
		"Anthropic-Ratelimit-Unified-5h-Utilization":          []string{"0.00"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status":            []string{"rejected"},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization":       []string{"1.02"},
		"Anthropic-Ratelimit-Unified-Overage-Status":          []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": []string{"org_spend_cap_reached"},
		"Retry-After": []string{"121180"},
	}

	// When
	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

	// Then
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("overage rejection with healthy subscription allowance was credential-scoped; want model-scoped (Issue #5915)")
	}
}

func TestClassifyClaudeUpstreamError_ModelLevelCoolingForcesModelScope(t *testing.T) {
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":    []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
		"Retry-After":                           []string{"60"},
	}

	// Default cooling treats explicit 5h rejection as credential-scoped
	errDefault := classifyClaudeUpstreamErrorWithCooling(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`), false)
	var scopedDefault interface{ IsCredentialScoped() bool }
	if !errors.As(errDefault, &scopedDefault) || !scopedDefault.IsCredentialScoped() {
		t.Fatal("expected default cooling to treat 5h rejection as credential-scoped")
	}

	// With modelLevelCooling=true, it is model-scoped
	errModelLevel := classifyClaudeUpstreamErrorWithCooling(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`), true)
	var scopedModelLevel interface{ IsCredentialScoped() bool }
	if !errors.As(errModelLevel, &scopedModelLevel) || scopedModelLevel.IsCredentialScoped() {
		t.Fatal("expected modelLevelCooling=true to treat 5h rejection as model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_SharedOrAmbiguousRejectionRemainsCredentialScoped(t *testing.T) {
	tests := []struct {
		name    string
		headers http.Header
	}{
		{
			name: "explicit 5h rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"allowed"},
			},
		},
		{
			name: "explicit shared 7d rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"allowed"},
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			},
		},
		{
			name: "aggregate rejection with shared statuses missing",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-Status": []string{"rejected"},
			},
		},
		{
			name: "aggregate rejection with shared statuses malformed",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-Status":    []string{"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"unknown"},
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"invalid"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// When
			err := classifyClaudeUpstreamError(http.StatusTooManyRequests, tt.headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Shared usage window rejected."}}`))

			// Then
			var scoped interface{ IsCredentialScoped() bool }
			if !errors.As(err, &scoped) || scoped == nil {
				t.Fatalf("expected %T to expose credential scope", err)
			}
			if !scoped.IsCredentialScoped() {
				t.Fatal("shared or ambiguous rejection was model-scoped; want credential-scoped")
			}
		})
	}
}

func TestClassifyClaudeUpstreamError_FableRetryDuration(t *testing.T) {
	t.Run("retry-after header sets a model-scoped deadline for an overage rejection", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":  []string{strconv.FormatInt(time.Now().Add(7*24*time.Hour).Unix(), 10)},
			"Retry-After": []string{"120"},
		}

		err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

		assertModelScopedClaudeRetryAfter(t, err, 120*time.Second, 150*time.Second)
	})

	t.Run("7d_oi reset only sets a model-scoped week-long deadline", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":  []string{strconv.FormatInt(time.Now().Add(7*24*time.Hour).Unix(), 10)},
		}

		err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

		assertModelScopedClaudeRetryAfter(t, err, 7*24*time.Hour-5*time.Second, 7*24*time.Hour+35*time.Second)
	})
}

// assertModelScopedClaudeRetryAfter checks that err stays model-scoped while
// carrying a RetryAfter within [minWant, maxWant].
func assertModelScopedClaudeRetryAfter(t *testing.T, err error, minWant, maxWant time.Duration) {
	t.Helper()
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("overage/Fable-only rejection was credential-scoped; want model-scoped")
	}
	var retry retryAfterProvider
	if !errors.As(err, &retry) || retry == nil || retry.RetryAfter() == nil {
		t.Fatalf("expected a model-scoped RetryAfter in [%v, %v], got none", minWant, maxWant)
	}
	if got := *retry.RetryAfter(); got < minWant || got > maxWant {
		t.Fatalf("RetryAfter = %v, want within [%v, %v]", got, minWant, maxWant)
	}
}

func TestClaudeExecutor_AuthManager_FableOnlyRejectionDoesNotBlockOpus(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	reset := time.Now().Add(7 * 24 * time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", strconv.FormatInt(reset, 10))
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-fable-model-scope",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	payloadFable := []byte(`{"model":"claude-fable-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// Verify that Fable model state cooldown is driven by Retry-After (~120s) and not 7 days.
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	fableState := updatedAuth.ModelStates["claude-fable-5"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	if fableState.Quota.NextRecoverAt.After(time.Now().Add(5 * time.Minute)) {
		t.Fatalf("fable model state cooldown too long: NextRecoverAt = %v (want ~120s, not 7 days)", fableState.Quota.NextRecoverAt)
	}

	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to reach upstream on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}
}

func TestClaudeExecutor_AuthManager_OverageSpendCapReachedDoesNotBlockOpus_Issue5915(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.69")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.00")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.02")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
			w.Header().Set("Retry-After", "121180")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-overage-model-scope",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	// 1. A healthy subscription model (Opus) succeeds first.
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpusFirst := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpusFirst != nil {
		t.Fatalf("initial Opus request failed: %v", errOpusFirst)
	}

	// 2. An overage-only model (Fable) fails with spend cap reached.
	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// 3. Verify that the auth credential itself remains available (not credential-scoped).
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Unavailable {
		t.Fatalf("auth was marked unavailable; want unavailable = false")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatalf("auth Quota.Reason = credential_quota; want non-credential_quota")
	}
	if !updatedAuth.NextRetryAfter.IsZero() {
		t.Fatalf("auth NextRetryAfter = %v; want zero time", updatedAuth.NextRetryAfter)
	}

	// 4. Verify that Fable model state cooldown is set.
	fableState := updatedAuth.ModelStates["claude-fable-5-1"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	if !fableState.Unavailable {
		t.Fatal("fable model state was not marked unavailable")
	}
	if fableState.NextRetryAfter.IsZero() {
		t.Fatal("fable model state NextRetryAfter should be set")
	}

	// 5. Verify sibling Opus model state remains healthy.
	opusState := updatedAuth.ModelStates["claude-opus-5"]
	if opusState == nil {
		t.Fatal("opus model state not found")
	}
	if opusState.Unavailable {
		t.Fatalf("sibling opus model state was marked unavailable")
	}

	// 6. Verify Opus on the same credential can still be served cleanly.
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to reach upstream on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 2 {
		t.Fatalf("Opus upstream attempts = %d, want 2", got)
	}
}

func TestClaudeExecutor_AuthManager_ModelLevelCoolingConfigScopesSharedRejection(t *testing.T) {
	var sonnetAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-3-5-sonnet"`):
			sonnetAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"5h rate limit exceeded."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	// Enable ModelLevelCooling on ClaudeConfig
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{
		DisableCooling: false,
		Claude: config.ClaudeConfig{
			ModelLevelCooling: true,
		},
	}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-claude-model-cooling-cfg",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-3-5-sonnet"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	payloadSonnet := []byte(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errSonnet := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-3-5-sonnet",
		Payload: payloadSonnet,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errSonnet == nil {
		t.Fatal("expected Sonnet request to be rate limited")
	}
	if got := sonnetAttempts.Load(); got != 1 {
		t.Fatalf("Sonnet upstream attempts = %d, want 1", got)
	}

	// Verify auth credential is not credential-scoped because ModelLevelCooling=true
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatal("auth Quota.Reason = credential_quota; want non-credential_quota when ModelLevelCooling=true")
	}

	// Sibling Opus request still succeeds on the same credential
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed when ModelLevelCooling=true, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}
}

func TestClaudeExecutor_ExecuteStream_OverageRejectionIsModelScoped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.69")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.00")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
		w.Header().Set("Retry-After", "121180")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))
	}))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{DisableCooling: false})
	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-stream-overage",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}

	payload := []byte(`{"model":"claude-fable-5-1","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	_, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errStream == nil {
		t.Fatal("expected stream request to fail with rate limit error")
	}

	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(errStream, &scoped) || scoped == nil {
		t.Fatalf("expected stream error to expose credential scope, got %v", errStream)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("stream overage rejection was credential-scoped; want model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_OverageRejectionWithRetryAfter_Issue5920(t *testing.T) {
	// Given: exact headers from Issue #5920 (7d allowed, 5h allowed, 7d_oi rejected, Retry-After present)
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":                  []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Representative-Claim":    []string{"seven_day_overage_included"},
		"Anthropic-Ratelimit-Unified-7d-Status":               []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Utilization":          []string{"0.73"},
		"Anthropic-Ratelimit-Unified-5h-Status":               []string{"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Utilization":          []string{"0.23"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status":            []string{"rejected"},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization":       []string{"1.02"},
		"Anthropic-Ratelimit-Unified-Overage-Status":          []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": []string{"org_spend_cap_reached"},
		"Retry-After": []string{"97273"},
	}

	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's monthly spend limit. Please try again later."}}`))

	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected error to expose credential scope, got %v", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("overage rejection with healthy subscription allowance was credential-scoped; want model-scoped (Issue #5920)")
	}

	// The Retry-After now cools only the rejected model.
	assertModelScopedClaudeRetryAfter(t, err, 97273*time.Second, 97273*time.Second+30*time.Second)
}

func TestClaudeExecutor_AuthManager_OverageSpendCapWithRetryAfter_Issue5920(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.73")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.23")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.02")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
			w.Header().Set("Retry-After", "97273")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's monthly spend limit. Please try again later."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-issue-5920-overage",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	// 1. Initial healthy subscription request succeeds first.
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpusFirst := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpusFirst != nil {
		t.Fatalf("initial Opus request failed: %v", errOpusFirst)
	}

	// 2. Fable request fails with 429 carrying Retry-After: 97273.
	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// 3. Verify that the auth credential itself remains available (not benched globally for 27h).
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Unavailable {
		t.Fatalf("auth was marked unavailable; want unavailable = false")
	}
	if !updatedAuth.NextRetryAfter.IsZero() {
		t.Fatalf("auth NextRetryAfter = %v; want zero time", updatedAuth.NextRetryAfter)
	}

	// 4. Verify that only the Fable model state cools until the upstream Retry-After (~27h).
	assertClaudeModelCooldownNear(t, updatedAuth, "claude-fable-5-1", 97273*time.Second)

	// 5. Verify sibling Opus request still succeeds on the same credential.
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 2 {
		t.Fatalf("Opus upstream attempts = %d, want 2", got)
	}
}

func TestClaudeExecutor_AuthManager_OverageSpendCapFirstRequestAllowsOpus_Issue5920(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.73")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.23")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.02")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
			w.Header().Set("Retry-After", "97273")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's monthly spend limit. Please try again later."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-issue-5920-first-fable",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	// 1. Initial request on the fresh credential is for the overage-only model (Fable).
	// No prior Opus request has created any active model state.
	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// 2. Only the Fable model state cools until the upstream Retry-After (~27h).
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	// With Fable as the only known model state, the auth-level fields aggregate
	// that model's cooldown, but they must not become a credential_quota cooldown.
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatal("auth Quota.Reason = credential_quota; want a model-scoped cooldown")
	}
	assertClaudeModelCooldownNear(t, updatedAuth, "claude-fable-5-1", 97273*time.Second)

	// 3. Subsequent Opus request on the same credential can still be served cleanly.
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}
}

func TestClaudeExecutor_AuthManager_FableOnlyRejectionWithout5hHeadersAllowsOpus_Issue7197(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	weeklyReset := strconv.FormatInt(time.Now().Add(6*24*time.Hour).Unix(), 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "546534")
			w.Header().Set("X-Should-Retry", "true")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.62")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", weeklyReset)
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.0")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Surpassed-Threshold", "1.0")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", weeklyReset)
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "out_of_credits")
			w.Header().Set("Anthropic-Ratelimit-Unified-Fallback-Percentage", "0.5")
			w.Header().Set("Anthropic-Ratelimit-Unified-Reset", weeklyReset)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.62")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-issue-7197-no-5h",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatalf("auth Quota.Reason = credential_quota; want non-credential_quota")
	}

	assertClaudeModelCooldownNear(t, updatedAuth, "claude-fable-5-1", 546534*time.Second)

	payloadOpus := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}

	afterOpusAuth, ok := manager.GetByID(auth.ID)
	if !ok || afterOpusAuth == nil {
		t.Fatal("auth not found after Opus request")
	}
	if afterOpusAuth.Unavailable {
		t.Fatalf("auth remained unavailable after Opus succeeded; want unavailable = false")
	}
}

// assertClaudeModelCooldownNear checks that model's state on auth is cooling
// until roughly now+want (plus the bounded parser fuzz).
func assertClaudeModelCooldownNear(t *testing.T, auth *cliproxyauth.Auth, model string, want time.Duration) {
	t.Helper()
	state := auth.ModelStates[model]
	if state == nil {
		t.Fatalf("%s model state not found", model)
	}
	if !state.Unavailable {
		t.Fatalf("%s model state is not unavailable", model)
	}
	now := time.Now()
	earliest := now.Add(want - time.Minute)
	latest := now.Add(want + time.Minute)
	for name, deadline := range map[string]time.Time{"NextRetryAfter": state.NextRetryAfter, "Quota.NextRecoverAt": state.Quota.NextRecoverAt} {
		if deadline.Before(earliest) || deadline.After(latest) {
			t.Fatalf("%s %s = %v, want about %v from now", model, name, deadline, want)
		}
	}
}

// claudeFableWeeklyProductionResponseUnix is the Unix second at which Anthropic
// sent the production Fable weekly rejection below (Retry-After 306698 lands
// exactly on the 7d_oi reset 1797487200).
const claudeFableWeeklyProductionResponseUnix = 1797180502

// writeClaudeFableWeeklyProductionRejection replays the exact headers Anthropic
// returned on 2026-12-13 for a credential that reached its Fable-specific weekly
// bucket. Absolute timestamps are shifted by the same offset so they stay in the
// future relative to the test clock.
func writeClaudeFableWeeklyProductionRejection(w http.ResponseWriter, now time.Time) {
	shift := now.Unix() - claudeFableWeeklyProductionResponseUnix
	at := func(unix int64) string { return strconv.FormatInt(unix+shift, 10) }
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Anthropic-Ratelimit-Unified-5h-Reset", at(1797196200))
	h.Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.81")
	h.Set("Anthropic-Ratelimit-Unified-7d-Reset", at(1797487200))
	h.Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed_warning")
	h.Set("Anthropic-Ratelimit-Unified-7d-Surpassed-Threshold", "0.75")
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.79")
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", at(1797487200))
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Surpassed-Threshold", "1.0")
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.0")
	h.Set("Anthropic-Ratelimit-Unified-Fallback", "available")
	h.Set("Anthropic-Ratelimit-Unified-Fallback-Percentage", "0.5")
	h.Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_level_disabled")
	h.Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
	h.Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
	h.Set("Anthropic-Ratelimit-Unified-Reset", at(1797487200))
	h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	h.Set("Anthropic-Ratelimit-Unified-Usage-Scopes", `{"claimed":{"usage_scope":"264d05e766ec","utilization":1.0,"resets_at":`+at(1797487200)+`,"at_limit":true},"others":{}}`)
	h.Set("Retry-After", "306698")
	h.Set("X-Should-Retry", "true")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`))
}

// Production regression (2026-12-13): a Fable-only weekly 429 must cool only
// the Fable model on that credential until the 7d_oi reset, short-circuit later
// Fable requests locally, keep other models on the credential upstream, and give
// the client the real multi-day Retry-After instead of a few seconds.
func TestClaudeExecutor_AuthManager_FableWeeklyRejectionCoolsModelUntilReset_Production(t *testing.T) {
	const weeklyRetryAfter = 306698 * time.Second
	for _, modelLevelCooling := range []bool{false, true} {
		t.Run("model-level-cooling="+strconv.FormatBool(modelLevelCooling), func(t *testing.T) {
			var fableAttempts, opusAttempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
					return
				}
				switch {
				case strings.Contains(string(body), `"model":"claude-fable-5-2"`):
					fableAttempts.Add(1)
					writeClaudeFableWeeklyProductionRejection(w, time.Now())
				case strings.Contains(string(body), `"model":"claude-opus-5-5"`):
					opusAttempts.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
				default:
					http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
				}
			}))
			defer server.Close()

			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(NewClaudeExecutor(&config.Config{
				DisableCooling: false,
				Claude:         config.ClaudeConfig{ModelLevelCooling: modelLevelCooling},
			}))
			auth := &cliproxyauth.Auth{
				ID:       uuid.NewString() + "-fable-weekly-production",
				Provider: "claude",
				Attributes: map[string]string{
					"api_key":  "sanitized-test-key",
					"base_url": server.URL,
				},
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-2"}, {ID: "claude-opus-5-5"}})
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			execute := func(model string) error {
				payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
				_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
					Model:   model,
					Payload: payload,
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
				return errExecute
			}
			assertLongClientRetryAfter := func(err error) {
				t.Helper()
				raw := cliproxyauth.SafeResponseHeaders(err).Get("Retry-After")
				seconds, errParse := strconv.ParseInt(raw, 10, 64)
				if errParse != nil {
					t.Fatalf("client Retry-After = %q, want the remaining weekly cooldown", raw)
				}
				if got := time.Duration(seconds) * time.Second; got < weeklyRetryAfter-time.Minute || got > weeklyRetryAfter+time.Minute {
					t.Fatalf("client Retry-After = %v, want about %v", got, weeklyRetryAfter)
				}
			}

			// 1. The first Fable request reaches Anthropic and gets the weekly 429.
			errFable := execute("claude-fable-5-2")
			if errFable == nil {
				t.Fatal("expected the Fable request to be rate limited")
			}
			if got := fableAttempts.Load(); got != 1 {
				t.Fatalf("Fable upstream attempts = %d, want 1", got)
			}
			assertLongClientRetryAfter(errFable)

			// 2. Only the Fable model state cools, until about the 7d_oi reset.
			updatedAuth, ok := manager.GetByID(auth.ID)
			if !ok || updatedAuth == nil {
				t.Fatal("auth not found")
			}
			if updatedAuth.Quota.Reason == "credential_quota" {
				t.Fatal("auth Quota.Reason = credential_quota; a Fable-only limit must stay model-scoped")
			}
			assertClaudeModelCooldownNear(t, updatedAuth, "claude-fable-5-2", weeklyRetryAfter)
			if opusState := updatedAuth.ModelStates["claude-opus-5-5"]; opusState != nil && opusState.Unavailable {
				t.Fatal("sibling Opus model state was marked unavailable")
			}

			// 3. A second Fable request is answered locally without an upstream call.
			errFableAgain := execute("claude-fable-5-2")
			if errFableAgain == nil {
				t.Fatal("expected the second Fable request to be rejected by the local cooldown")
			}
			if got := fableAttempts.Load(); got != 1 {
				t.Fatalf("Fable upstream attempts = %d after the cooldown short-circuit, want 1", got)
			}
			var cooldown interface{ IsModelCooldown() bool }
			if !errors.As(errFableAgain, &cooldown) || cooldown == nil || !cooldown.IsModelCooldown() {
				t.Fatalf("second Fable error = %v, want a local model cooldown", errFableAgain)
			}
			assertLongClientRetryAfter(errFableAgain)
			var headered interface{ Headers() http.Header }
			if !errors.As(errFableAgain, &headered) || headered == nil {
				t.Fatal("local cooldown error does not expose Claude unified headers")
			}
			cooldownHeaders := headered.Headers()
			if got := cooldownHeaders.Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
				t.Fatalf("cooldown Anthropic-Ratelimit-Unified-Status = %q, want rejected", got)
			}
			if got := cooldownHeaders.Get("Anthropic-Ratelimit-Unified-Representative-Claim"); got != "seven_day_overage_included" {
				t.Fatalf("cooldown representative claim = %q, want seven_day_overage_included", got)
			}
			if cooldownHeaders.Get("Anthropic-Ratelimit-Unified-Reset") == "" {
				t.Fatal("cooldown Anthropic-Ratelimit-Unified-Reset is empty")
			}

			// 4. Another model on the same credential still goes upstream.
			if errOpus := execute("claude-opus-5-5"); errOpus != nil {
				t.Fatalf("expected Opus to reach upstream on the same credential, got: %v", errOpus)
			}
			if got := opusAttempts.Load(); got != 1 {
				t.Fatalf("Opus upstream attempts = %d, want 1", got)
			}
		})
	}
}
