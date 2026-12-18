package server

import (
	"net/http"
	"testing"
	"time"

	"capy2api/internal/config"
)

func TestKeyGateHotReloadPreservesLimiterState(t *testing.T) {
	s := newAdminTestServer(t)
	auth := func() *keyIdentity {
		r := &http.Request{Header: http.Header{}}
		r.Header.Set("Authorization", "Bearer named-secret")
		id, ok := s.keys.authenticate(r)
		if !ok {
			t.Fatal("named key auth failed")
		}
		return id
	}
	if err := s.SetAPIKeys([]config.APIKeySpec{{Name: "client", Key: "named-secret", MaxConcurrent: 1}}); err != nil {
		t.Fatal(err)
	}
	first := auth()
	if ok, code, _ := first.state.admit(time.Now()); !ok {
		t.Fatalf("first admit failed: %s", code)
	}
	if err := s.SetAPIKeys([]config.APIKeySpec{{Name: "renamed", Key: "named-secret", MaxConcurrent: 1, RPM: 50}}); err != nil {
		t.Fatal(err)
	}
	second := auth()
	if second.state != first.state {
		t.Fatal("hot reload replaced keyState and lost in-flight tracking")
	}
	if ok, code, _ := second.state.admit(time.Now()); ok || code != "concurrency_limit_exceeded" {
		t.Fatalf("admit after reload = ok=%v code=%q, want concurrency_limit_exceeded", ok, code)
	}
	first.state.release()
	stats := s.keys.stats()
	if len(stats) != 1 || stats[0].InFlight != 0 || stats[0].Accepted != 1 || stats[0].Name != "renamed" || stats[0].RPM != 50 {
		t.Fatalf("stats after reload/release = %+v", stats)
	}

	if err := s.SetAPIKeys([]config.APIKeySpec{{Name: "rpm", Key: "named-secret", RPM: 1}}); err != nil {
		t.Fatal(err)
	}
	rpmFirst := auth()
	if ok, code, _ := rpmFirst.state.admit(time.Now()); !ok {
		t.Fatalf("first RPM admit failed: %s", code)
	}
	if err := s.SetAPIKeys([]config.APIKeySpec{{Name: "rpm-renamed", Key: "named-secret", RPM: 1}}); err != nil {
		t.Fatal(err)
	}
	rpmSecond := auth()
	if ok, code, _ := rpmSecond.state.admit(time.Now()); ok || code != "rate_limit_exceeded" {
		t.Fatalf("RPM bucket reset across reload: ok=%v code=%q", ok, code)
	}
}
