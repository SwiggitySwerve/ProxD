package registry

import (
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
