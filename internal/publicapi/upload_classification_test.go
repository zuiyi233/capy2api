package publicapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func isStorageFailure(err error) bool {
	var sf interface{ StorageFailure() bool }
	return errors.As(err, &sf) && sf.StorageFailure()
}

func TestCreateUploadTargetsClassification(t *testing.T) {
	t.Run("5xx is account-neutral storage failure", func(t *testing.T) {
		c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("upstream down"))}, nil
		})}}
		_, err := c.CreateUploadTargets(context.Background(), []UploadFileSpec{{Name: "a.png", MediaType: "image/png", SizeBytes: 1}})
		if !errors.Is(err, ErrFileUpload) || !isStorageFailure(err) {
			t.Fatalf("503 declare err=%v, want fileUploadError", err)
		}
		var se *StatusError
		if errors.As(err, &se) {
			t.Fatalf("503 declare should not be a StatusError: %v", err)
		}
	})
	for _, status := range []int{400, 401, 403, 429} {
		t.Run("account-visible", func(t *testing.T) {
			c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
				r.Body.Close()
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("denied"))}, nil
			})}}
			_, err := c.CreateUploadTargets(context.Background(), []UploadFileSpec{{Name: "a.png", MediaType: "image/png", SizeBytes: 1}})
			var se *StatusError
			if !errors.As(err, &se) || se.Status != status || isStorageFailure(err) {
				t.Fatalf("status %d err=%v, want StatusError", status, err)
			}
		})
	}
	t.Run("malformed JSON", func(t *testing.T) {
		c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{not json"))}, nil
		})}}
		_, err := c.CreateUploadTargets(context.Background(), []UploadFileSpec{{Name: "a.png", MediaType: "image/png", SizeBytes: 1}})
		if !isStorageFailure(err) || strings.Contains(err.Error(), "api.test") {
			t.Fatalf("malformed declare err=%v", err)
		}
	})
	t.Run("target count mismatch", func(t *testing.T) {
		c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"targets":[]}`))}, nil
		})}}
		_, err := c.CreateUploadTargets(context.Background(), []UploadFileSpec{{Name: "a.png", MediaType: "image/png", SizeBytes: 1}})
		if !isStorageFailure(err) {
			t.Fatalf("mismatch declare err=%v, want storage failure", err)
		}
	})
	t.Run("transport error hides endpoint and is neutral", func(t *testing.T) {
		c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return nil, errors.New("dial tcp https://api.test failed")
		})}}
		_, err := c.CreateUploadTargets(context.Background(), []UploadFileSpec{{Name: "a.png", MediaType: "image/png", SizeBytes: 1}})
		if !isStorageFailure(err) || strings.Contains(err.Error(), "api.test") {
			t.Fatalf("transport declare err=%v", err)
		}
	})
	t.Run("context cancellation preserved", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
			return nil, ctx.Err()
		})}}
		_, err := c.CreateUploadTargets(ctx, []UploadFileSpec{{Name: "a.png", MediaType: "image/png", SizeBytes: 1}})
		if !errors.Is(err, context.Canceled) || isStorageFailure(err) {
			t.Fatalf("canceled declare err=%v, want context.Canceled", err)
		}
	})
}

func TestUploadFileBadTargetIsStorageFailure(t *testing.T) {
	for name, body := range map[string]string{
		"missing url":   `{"targets":[{"fileId":"f1"}]}`,
		"missing id":    `{"targets":[{"url":"https://storage.test/put?sig=secret"}]}`,
		"bad scheme":    `{"targets":[{"fileId":"f1","url":"file:///etc/passwd"}]}`,
		"relative url":  `{"targets":[{"fileId":"f1","url":"/upload/123"}]}`,
		"empty targets": `{"targets":[{"fileId":"f1","url":""}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := &Client{base: "https://api.test", key: "k", http: &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
				r.Body.Close()
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			_, err := c.UploadFile(context.Background(), "a.png", "image/png", []byte("data"))
			if !isStorageFailure(err) {
				t.Fatalf("err=%v, want storage failure", err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "/etc/passwd") {
				t.Fatalf("error leaked target URL: %v", err)
			}
		})
	}
}
