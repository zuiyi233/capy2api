package publicapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type uploadTransport func(*http.Request) (*http.Response, error)

func (f uploadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUploadRetriesOnlySignedPut(t *testing.T) {
	declared, puts := 0, 0
	c := &Client{base: "https://api.test", key: "test", http: &http.Client{}}
	c.http.Transport = uploadTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.Method == "POST" {
			declared++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"targets":[{"fileId":"one","url":"https://storage.test/object?signature=private"}]}`))}, nil
		}
		puts++
		data, _ := io.ReadAll(r.Body)
		if r.Method != "PUT" || r.URL.RawQuery != "signature=private" || r.ContentLength != 4 ||
			string(data) != "data" || r.Header.Get("Content-Type") != "image/png" || r.Header.Get("Authorization") != "" {
			t.Fatal("PUT bytes or headers changed")
		}
		switch puts {
		case 1:
			return nil, io.EOF
		case 2:
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	file, err := c.UploadFile(context.Background(), "probe.png", "image/png", []byte("data"))
	if err != nil || file.FileID != "one" || declared != 1 || puts != 3 {
		t.Fatalf("declarations=%d PUTs=%d err=%v", declared, puts, err)
	}
}

func TestUploadFailuresHideSignedTarget(t *testing.T) {
	for _, status := range []int{0, 403, 503} {
		calls := 0
		c := &Client{http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			r.Body.Close()
			if status == 0 {
				return nil, io.EOF
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("private"))}, nil
		})}}
		err := c.putFile(context.Background(), "https://storage.test/?signature=private", "image/png", []byte("data"))
		want := 3
		if status == 403 {
			want = 1
		}
		if !errors.Is(err, ErrFileUpload) || strings.Contains(err.Error(), "private") || calls != want {
			t.Fatalf("status=%d calls=%d err=%v", status, calls, err)
		}
		var sf interface{ StorageFailure() bool }
		if !errors.As(err, &sf) || !sf.StorageFailure() {
			t.Fatalf("status=%d upload error is not marked as shared storage failure: %v", status, err)
		}
	}
}
