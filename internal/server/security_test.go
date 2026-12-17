package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"capy2api/internal/config"
	"capy2api/internal/pool"
	"capy2api/internal/reqlog"
	"capy2api/internal/store"
)

func newAdminTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := config.Defaults()
	cfg.APIKey = "master-secret"
	cfg.APIKeys = []config.APIKeySpec{{Name: "client", Key: "named-secret", RPM: 100}}
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{
		UID:       "user_secret_uid_123",
		SessionID: "sess_1",
		OrgIDs:    []string{"org_1"},
		DeviceID:  "device_1",
		Enabled:   true,
		APIKey:    "capy_test",
		Email:     "secret@example.com",
	}
	if err := st.Save(acc); err != nil {
		t.Fatal(err)
	}
	p := pool.New(cfg)
	if err := p.Sync(st); err != nil {
		t.Fatal(err)
	}
	return New(cfg, p, nil, nil)
}

func newAdminTestServerWithLog(t *testing.T) *Server {
	s := newAdminTestServer(t)
	rl := reqlog.New(reqlog.Config{})
	rl.Begin()
	rl.Record(reqlog.Event{RequestID: "req-metric", Model: "m1", OK: true, DurationMs: 80, TTFTMs: 50})
	s.SetRequestLog(rl)
	return s
}

func TestAdminEndpointsRequireMasterKeyAndRedactUIDs(t *testing.T) {
	s := newAdminTestServerWithLog(t)
	mux := http.NewServeMux()
	s.Routes(mux)
	do := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for _, path := range []string{"/status", "/metrics"} {
		if rec := do(path, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without key status=%d, want 401", path, rec.Code)
		}
		if rec := do(path, "named-secret"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with named key status=%d, want 401", path, rec.Code)
		}
	}
	status := do("/status", "master-secret")
	if status.Code != http.StatusOK {
		t.Fatalf("/status status=%d body=%s", status.Code, status.Body.String())
	}
	body := status.Body.String()
	if strings.Contains(body, "user_secret_uid_123") || strings.Contains(body, "secret@example.com") {
		t.Fatalf("/status leaked raw account identifiers: %s", body)
	}
	hashed := metricsAccountLabel("user_secret_uid_123")
	if !strings.Contains(body, hashed) {
		t.Fatalf("/status missing redacted account label %q", hashed)
	}

	metrics := do("/metrics", "master-secret")
	if metrics.Code != http.StatusOK {
		t.Fatalf("/metrics status=%d", metrics.Code)
	}
	mbody := metrics.Body.String()
	if strings.Contains(mbody, "user_secret_uid_123") || strings.Contains(mbody, "secret@example.com") {
		t.Fatalf("/metrics leaked raw account identifiers: %s", mbody)
	}
	if !strings.Contains(mbody, `uid="`+hashed+`"`) {
		t.Fatalf("/metrics missing hashed uid label: %s", mbody)
	}
	for _, want := range []string{
		"capy2api_stream_divergences_total",
		"capy2api_stream_single_block_turns_total",
		"capy2api_realtime_slow_subscriber_drops_total",
		"capy2api_model_ttft_p50_ms",
	} {
		if !strings.Contains(mbody, want) {
			t.Errorf("/metrics missing %s", want)
		}
	}
}
