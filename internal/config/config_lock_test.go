package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestModelsSnapshotIsolation(t *testing.T) {
	cfg := Defaults()
	cfg.SetModels(ModelsConfig{AdsOnly: true, Allow: []string{"a/model"}, Hidden: []string{"h/model"}})
	snap := cfg.ModelsSnapshot()
	snap.Allow[0] = "mutated"
	snap.Hidden[0] = "mutated"
	again := cfg.ModelsSnapshot()
	if again.Allow[0] != "a/model" || again.Hidden[0] != "h/model" {
		t.Fatalf("snapshot aliased internal slices: %+v", again)
	}
}

func TestConfigSaveIsAtomicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := Defaults()
	cfg.SetModels(ModelsConfig{AdsOnly: true, Allow: []string{"one/model"}})
	// Simulate an existing file with looser permissions so Save must tighten.
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("config mode = %o, want 600", perm)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models struct {
			AdsOnly bool     `json:"ads_only"`
			Allow   []string `json:"allow"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("saved config is not valid JSON: %v", err)
	}
	if !doc.Models.AdsOnly || len(doc.Models.Allow) != 1 || doc.Models.Allow[0] != "one/model" {
		t.Fatalf("saved models = %+v", doc.Models)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config.json" {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}
}

func TestConfigConcurrentSnapshotsAndAtomicSaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := Defaults()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if (id+i)%2 == 0 {
					cfg.SetModels(ModelsConfig{AdsOnly: true, Allow: []string{"even/model"}})
				} else {
					cfg.SetModels(ModelsConfig{AdsOnly: false, Allow: []string{"odd/model"}})
				}
				snap := cfg.ModelsSnapshot()
				if len(snap.Allow) != 1 {
					t.Errorf("snapshot lost allow list: %+v", snap)
					return
				}
			}
		}(w)
	}
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if err := cfg.Save(path); err != nil {
					t.Errorf("Save: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("final config is torn JSON: %v", err)
	}
}
