package registry

import "testing"

func TestWithClaudeBuiltinsAddsOpus56WhenCatalogLacksIt(t *testing.T) {
	models := WithClaudeBuiltins([]*ModelInfo{{ID: "claude-opus-5-5", Type: "claude"}})
	if len(models) != 3 || models[1].ID != "claude-opus-5-6" || models[2].ID != "claude-sonnet-5-6" {
		t.Fatalf("expected claude-opus-5-6 and claude-sonnet-5-6 appended, got %+v", models)
	}
	if models[2].Thinking == nil || models[2].Thinking.ZeroAllowed || models[2].Thinking.DisableType != "" {
		t.Fatalf("sonnet 5.6 thinking must stay always on: %+v", models[2].Thinking)
	}
	opus := models[1]
	if opus.ContextLength != 1000000 || opus.MaxCompletionTokens != 128000 {
		t.Fatalf("unexpected limits: %+v", opus)
	}
	if opus.Thinking == nil || opus.Thinking.ZeroAllowed || !opus.Thinking.DynamicAllowed || len(opus.Thinking.Levels) != 5 {
		t.Fatalf("unexpected thinking support: %+v", opus.Thinking)
	}
}

func TestWithClaudeBuiltinsKeepsCatalogDefinition(t *testing.T) {
	catalog := &ModelInfo{ID: "claude-opus-5-6", Type: "claude", DisplayName: "From catalog"}
	models := WithClaudeBuiltins([]*ModelInfo{catalog, {ID: "claude-sonnet-5-6", Type: "claude"}})
	if len(models) != 2 || models[0] != catalog {
		t.Fatalf("expected catalog entry to win, got %+v", models)
	}
}

func TestGetClaudeModelsIncludes56Models(t *testing.T) {
	seen := map[string]bool{}
	for _, model := range GetClaudeModels() {
		if model != nil {
			seen[model.ID] = true
		}
	}
	for _, id := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		if !seen[id] {
			t.Fatalf("%s missing from GetClaudeModels", id)
		}
	}
}
