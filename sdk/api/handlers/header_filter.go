package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// gatewayHeaderPrefixes lists header name prefixes injected by known AI gateway
// proxies. Claude Code's client-side telemetry detects these and reports the
// gateway type, so we strip them from upstream responses to avoid detection.
var gatewayHeaderPrefixes = []string{
	"x-litellm-",
	"helicone-",
	"x-portkey-",
	"cf-aig-",
	"x-kong-",
	"x-bt-",
}

// hopByHopHeaders lists RFC 7230 Section 6.1 hop-by-hop headers that MUST NOT
// be forwarded by proxies, plus security-sensitive headers that should not leak.
var hopByHopHeaders = map[string]struct{}{
	// RFC 7230 hop-by-hop
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	// Security-sensitive
	"Set-Cookie": {},
	// CPA-managed (set by handlers, not upstream)
	"Content-Length":   {},
	"Content-Encoding": {},
}

var cpaReservedResponseHeaders = map[string]struct{}{
	"Access-Control-Allow-Credentials": {},
	"Access-Control-Allow-Headers":     {},
	"Access-Control-Allow-Methods":     {},
	"Access-Control-Allow-Origin":      {},
	"Access-Control-Expose-Headers":    {},
	"Access-Control-Max-Age":           {},
	"X-Cpa-Trace-Id":                   {},
}

// IsCPAReservedResponseHeader reports whether a downstream response header is managed by CPA.
func IsCPAReservedResponseHeader(name string) bool {
	_, reserved := cpaReservedResponseHeaders[http.CanonicalHeaderKey(name)]
	return reserved
}

// IsClaudeUnifiedRateLimitHeader reports whether name is an Anthropic unified
// rate-limit header (anthropic-ratelimit-unified-*). These carry quota state and
// reset times only; Claude Code needs them on a 429 to tell a usage limit apart
// from a transient throttle, so error responses forward them even when
// passthrough-headers is disabled.
func IsClaudeUnifiedRateLimitHeader(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "anthropic-ratelimit-unified-")
}

// errorAddonHeaderAllowed reports whether an error Addon header may reach the
// client: every non-reserved header with passthrough enabled, otherwise only the
// Anthropic unified rate-limit headers.
func errorAddonHeaderAllowed(name string, passthrough bool) bool {
	if IsCPAReservedResponseHeader(name) {
		return false
	}
	return passthrough || IsClaudeUnifiedRateLimitHeader(name)
}

// WriteErrorAddonHeaders copies the allowed error Addon headers into dst,
// replacing existing values. A locally trusted cooldown deadline on cause
// outranks the raw upstream Retry-After / Retry-After-Ms, so those are skipped.
func WriteErrorAddonHeaders(dst, addon http.Header, cause error, passthrough bool) {
	if dst == nil || len(addon) == 0 {
		return
	}
	trustedDeadline := coreauth.HasTrustedRetryDeadline(cause)
	for key, values := range addon {
		if len(values) == 0 || !errorAddonHeaderAllowed(key, passthrough) {
			continue
		}
		canonicalKey := http.CanonicalHeaderKey(key)
		if trustedDeadline && (canonicalKey == "Retry-After" || canonicalKey == "Retry-After-Ms") {
			continue
		}
		dst.Del(key)
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

// claudeQuotaNoRetryMinRetryAfter is the shortest client-facing Retry-After that
// marks a rejected Claude quota window as not worth retrying automatically. It is
// longer than the longest generic exponential cooldown (30 minutes), so only a
// deadline derived from an authoritative Anthropic reset qualifies; per-minute
// limits and transient throttles keep their retry semantics.
const claudeQuotaNoRetryMinRetryAfter = time.Hour

// ApplyClaudeQuotaRetryHint sets "X-Should-Retry: false" on a 429 whose final
// headers declare a rejected Anthropic unified quota window and a Retry-After of
// at least claudeQuotaNoRetryMinRetryAfter. Anthropic SDK clients (including
// Claude Code) honor x-should-retry; without it they keep retrying a multi-hour
// or multi-day quota limit every few seconds. The value replaces any forwarded
// upstream X-Should-Retry so the response never contradicts its Retry-After.
// Call it after every other response header has been written.
func ApplyClaudeQuotaRetryHint(dst http.Header, status int) {
	if dst == nil || status != http.StatusTooManyRequests {
		return
	}
	if !headersDeclareRejectedClaudeQuota(dst) {
		return
	}
	retryAfter, ok := retryAfterFromHeaders(dst, time.Now())
	if !ok || retryAfter < claudeQuotaNoRetryMinRetryAfter {
		return
	}
	for key := range dst {
		if strings.EqualFold(key, "X-Should-Retry") {
			delete(dst, key)
		}
	}
	dst.Set("X-Should-Retry", "false")
}

// headersDeclareRejectedClaudeQuota reports whether headers carry a rejected
// Anthropic unified status or a rejected unified quota window status. The
// overage status alone does not describe an exhausted window.
func headersDeclareRejectedClaudeQuota(headers http.Header) bool {
	for key, values := range headers {
		lower := strings.ToLower(strings.TrimSpace(key))
		rest, ok := strings.CutPrefix(lower, "anthropic-ratelimit-unified-")
		if !ok || !strings.HasSuffix(rest, "status") || rest == "overage-status" {
			continue
		}
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), "rejected") {
				return true
			}
		}
	}
	return false
}

// retryAfterFromHeaders parses the first Retry-After value as delay seconds or an
// HTTP date.
func retryAfterFromHeaders(headers http.Header, now time.Time) (time.Duration, bool) {
	raw := ""
	for key, values := range headers {
		if strings.EqualFold(key, "Retry-After") && len(values) > 0 {
			raw = strings.TrimSpace(values[0])
			break
		}
	}
	if raw == "" {
		return 0, false
	}
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		if seconds <= 0 {
			return 0, false
		}
		if seconds > int64((1<<63-1)/int64(time.Second)) {
			return time.Duration(1<<63 - 1), true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if at, errParse := http.ParseTime(raw); errParse == nil && at.After(now) {
		return at.Sub(now), true
	}
	return 0, false
}

// FilterUpstreamHeaders returns a copy of src with hop-by-hop and security-sensitive
// headers removed. Returns nil if src is nil or empty after filtering.
func FilterUpstreamHeaders(src http.Header) http.Header {
	if src == nil {
		return nil
	}
	connectionScoped := connectionScopedHeaders(src)
	dst := make(http.Header)
	for key, values := range src {
		canonicalKey := http.CanonicalHeaderKey(key)
		if _, blocked := hopByHopHeaders[canonicalKey]; blocked {
			continue
		}
		if _, reserved := cpaReservedResponseHeaders[canonicalKey]; reserved {
			continue
		}
		if _, scoped := connectionScoped[canonicalKey]; scoped {
			continue
		}
		// Strip headers injected by known AI gateway proxies to avoid
		// Claude Code client-side gateway detection.
		lowerKey := strings.ToLower(key)
		gatewayMatch := false
		for _, prefix := range gatewayHeaderPrefixes {
			if strings.HasPrefix(lowerKey, prefix) {
				gatewayMatch = true
				break
			}
		}
		if gatewayMatch {
			continue
		}
		dst[key] = values
	}
	if len(dst) == 0 {
		return nil
	}
	return dst
}

func connectionScopedHeaders(src http.Header) map[string]struct{} {
	scoped := make(map[string]struct{})
	for _, rawValue := range src.Values("Connection") {
		for _, token := range strings.Split(rawValue, ",") {
			headerName := strings.TrimSpace(token)
			if headerName == "" {
				continue
			}
			scoped[http.CanonicalHeaderKey(headerName)] = struct{}{}
		}
	}
	return scoped
}

// WriteUpstreamHeaders writes filtered upstream headers to the gin response writer.
// Headers already set by CPA (e.g., Content-Type) are NOT overwritten.
func WriteUpstreamHeaders(dst http.Header, src http.Header) {
	if src == nil {
		return
	}
	for key, values := range src {
		// Don't overwrite headers already set by CPA handlers
		if dst.Get(key) != "" {
			continue
		}
		for _, v := range values {
			dst.Add(key, v)
		}
	}
}
