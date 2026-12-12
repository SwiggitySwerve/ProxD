package registry

import (
	"fmt"
	"testing"

	"github.com/MoeForge/moego/json"
)

// The embedded catalog is the fallback when the remote catalog is unreachable. Persistent is
// selected through a configuration_update item mid-session, which the proxy keeps only for
// models that support configuration updates. Native web search matches every other Codex model.
func TestEmbeddedGPT63AstraSupportsEffortUpdates(t *testing.T) {
	var catalog staticModelsJSON
	if err := json.Unmarshal(embeddedModelsJSON, &catalog); err != nil {
		t.Fatalf("parse embedded catalog: %v", err)
	}
	sections := map[string][]*ModelInfo{
		"codex-team": catalog.CodexTeam,
		"codex-plus": catalog.CodexPlus,
		"codex-pro":  catalog.CodexPro,
	}
	for name, models := range sections {
		found := false
		for _, model := range models {
			if model == nil || model.ID != "gpt-6.3-astra" {
				continue
			}
			found = true
			if !model.SupportConfigurationUpdate {
				t.Errorf("%s gpt-6.3-astra: support_configuration_update = false, want true", name)
			}
			if model.NativeCapabilities == nil || model.NativeCapabilities.WebSearch == nil || !*model.NativeCapabilities.WebSearch {
				t.Errorf("%s gpt-6.3-astra: native_capabilities.web_search not true", name)
			}
		}
		if !found {
			t.Errorf("%s: gpt-6.3-astra missing from the embedded catalog", name)
		}
	}
}

func TestGetModelThinkingModesAcrossClients(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("b-pro", "codex", []*ModelInfo{{ID: "m", Thinking: &ThinkingSupport{Modes: []string{"ultra", "persistent"}}}})
	r.RegisterClient("a-free", "codex", []*ModelInfo{{ID: "m", Thinking: &ThinkingSupport{}}})
	anyModes, allModes, ok := r.GetModelThinkingModes("m")
	if !ok || fmt.Sprint(anyModes) != "[ultra persistent]" || len(allModes) != 0 {
		t.Fatalf("GetModelThinkingModes = %v, %v, %v; want [ultra persistent], [], true", anyModes, allModes, ok)
	}
	r.UnregisterClient("a-free")
	if _, allModes, _ = r.GetModelThinkingModes("m"); fmt.Sprint(allModes) != "[ultra persistent]" {
		t.Fatalf("allModes after the free client left = %v, want [ultra persistent]", allModes)
	}
	if _, _, ok = r.GetModelThinkingModes("missing"); ok {
		t.Fatal("ok = true for an unregistered model")
	}
	r.RegisterClient("c-compat", "openai-compatibility", []*ModelInfo{{ID: "plain"}})
	if _, _, ok = r.GetModelThinkingModes("plain"); ok {
		t.Fatal("ok = true for a model registered without thinking metadata")
	}
	r.RegisterClient("c-compat-m", "openai-compatibility", []*ModelInfo{{ID: "m"}})
	if _, allModes, _ = r.GetModelThinkingModes("m"); fmt.Sprint(allModes) != "[ultra persistent]" {
		t.Fatalf("allModes with a client lacking thinking metadata = %v, want [ultra persistent]", allModes)
	}
}
