package server

import (
	"context"
	"errors"
	"fmt"
	nethttp "net/http"
	"testing"

	"capy2api/internal/config"
	"capy2api/internal/publicapi"
)

// The rotation budget is finite, so misclassifying a deterministic failure as
// retryable wastes an account slot on every request. Misclassifying a transient
// one as permanent turns one bad account into a 50% error rate.
func TestRetryableUpstream(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "exhausted upload retries must not rotate accounts",
			err:  fmt.Errorf("upload image: %w: storage status 503", publicapi.ErrFileUpload),
			want: false,
		},
		{
			name: "device offline is the case this exists for",
			err:  errors.New(`POST /orgs/org_x/jams -> 400: {"_tag":"capy/InvalidRequest","message":"This device is offline"}`),
			want: true,
		},
		{
			name: "upstream 5xx",
			err:  errors.New("GET /app/models -> 503: unavailable"),
			want: true,
		},
		{
			name: "timeout",
			err:  fmt.Errorf("poll: context deadline exceeded"),
			want: true,
		},
		{
			name: "connection reset",
			err:  errors.New("read tcp: connection reset by peer"),
			want: true,
		},
		{
			name: "unauthorized is deterministic",
			err:  errors.New("POST /app/me -> 401: capy/Unauthorized"),
			want: false,
		},
		{
			name: "bad request is deterministic",
			err:  errors.New(`POST /orgs/x/jams -> 400: {"message":"invalid model"}`),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}
	for _, c := range cases {
		if got := retryableUpstream(c.err); got != c.want {
			t.Errorf("%s: retryableUpstream = %v, want %v (err=%v)", c.name, got, c.want, c.err)
		}
	}
}

// A 401 must not be retried: it is the same on every account and would just
// delay the error the caller needs to see.
func TestRetryableUpstreamRejects401(t *testing.T) {
	if retryableUpstream(errors.New("POST /app/me -> 401: capy/Unauthorized")) {
		t.Fatal("401 should not be retried on another account")
	}
}

type storageNeutralTestError struct{}

func (storageNeutralTestError) Error() string {
	return "upload file bytes: storage status 503 (attempt 3/3)"
}
func (storageNeutralTestError) Unwrap() error        { return publicapi.ErrFileUpload }
func (storageNeutralTestError) StorageFailure() bool { return true }

func TestFileUploadFailureStaysUpstreamError(t *testing.T) {
	s := New(config.Defaults(), nil, nil, nil)
	err := fmt.Errorf("upload image: %w", storageNeutralTestError{})
	if retryableUpstream(err) {
		t.Fatal("storage upload failure must not rotate accounts")
	}
	aerr := s.classifyChatError(err, context.Background())
	if aerr == nil || aerr.Status != nethttp.StatusServiceUnavailable || aerr.Code != "upstream_error" {
		t.Fatalf("classifyChatError = %+v, want 503 upstream_error", aerr)
	}
	code, _ := streamErrorInfo(err)
	if code != "upstream_error" {
		t.Fatalf("streamErrorInfo code = %q, want upstream_error", code)
	}
}
