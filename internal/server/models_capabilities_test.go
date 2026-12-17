package server

import "testing"

func TestModelModalitiesVisionCapabilities(t *testing.T) {
	vision := []string{
		"deepseek/deepseek-v4.1-flash-ads",
		"deepseek/deepseek-v4.1-flash-1017",
		"zai/glm-5.3-flash-ads",
		"zai/glm-5.3-flash",
	}
	for _, id := range vision {
		obj := decorateModelObject(map[string]any{"id": id})
		mod, ok := obj["modalities"].(map[string]any)
		if !ok {
			t.Fatalf("%s: missing modalities object: %#v", id, obj["modalities"])
		}
		in, _ := mod["input"].([]string)
		if len(in) != 2 || in[0] != "text" || in[1] != "image" {
			t.Errorf("%s: input modalities = %v, want [text image]", id, in)
		}
		if obj["supports_vision"] != true {
			t.Errorf("%s: supports_vision = %v, want true", id, obj["supports_vision"])
		}
	}

	textOnly := []string{
		"particle/particle-1",
		"zai/glm-5.3-flash-lite",
		"deepseek/deepseek-v4.1-chat-ads",
		"",
	}
	for _, id := range textOnly {
		obj := decorateModelObject(map[string]any{"id": id})
		mod, ok := obj["modalities"].(map[string]any)
		if !ok {
			t.Fatalf("%s: missing modalities object", id)
		}
		in, _ := mod["input"].([]string)
		if len(in) != 1 || in[0] != "text" {
			t.Errorf("%s: input modalities = %v, want [text]", id, in)
		}
		if obj["supports_vision"] != false {
			t.Errorf("%s: supports_vision = %v, want false", id, obj["supports_vision"])
		}
	}
}

func TestDecorateModelObjectPreservesUpstreamFields(t *testing.T) {
	obj := decorateModelObject(map[string]any{
		"id":                 "zai/glm-5.3-flash-ads",
		"modalities":         map[string]any{"input": []string{"text"}},
		"owned_by":           "capy",
		"supports_reasoning": false,
	})
	if obj["owned_by"] != "capy" {
		t.Fatalf("owned_by changed: %#v", obj)
	}
	if obj["supports_reasoning"] != false {
		t.Fatalf("upstream supports_reasoning overwritten: %#v", obj)
	}
	in := obj["modalities"].(map[string]any)["input"].([]string)
	if len(in) != 1 {
		t.Fatalf("upstream modalities overwritten: %#v", obj["modalities"])
	}
}
