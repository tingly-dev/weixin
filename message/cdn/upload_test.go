package cdn

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// stall holds a CDN POST without answering, as a stuck upload does.
func stall(r *http.Request, release <-chan struct{}) {
	select {
	case <-r.Context().Done():
	case <-release:
	}
}

func shortAttempts(t *testing.T, d time.Duration) {
	t.Helper()
	base := uploadAttemptBase
	uploadAttemptBase = d
	t.Cleanup(func() { uploadAttemptBase = base })
}

// A first POST that stalls (no response) times out on its own and the upload
// is retried, instead of holding until the caller's deadline.
func TestUploadRetriesAStalledAttempt(t *testing.T) {
	shortAttempts(t, 100*time.Millisecond)
	var n atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if n.Add(1) == 1 {
			stall(r, release)
			return
		}
		w.Header().Set("x-encrypted-param", "dl")
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := UploadBufferToCdn(ctx, []byte("png"), "", "fk", "", make([]byte, 16), srv.URL)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if got != "dl" || n.Load() != 2 {
		t.Fatalf("param=%q attempts=%d, want dl after 2", got, n.Load())
	}
}

// The caller's deadline ends the upload at once, without further attempts,
// and the error still says it was a deadline.
func TestUploadStopsAtTheCallersDeadline(t *testing.T) {
	var n atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		n.Add(1)
		stall(r, release)
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := UploadBufferToCdn(ctx, []byte("png"), "", "fk", "", make([]byte, 16), srv.URL)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if n.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", n.Load())
	}
}

func TestUploadAttemptTimeoutGrowsWithSize(t *testing.T) {
	if got := uploadAttemptTimeout(0); got != 30*time.Second {
		t.Errorf("empty: %v", got)
	}
	if got := uploadAttemptTimeout(10 << 20); got != 30*time.Second+160*time.Second {
		t.Errorf("10 MiB: %v", got)
	}
}
