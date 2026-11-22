package executor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

// TestClaudeCodeCaptureMatchesCloak compares a native Claude Code capture made
// by cmd/capture_claude_code with what the cloak would send, and reports every
// difference that needs a baseline update. It only runs when pointed at one:
//
//	CLAUDE_CODE_CAPTURE=<out>/requests.json go test ./internal/runtime/executor -run TestClaudeCodeCaptureMatchesCloak -v
//
// See docs/claude-code-cloak-rebaseline.md.
func TestClaudeCodeCaptureMatchesCloak(t *testing.T) {
	path := os.Getenv("CLAUDE_CODE_CAPTURE")
	if path == "" {
		t.Skip("set CLAUDE_CODE_CAPTURE=<capture dir>/requests.json to compare a native capture with the cloak")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	var requests []struct {
		Run     string      `json:"run"`
		Method  string      `json:"method"`
		Target  string      `json:"target"`
		Headers [][2]string `json:"headers"`
		Body    string      `json:"body"`
	}
	if err = json.Unmarshal(raw, &requests); err != nil {
		t.Fatalf("decode capture: %v", err)
	}

	checked := 0
	for _, req := range requests {
		if req.Method != http.MethodPost || !strings.HasPrefix(req.Target, "/v1/messages") || strings.Contains(req.Target, "count_tokens") {
			continue
		}
		body := []byte(req.Body)
		model := gjson.GetBytes(body, "model").String()
		header := func(name string) string {
			for _, h := range req.Headers {
				if strings.EqualFold(h[0], name) {
					return h[1]
				}
			}
			return ""
		}
		main := gjson.GetBytes(body, "system").Exists()
		name := req.Run + "/" + model
		if !main {
			name += "/auxiliary"
		}
		checked++
		t.Run(name, func(t *testing.T) {
			entrypoint := ""
			if m := regexp.MustCompile(`\(external, ([^,)]+)`).FindStringSubmatch(header("User-Agent")); m != nil {
				entrypoint = m[1]
			}
			nativeVersion := claudeCaptureVersion(header("User-Agent"))
			if baseline := helps.DefaultClaudeVersion(nil); nativeVersion != baseline {
				t.Errorf("capture is Claude Code %s but the cloak baseline is %s: bump the version constants", nativeVersion, baseline)
			}

			// Anthropic-Beta: the cloak's assembly for the same body and the same
			// caller betas must reproduce the native list in order.
			nativeBetas := header("anthropic-beta")
			oauth := strings.Contains(nativeBetas, claudeOAuthBeta)
			if got := claudeCodeCLIBetas(body, claudeRequestedBetas(nativeBetas, nil), oauth); got != nativeBetas {
				t.Errorf("Anthropic-Beta differs\n native: %s\n cloak:  %s\n missing from cloak: %v\n extra in cloak: %v",
					nativeBetas, got, claudeBetaDiff(nativeBetas, got), claudeBetaDiff(got, nativeBetas))
			}

			// Header names and the software versions the cloak pins.
			cloakReq := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(req.Body))
			cloakReq.Header = http.Header{}
			auth := &cliproxyauth.Auth{ID: "capture", Metadata: map[string]any{"access_token": "sk-ant-oat01-capture"}}
			stream := gjson.GetBytes(body, "stream").Bool()
			if errHeaders := applyClaudeHeaders(cloakReq, auth, "sk-ant-oat01-capture", stream, nil, body, nil, nil, false); errHeaders != nil {
				t.Fatalf("applyClaudeHeaders: %v", errHeaders)
			}
			for _, name := range []string{"X-Stainless-Package-Version", "X-Stainless-Runtime-Version", "X-Stainless-Lang", "X-Stainless-Runtime", "Anthropic-Version", "X-App"} {
				if native, cloak := header(name), cloakReq.Header.Get(name); native != cloak {
					t.Errorf("%s: native %q, cloak %q", name, native, cloak)
				}
			}
			if entrypoint == "cli" {
				if native, cloak := header("x-claude-code-request-class"), cloakReq.Header.Get("X-Claude-Code-Request-Class"); native != cloak {
					t.Errorf("x-claude-code-request-class: native %q, cloak %q", native, cloak)
				}
				if native, cloak := header("x-claude-1p-request-class"), cloakReq.Header.Get("X-Claude-1p-Request-Class"); native != cloak {
					t.Errorf("x-claude-1p-request-class: native %q, cloak %q", native, cloak)
				}
			}
			applyClaudeWireHeaderCasing(cloakReq)
			transportOwned := map[string]bool{"Host": true, "Content-Length": true, "Connection": true, "Accept-Encoding": true}
			var nativeNames, cloakNames []string
			for _, h := range req.Headers {
				if !transportOwned[h[0]] {
					nativeNames = append(nativeNames, h[0])
				}
			}
			for name := range cloakReq.Header {
				if !transportOwned[name] {
					cloakNames = append(cloakNames, name)
				}
			}
			if missing := claudeStringDiff(nativeNames, cloakNames); len(missing) > 0 {
				t.Errorf("headers the native client sends but the cloak does not (exact casing): %v", missing)
			}
			if extra := claudeStringDiff(cloakNames, nativeNames); len(extra) > 0 {
				t.Errorf("headers the cloak sends but the native client does not (exact casing): %v", extra)
			}

			if !main {
				return
			}
			billing := gjson.GetBytes(body, "system.0.text").String()
			if !strings.HasPrefix(billing, "x-anthropic-billing-header:") {
				t.Fatalf("system[0] is not a billing header: %.120q", billing)
			}

			// cc_version fingerprint: the salt and sampled indices must still hold
			// for one of the first user message's text blocks.
			if m := regexp.MustCompile(`cc_version=([0-9.]+)\.([0-9a-f]{3});`).FindStringSubmatch(billing); m != nil {
				var texts []string
				content := gjson.GetBytes(body, "messages.0.content")
				if content.Type == gjson.String {
					texts = append(texts, content.String())
				}
				content.ForEach(func(_, block gjson.Result) bool {
					if block.Get("type").String() == "text" {
						texts = append(texts, block.Get("text").String())
					}
					return true
				})
				matched := false
				for _, text := range texts {
					if computeFingerprint(text, m[1]) == m[2] {
						matched = true
						break
					}
				}
				if !matched {
					t.Errorf("no first-message text reproduces cc_version fingerprint %s: fingerprintSalt or the sampled indices changed", m[2])
				}
			} else {
				t.Errorf("billing header has no cc_version: %s", billing)
			}

			// cch: re-signing the zeroed body must give the native digits back.
			cchPattern := regexp.MustCompile(`cch=([0-9a-f]{5});`)
			if m := cchPattern.FindStringSubmatch(billing); m != nil {
				zeroed := strings.Replace(req.Body, "cch="+m[1]+";", "cch=00000;", 1)
				signed, errSign := signAnthropicMessagesBody([]byte(zeroed))
				if errSign != nil {
					t.Fatalf("sign: %v", errSign)
				}
				if got := cchPattern.FindStringSubmatch(gjson.GetBytes(signed, "system.0.text").String()); got == nil || got[1] != m[1] {
					t.Errorf("cch re-sign = %v, native %s: claudeCCHSeed or the body normalisation changed", got, m[1])
				}
			}

			if entrypoint != "cli" {
				return
			}
			// Billing field order for a first human turn, which is what the cloak claims.
			_, promptID := helps.ExtractClaudeBillingTags(body)
			cloakBody := checkSystemInstructionsWithSigningModeAt(body, false, true, nativeVersion, "cli", "", "2026-01-01", false, "", promptID, false, "human")
			if native, cloak := claudeBillingFieldNames(billing), claudeBillingFieldNames(gjson.GetBytes(cloakBody, "system.0.text").String()); strings.Join(native, ";") != strings.Join(cloak, ";") {
				t.Errorf("billing fields differ\n native: %v\n cloak:  %v", native, cloak)
			}
			if identity := gjson.GetBytes(body, "system.1.text").String(); identity != claudeCodeCLIIdentity {
				t.Errorf("native identity block changed: %q (cloak sends %q)", identity, claudeCodeCLIIdentity)
			}
			nativeDisplay := gjson.GetBytes(body, "thinking.display").String()
			if claudeModelUsesProgressDisplay(model) != (nativeDisplay == "updates") {
				t.Errorf("thinking.display: native %q, but claudeModelUsesProgressDisplay(%s) = %v", nativeDisplay, model, claudeModelUsesProgressDisplay(model))
			}
			if gjson.GetBytes(body, "fallbacks").Exists() {
				t.Logf("native body carries fallbacks %s (server-driven; compare with the cloak's injection)", gjson.GetBytes(body, "fallbacks").Raw)
			}
			// The cloak only sends billing + identity; list the rest so prompt
			// changes (new or removed model-specific blocks) are easy to review.
			for i, block := range gjson.GetBytes(body, "system").Array() {
				if i < 2 {
					continue
				}
				text := block.Get("text").String()
				firstLine, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
				t.Logf("native system[%d]: %d chars, cache_control=%s, starts %.80q", i, len(text), block.Get("cache_control").Raw, firstLine)
			}
		})
	}
	if checked == 0 {
		t.Fatal("capture has no /v1/messages requests")
	}
}

func claudeCaptureVersion(userAgent string) string {
	return regexp.MustCompile(`claude-cli/(\d+\.\d+\.\d+)`).FindStringSubmatch(userAgent + " claude-cli/0.0.0")[1]
}

func claudeBillingFieldNames(billing string) []string {
	billing = strings.TrimPrefix(billing, "x-anthropic-billing-header:")
	var names []string
	for _, field := range strings.Split(billing, ";") {
		if name, _, ok := strings.Cut(strings.TrimSpace(field), "="); ok {
			names = append(names, name)
		}
	}
	return names
}

// claudeBetaDiff lists betas in a that b lacks.
func claudeBetaDiff(a, b string) []string {
	return claudeStringDiff(strings.Split(a, ","), strings.Split(b, ","))
}

func claudeStringDiff(a, b []string) []string {
	present := make(map[string]bool, len(b))
	for _, item := range b {
		present[item] = true
	}
	var out []string
	for _, item := range a {
		if item != "" && !present[item] {
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}
