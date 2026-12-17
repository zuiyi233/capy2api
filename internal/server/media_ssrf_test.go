package server

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsPublicMediaIPBlocksReservedRanges(t *testing.T) {
	v4 := func(a, b, c, d byte) string { return net.IPv4(a, b, c, d).String() }
	blocked := []string{
		v4(127, 0, 0, 1), v4(10, 0, 0, 1), v4(172, 16, 0, 1), v4(192, 168, 1, 1), v4(169, 254, 169, 254),
		v4(100, 64, 0, 1), v4(100, 127, 255, 254), // CGNAT / Tailscale
		v4(0, 0, 0, 0), v4(192, 0, 2, 1), v4(198, 18, 0, 1), v4(224, 0, 0, 1), v4(255, 255, 255, 255),
		"::1", "fc00::1", "fd12:3456::1", "fe80::1", "::ffff:127.0.0.1",
		"64:ff9b::7f00:1", "2001:db8::1", "ff02::1",
	}
	for _, raw := range blocked {
		if ip := net.ParseIP(raw); ip == nil {
			t.Fatalf("bad test IP %q", raw)
		} else if isPublicMediaIP(ip) {
			t.Errorf("isPublicMediaIP(%s) = true, want false", raw)
		}
	}
	allowed := []string{v4(1, 1, 1, 1), v4(8, 8, 8, 8), v4(93, 184, 216, 34), "2606:4700:4700::1111"}
	for _, raw := range allowed {
		if ip := net.ParseIP(raw); ip == nil {
			t.Fatalf("bad test IP %q", raw)
		} else if !isPublicMediaIP(ip) {
			t.Errorf("isPublicMediaIP(%s) = false, want true", raw)
		}
	}
}

func TestFetchMediaURLBlocksLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(tinyPNG)
	}))
	defer srv.Close()
	if _, _, err := fetchMediaURL(context.Background(), srv.URL+"/image.png"); err == nil {
		t.Fatal("fetchMediaURL accepted loopback target")
	}
}

func TestValidateRemoteImage(t *testing.T) {
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	if mt, err := validateRemoteImage("image/png", png); err != nil || mt != "image/png" {
		t.Fatalf("valid png rejected: mt=%q err=%v", mt, err)
	}
	if mt, err := validateRemoteImage("application/octet-stream", png); err != nil || mt != "image/png" {
		t.Fatalf("octet-stream png rejected: mt=%q err=%v", mt, err)
	}
	if _, err := validateRemoteImage("image/png", []byte("<html><body>not an image</body></html>")); err == nil {
		t.Fatal("HTML disguised as image was accepted")
	}
	if _, err := validateRemoteImage("text/html", png); err == nil {
		t.Fatal("mismatched Content-Type was accepted")
	}
	if mt, err := validateRemoteImage("image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)); err != nil || mt != "image/svg+xml" {
		t.Fatalf("valid SVG rejected: mt=%q err=%v", mt, err)
	}
	if _, err := validateRemoteImage("image/svg+xml", []byte(`<html><body><svg></svg></body></html>`)); err == nil {
		t.Fatal("HTML disguised as SVG was accepted")
	}
	if _, err := validateRemoteImage("image/png", []byte("hello world")); err == nil || !strings.Contains(err.Error(), "not a supported image") {
		t.Fatalf("non-image error = %v", err)
	}
}
