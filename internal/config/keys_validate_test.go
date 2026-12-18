package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAPIKeys(t *testing.T) {
	if _, err := ValidateAPIKeys("master", []APIKeySpec{{Name: " Default ", Key: "k"}}); err == nil {
		t.Fatal("reserved name accepted")
	}
	if _, err := ValidateAPIKeys("master", []APIKeySpec{{Name: "a", Key: "k"}, {Name: "A", Key: "k2"}}); err == nil {
		t.Fatal("case-insensitive duplicate name accepted")
	}
	if _, err := ValidateAPIKeys("master", []APIKeySpec{{Name: "a", Key: "same"}, {Name: "b", Key: "same"}}); err == nil {
		t.Fatal("duplicate key accepted")
	}
	if _, err := ValidateAPIKeys("master", []APIKeySpec{{Name: "a", Key: "master"}}); err == nil {
		t.Fatal("key equal to master accepted")
	}
	if _, err := ValidateAPIKeys("master", []APIKeySpec{{Name: "a", Key: "k", RPM: -1}}); err == nil {
		t.Fatal("negative RPM accepted")
	}
	if _, err := ValidateAPIKeys("master", []APIKeySpec{{Name: "a", Key: "k", MaxConcurrent: -1}}); err == nil {
		t.Fatal("negative MaxConcurrent accepted")
	}
	clean, err := ValidateAPIKeys("master", []APIKeySpec{{Name: " a ", Key: " k ", Models: []string{" m1 ", "", "m2", "m1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(clean) != 1 || clean[0].Name != "a" || clean[0].Key != "k" || strings.Join(clean[0].Models, ",") != "m1,m2" {
		t.Fatalf("normalized keys = %+v", clean)
	}
}

func TestConfigSaveRejectsInvalidAPIKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := Defaults()
	cfg.APIKey = "master"
	cfg.APIKeys = []APIKeySpec{{Name: "default", Key: "other"}}
	if err := cfg.Save(path); err == nil {
		t.Fatal("Save accepted invalid api_keys")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid config was written: %v", err)
	}
	cfg.APIKeys = []APIKeySpec{{Name: "client", Key: "named"}}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("valid config Save: %v", err)
	}
}

func TestConfigLoadRejectsInvalidAPIKeysAndNilSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"api_key":"master","api_keys":[{"name":"default","key":"other"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path); err == nil {
		t.Fatal("Load accepted reserved api key name")
	}
	var nilCfg *Config
	if err := nilCfg.Save(path); err == nil {
		t.Fatal("nil Config.Save succeeded")
	}
}
