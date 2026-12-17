package server

import (
	"encoding/json"
	"testing"

	"capy2api/internal/config"
)

// Model capability boundaries are owned by the calling AI agent configuration;
// the gateway must not hardcode a model allowlist or fabricate capability
// fields in /v1/models.
func TestModelObjectLeavesCapabilitiesToCaller(t *testing.T) {
	cfg := config.Defaults()
	cfg.Models.Allow = []string{
		"deepseek/deepseek-v4.1-flash-ads",
		"zai/glm-5.3-flash-ads",
		"particle/particle-1",
	}
	s := New(cfg, nil, nil, nil)
	created := s.modelsCreated()
	for _, id := range cfg.Models.Allow {
		obj := s.modelObject(id, "", created)
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"modalities", "supports_vision", "supports_reasoning"} {
			if _, ok := decoded[forbidden]; ok {
				t.Errorf("%s: gateway invented capability field %q: %v", id, forbidden, decoded)
			}
		}
		if decoded["id"] != id || decoded["object"] != "model" {
			t.Errorf("%s: unexpected identity fields: %v", id, decoded)
		}
	}
}
