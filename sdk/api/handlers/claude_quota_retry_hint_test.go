package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestApplyClaudeQuotaRetryHint(t *testing.T) {
	future := time.Now().Add(3 * time.Hour).UTC().Format(http.TimeFormat)
	tests := []struct {
		name    string
		status  int
		headers http.Header
		want    []string
	}{
		{
			name:   "long Fable-only weekly rejection replaces upstream true",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":                              {"306698"},
				"X-Should-Retry":                           {"true"},
				"Anthropic-Ratelimit-Unified-Status":       {"rejected"},
				"Anthropic-Ratelimit-Unified-7d_oi-Status": {"rejected"},
			},
			want: []string{"false"},
		},
		{
			name:   "window status alone counts and HTTP-date Retry-After is parsed",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":                           {future},
				"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
			},
			want: []string{"false"},
		},
		{
			name:   "lower-case forwarded header is replaced",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":                        {"7200"},
				"x-should-retry":                     {"true"},
				"Anthropic-Ratelimit-Unified-Status": {"rejected"},
			},
			want: []string{"false"},
		},
		{
			name:   "short exponential backoff keeps retry semantics",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":                        {"1800"},
				"X-Should-Retry":                     {"true"},
				"Anthropic-Ratelimit-Unified-Status": {"rejected"},
			},
			want: []string{"true"},
		},
		{
			name:   "per-minute limit without a rejected unified window",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":    {"30"},
				"X-Should-Retry": {"true"},
			},
			want: []string{"true"},
		},
		{
			name:   "long Retry-After without a rejected unified window",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":                        {"86400"},
				"Anthropic-Ratelimit-Unified-Status": {"allowed"},
			},
		},
		{
			name:   "overage status alone is not a rejected window",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After": {"86400"},
				"Anthropic-Ratelimit-Unified-Overage-Status": {"rejected"},
			},
		},
		{
			name:   "non-429 status is untouched",
			status: http.StatusServiceUnavailable,
			headers: http.Header{
				"Retry-After":                        {"86400"},
				"Anthropic-Ratelimit-Unified-Status": {"rejected"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ApplyClaudeQuotaRetryHint(tt.headers, tt.status)
			var got []string
			for key, values := range tt.headers {
				if http.CanonicalHeaderKey(key) == "X-Should-Retry" {
					got = append(got, values...)
				}
			}
			if len(got) != len(tt.want) || (len(got) == 1 && got[0] != tt.want[0]) {
				t.Fatalf("X-Should-Retry = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestWriteErrorResponse_LongClaudeModelCooldownDisablesClientRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name      string
		resetIn   time.Duration
		wantRetry string
	}{
		{name: "multi-day quota cooldown", resetIn: 306698 * time.Second, wantRetry: "false"},
		{name: "short backoff", resetIn: 4 * time.Second, wantRetry: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			msg := executionErrorMessage(coreauth.NewModelCooldownError("claude-fable-5-2", "claude", tt.resetIn))
			NewBaseAPIHandlers(nil, nil).WriteErrorResponse(c, msg)

			if got := recorder.Header().Get("X-Should-Retry"); got != tt.wantRetry {
				t.Fatalf("X-Should-Retry = %q, want %q", got, tt.wantRetry)
			}
			if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
				t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected", got)
			}
		})
	}
}

func TestWriteErrorResponse_DirectClaudeQuotaRejectionOverridesUpstreamShouldRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	NewBaseAPIHandlers(nil, nil).WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode:     http.StatusTooManyRequests,
		Error:          errors.New("rate limit"),
		DirectResponse: true,
		Body:           []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`),
		Headers: http.Header{
			"Content-Type":                                     {"application/json"},
			"Retry-After":                                      {"306698"},
			"X-Should-Retry":                                   {"true"},
			"Anthropic-Ratelimit-Unified-Status":               {"rejected"},
			"Anthropic-Ratelimit-Unified-7d_oi-Status":         {"rejected"},
			"Anthropic-Ratelimit-Unified-Reset":                {"1797487200"},
			"Anthropic-Ratelimit-Unified-Representative-Claim": {"seven_day_overage_included"},
		},
	})

	if got := recorder.Header().Values("X-Should-Retry"); len(got) != 1 || got[0] != "false" {
		t.Fatalf("X-Should-Retry = %#v, want [false]", got)
	}
	if got := recorder.Header().Get("Retry-After"); got != "306698" {
		t.Fatalf("Retry-After = %q, want 306698", got)
	}
	for _, key := range []string{"Anthropic-Ratelimit-Unified-Status", "Anthropic-Ratelimit-Unified-Reset", "Anthropic-Ratelimit-Unified-Representative-Claim"} {
		if recorder.Header().Get(key) == "" {
			t.Fatalf("%s missing; gateway-mode clients need it", key)
		}
	}
}
