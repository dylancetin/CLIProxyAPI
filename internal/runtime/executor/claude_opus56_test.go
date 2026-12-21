package executor

import "testing"

func TestClaudeOpus56SharesOpus55RequestCapabilities(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "CLAUDE-OPUS-5-6", "claude-opus-5-6[1m]", "anthropic/claude-opus-5-6"} {
		if !isClaudeOpus56Model(model) {
			t.Fatalf("%s: not detected as Opus 5.6", model)
		}
		if !isClaudePreservedThinkingModel(model) {
			t.Fatalf("%s: preserved thinking (drop_block) not enabled", model)
		}
		if !claudeModelUsesProgressDisplay(model) {
			t.Fatalf("%s: progress display not enabled", model)
		}
		if !claudeModelHasPerTurnEffort(model) {
			t.Fatalf("%s: per-turn effort not enabled", model)
		}
	}
	for _, model := range []string{"claude-opus-5-5", "claude-opus-5", "claude-opus-5-60"} {
		if isClaudeOpus56Model(model) {
			t.Fatalf("%s: wrongly detected as Opus 5.6", model)
		}
	}
}

func TestClaudeSonnet56IsNotSonnet5(t *testing.T) {
	model := "claude-sonnet-5-6"
	if !isClaudeSonnet56Model(model) {
		t.Fatal("claude-sonnet-5-6 not detected as Sonnet 5.6")
	}
	if isClaudeSonnet5Model(model) || isClaudeSonnet55Model(model) {
		t.Fatal("claude-sonnet-5-6 must not match the Sonnet 5 or 5.5 checks")
	}
	if !isClaudePreservedThinkingModel(model) || !claudeModelUsesProgressDisplay(model) || !claudeModelHasPerTurnEffort(model) {
		t.Fatal("claude-sonnet-5-6 missing preserved thinking, progress display, or per-turn effort")
	}
	if claudeThinkingTypeAcceptsBlockBinding(model, "enabled") || !claudeThinkingTypeAcceptsBlockBinding(model, "adaptive") {
		t.Fatal("claude-sonnet-5-6 block_binding must be adaptive-only")
	}
	if !isClaudeSonnet5Model("claude-sonnet-5") {
		t.Fatal("claude-sonnet-5 must still match the Sonnet 5 check")
	}
}
