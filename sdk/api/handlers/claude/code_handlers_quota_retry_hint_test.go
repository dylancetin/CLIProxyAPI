package claude

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A Fable-only weekly limit cools the model locally for days. The Claude
// handler must report the real remaining cooldown and tell Anthropic SDK clients
// not to retry automatically, while keeping the unified headers gateway mode
// needs to show "limit reached".
func TestClaudeWriteErrorResponse_LongModelCooldownDisablesClientRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name      string
		resetIn   time.Duration
		wantRetry string
	}{
		{name: "Fable weekly cooldown", resetIn: 306698 * time.Second, wantRetry: "false"},
		{name: "short backoff", resetIn: 4 * time.Second, wantRetry: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
			handler.WriteErrorResponse(c, handlers.ExecutionErrorMessage(coreauth.NewModelCooldownError("claude-fable-5-2", "claude", tt.resetIn)))

			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", recorder.Code)
			}
			if got := recorder.Header().Get("Retry-After"); got != strconv.FormatInt(int64(tt.resetIn/time.Second), 10) {
				t.Fatalf("Retry-After = %q, want %d", got, int64(tt.resetIn/time.Second))
			}
			if got := recorder.Header().Get("X-Should-Retry"); got != tt.wantRetry {
				t.Fatalf("X-Should-Retry = %q, want %q", got, tt.wantRetry)
			}
			for _, key := range []string{"Anthropic-Ratelimit-Unified-Status", "Anthropic-Ratelimit-Unified-Reset", "Anthropic-Ratelimit-Unified-Representative-Claim"} {
				if recorder.Header().Get(key) == "" {
					t.Fatalf("%s missing; gateway-mode clients need it", key)
				}
			}
		})
	}
}

func TestClaudeWriteErrorResponse_DirectQuotaRejectionOverridesUpstreamShouldRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode:     http.StatusTooManyRequests,
		DirectResponse: true,
		Body:           []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`),
		Headers: http.Header{
			"Content-Type":                             {"application/json"},
			"Retry-After":                              {"306698"},
			"X-Should-Retry":                           {"true"},
			"Anthropic-Ratelimit-Unified-Status":       {"rejected"},
			"Anthropic-Ratelimit-Unified-7d_oi-Status": {"rejected"},
		},
	})

	if got := recorder.Header().Values("X-Should-Retry"); len(got) != 1 || got[0] != "false" {
		t.Fatalf("X-Should-Retry = %#v, want [false]", got)
	}
	if got := recorder.Header().Get("Retry-After"); got != "306698" {
		t.Fatalf("Retry-After = %q, want 306698", got)
	}
}
