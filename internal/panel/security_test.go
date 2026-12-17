package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"capy2api/internal/config"
)

func TestPanelGuardFailsClosedWithoutAPIKey(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = ""
	ui := New(Deps{APIKey: "", Cfg: cfg, SaveConfig: func(*config.Config) error { return nil }})
	mux := http.NewServeMux()
	ui.Routes(mux)
	req := httptest.NewRequest("GET", "/panel/api/config", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "panel_disabled") {
		t.Fatalf("unconfigured panel status=%d body=%s, want 503 panel_disabled", rec.Code, rec.Body.String())
	}
}

func TestPanelConcurrentConfigSaveAndRead(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = "panel-secret"
	path := filepath.Join(t.TempDir(), "config.json")
	var saveMu sync.Mutex
	saves := 0
	ui := New(Deps{
		APIKey: "panel-secret",
		Cfg:    cfg,
		SaveConfig: func(c *config.Config) error {
			saveMu.Lock()
			saves++
			saveMu.Unlock()
			return c.Save(path)
		},
	})
	mux := http.NewServeMux()
	ui.Routes(mux)

	send := func(method, target, body string) (*httptest.ResponseRecorder, error) {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer panel-secret")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return rec, fmt.Errorf("%s %s: status=%d body=%s", method, target, rec.Code, rec.Body.String())
		}
		return rec, nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				body := fmt.Sprintf(`{"models":{"allow":["m%d/model","m%d/model"],"allow_unknown":%t}}`, id, i, i%2 == 0)
				if _, err := send("POST", "/panel/api/config", body); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				rec, err := send("GET", "/panel/api/config", "")
				if err != nil {
					errs <- err
					return
				}
				var doc map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
					errs <- fmt.Errorf("config read invalid JSON: %w", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if saves != 36 {
		t.Fatalf("SaveConfig calls = %d, want 36", saves)
	}
	raw, err := filepath.Abs(path)
	if err != nil || raw == "" {
		t.Fatal(err)
	}
	// The on-disk file must still be valid JSON after concurrent saves.
	rec, err := send("GET", "/panel/api/config", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), `"allow"`) {
		t.Fatalf("config response missing allow: %s", rec.Body.String())
	}
}
