package executor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Values below come from native Claude Code 2.1.354 requests captured with
// cmd/capture_claude_code on 2026-12-21 (Fable 5.2, Fable 5.1, Opus 5.5,
// Sonnet 5.5, Sonnet 5 and Haiku 5.5 on the cli and sdk-cli entrypoints, plus
// the Haiku 4.5 quota probe). The first prompt of each run was "say hi".
//
// The binary no longer ships readable JS, so the turn counters were confirmed
// with a three-prompt session against a mock API that answered with SSE (the
// second prompt triggered a Read tool call). cli sent 1/1, 2/2, 2/2 for the
// tool-result continuation (same cc_prompt_id), then 3/3; sdk-cli sent 0/1,
// 0/2, 0/2, 0/3.

func TestClaudeCode2354VersionBaseline(t *testing.T) {
	if got := helps.DefaultClaudeVersion(nil); got != "2.1.354" {
		t.Fatalf("DefaultClaudeVersion = %q, want 2.1.354", got)
	}
}

func TestClaudeCode2354FirstPromptBillingHeader(t *testing.T) {
	tests := []struct {
		name       string
		entrypoint string
		promptID   string
		want       string
	}{
		{
			name:       "cli",
			entrypoint: "cli",
			promptID:   "7dfa55d1-30c3-435c-96d7-121b2e0525ce",
			want:       "x-anthropic-billing-header: cc_version=2.1.354.952; cc_entrypoint=cli; cch=00000; cc_prompt_id=7dfa55d1-30c3-435c-96d7-121b2e0525ce; cc_turn_origin=human; cc_prompt_index=1; cc_turn_index=1;",
		},
		{
			name:       "sdk-cli",
			entrypoint: "sdk-cli",
			promptID:   "8dfe9a05-aded-4ecc-9613-9d02deefaced",
			want:       "x-anthropic-billing-header: cc_version=2.1.354.952; cc_entrypoint=sdk-cli; cch=00000; cc_prompt_id=8dfe9a05-aded-4ecc-9613-9d02deefaced; cc_turn_origin=sdk; cc_prompt_index=0; cc_turn_index=1;",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A fresh continuity entry yields prompt ordinal 0 and turn 1.
			got := generateBillingHeaderWithTurn(true, "2.1.354", "say hi", tt.entrypoint, "", false, "", tt.promptID, claudeTurnOriginForEntrypoint(tt.entrypoint), 0, 1, true)
			if got != tt.want {
				t.Fatalf("billing header\n got: %s\nwant: %s", got, tt.want)
			}
		})
	}
}

// Claude Code stamps a turn position on each prompt when it is typed and every
// request of that prompt reuses it. The prompt index grows only for
// human-origin turns, so sdk sessions keep it at 0.
func TestClaudeCode2354BillingTurnPosition(t *testing.T) {
	tests := []struct {
		name          string
		origin        string
		promptOrdinal int
		turnIndex     int
		wantPrompt    int
		wantTurn      int
	}{
		{name: "cli first prompt", origin: "human", promptOrdinal: 0, turnIndex: 1, wantPrompt: 1, wantTurn: 1},
		{name: "cli second prompt", origin: "human", promptOrdinal: 1, turnIndex: 2, wantPrompt: 2, wantTurn: 2},
		{name: "sdk first prompt", origin: "sdk", promptOrdinal: 0, turnIndex: 1, wantPrompt: 0, wantTurn: 1},
		{name: "sdk third prompt", origin: "sdk", promptOrdinal: 2, turnIndex: 3, wantPrompt: 0, wantTurn: 3},
		{name: "non-prompt origin keeps earlier human count", origin: "task_notification", promptOrdinal: 1, turnIndex: 2, wantPrompt: 1, wantTurn: 2},
		{name: "invalid counters clamp", origin: "human", promptOrdinal: -3, turnIndex: 0, wantPrompt: 1, wantTurn: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPrompt, gotTurn := claudeBillingTurnPosition(tt.origin, tt.promptOrdinal, tt.turnIndex)
			if gotPrompt != tt.wantPrompt || gotTurn != tt.wantTurn {
				t.Fatalf("claudeBillingTurnPosition(%q, %d, %d) = %d/%d, want %d/%d", tt.origin, tt.promptOrdinal, tt.turnIndex, gotPrompt, gotTurn, tt.wantPrompt, tt.wantTurn)
			}
		})
	}
}

func TestClaudeCode2354ContinuityCountersFollowPrompts(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const credential, session = "cred-2354", "11111111-2222-4333-8444-555555555555"
	begin := func(newPrompt bool) (string, uint64, string, int, int) {
		key, seq, _, _, promptID, promptIndex, turnIndex, _ := helps.BeginClaudeContinuityWithCounters(credential, session, newPrompt, "")
		return key, seq, promptID, promptIndex, turnIndex
	}
	commit := func(key string, seq uint64, promptID string, promptIndex, turnIndex int) {
		helps.CommitClaudeContinuityWithCounters(key, seq, "msg_"+promptID[:8], "", promptID, promptIndex, turnIndex)
	}

	key, seq, prompt1, p, turn := begin(true)
	if p != 0 || turn != 1 {
		t.Fatalf("first prompt counters = %d/%d, want 0/1", p, turn)
	}
	commit(key, seq, prompt1, p, turn)

	key, seq, promptTool, p, turn := begin(false)
	if promptTool != prompt1 || p != 0 || turn != 1 {
		t.Fatalf("tool continuation = %s %d/%d, want %s 0/1", promptTool, p, turn, prompt1)
	}
	commit(key, seq, promptTool, p, turn)

	_, _, prompt2, p, turn := begin(true)
	if prompt2 == prompt1 || p != 1 || turn != 2 {
		t.Fatalf("second prompt = %s %d/%d, want a new prompt at 1/2", prompt2, p, turn)
	}
}

func TestClaudeCode2354RequestClassHeaders(t *testing.T) {
	const token = "sk-ant-oat01-2354"
	mainBody := `{"model":"claude-fable-5-2","max_tokens":128000,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.952; cc_entrypoint=cli; cch=00000; cc_prompt_id=7dfa55d1-30c3-435c-96d7-121b2e0525ce; cc_turn_origin=human; cc_prompt_index=1; cc_turn_index=1;"}],"messages":[{"role":"user","content":"say hi"}]}`
	tests := []struct {
		name           string
		body           string
		incoming       http.Header
		wantClass      string
		wantFirstParty string
		wantPromptID   string
	}{
		{
			name:           "main thread",
			body:           mainBody,
			wantClass:      "main",
			wantFirstParty: "main",
			wantPromptID:   "7dfa55d1-30c3-435c-96d7-121b2e0525ce",
		},
		{
			name:           "quota probe",
			body:           `{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`,
			wantClass:      "auxiliary",
			wantFirstParty: "summary-extraction",
		},
		{
			name:           "session title helper",
			body:           `{"model":"claude-haiku-5-5","max_tokens":128000,"system":[{"type":"text","text":"Return a short title."}],"messages":[{"role":"user","content":"hello"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}}}`,
			wantClass:      "auxiliary",
			wantFirstParty: "summary-extraction",
		},
		{
			name:           "foreground subagent",
			body:           mainBody,
			incoming:       http.Header{"X-Claude-Code-Agent-Id": {"agent-1"}},
			wantClass:      "subagent",
			wantFirstParty: "blocking-subagent",
			wantPromptID:   "7dfa55d1-30c3-435c-96d7-121b2e0525ce",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(tt.body))
			req.Header = http.Header{}
			auth := &cliproxyauth.Auth{ID: "2354", Metadata: map[string]any{"access_token": token}}
			if err := applyClaudeHeaders(req, auth, token, false, nil, []byte(tt.body), nil, tt.incoming, false); err != nil {
				t.Fatalf("applyClaudeHeaders: %v", err)
			}
			for name, want := range map[string]string{
				"X-Claude-Code-Request-Class": tt.wantClass,
				"X-Claude-1p-Request-Class":   tt.wantFirstParty,
				"X-Claude-Code-Sandy-Plover":  "[]",
				"X-Claude-Code-Prompt-Id":     tt.wantPromptID,
			} {
				if got := req.Header.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestClaudeCode2354RequestClassHeadersOnlyOnFirstParty(t *testing.T) {
	const token = "sk-ant-oat01-2354"
	body := []byte(`{"model":"claude-fable-5-2","messages":[{"role":"user","content":"say hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "https://gateway.example.com/v1/messages", strings.NewReader(string(body)))
	req.Header = http.Header{}
	auth := &cliproxyauth.Auth{ID: "2354", Metadata: map[string]any{"access_token": token}}
	if err := applyClaudeHeaders(req, auth, token, false, nil, body, nil, nil, false); err != nil {
		t.Fatalf("applyClaudeHeaders: %v", err)
	}
	for _, name := range []string{"X-Claude-Code-Request-Class", "X-Claude-1p-Request-Class", "X-Claude-Code-Sandy-Plover", "X-Claude-Code-Prompt-Id"} {
		if got := req.Header.Get(name); got != "" {
			t.Errorf("%s = %q on a custom gateway, want absent", name, got)
		}
	}
}

func TestClaudeCode2354ConfirmedClientKeepsOwnRequestClasses(t *testing.T) {
	const token = "sk-ant-oat01-2354"
	body := []byte(`{"model":"claude-fable-5-2","messages":[{"role":"user","content":"say hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(string(body)))
	req.Header = http.Header{}
	auth := &cliproxyauth.Auth{ID: "2354", Metadata: map[string]any{"access_token": token}}
	incoming := http.Header{
		"X-Claude-Code-Request-Class": {"compaction"},
		"X-Claude-1p-Request-Class":   {"main"},
	}
	if err := applyClaudeHeaders(req, auth, token, false, nil, body, nil, incoming, true); err != nil {
		t.Fatalf("applyClaudeHeaders: %v", err)
	}
	if got := req.Header.Get("X-Claude-Code-Request-Class"); got != "compaction" {
		t.Errorf("X-Claude-Code-Request-Class = %q, want the client's compaction", got)
	}
	if got := req.Header.Get("X-Claude-1p-Request-Class"); got != "main" {
		t.Errorf("X-Claude-1p-Request-Class = %q, want the client's main", got)
	}

	// A confirmed client that sent its own gateway class but no first-party
	// class gets none derived from a class CPA would not have chosen.
	req = httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(string(body)))
	req.Header = http.Header{}
	if err := applyClaudeHeaders(req, auth, token, false, nil, body, nil, http.Header{"X-Claude-Code-Request-Class": {"compaction"}}, true); err != nil {
		t.Fatalf("applyClaudeHeaders: %v", err)
	}
	if got := req.Header.Get("X-Claude-1p-Request-Class"); got != "" {
		t.Errorf("X-Claude-1p-Request-Class = %q, want absent next to a client-owned compaction class", got)
	}
}
