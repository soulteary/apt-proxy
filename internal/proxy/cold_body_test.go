package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

type flushCounter struct {
	*httptest.ResponseRecorder
	calls              int
	writeErr, flushErr error
}

func (w *flushCounter) FlushError() error { w.calls++; return w.flushErr }
func (w *flushCounter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(p)
}

func TestColdBodyFlushesOneStagedWrite(t *testing.T) {
	for _, tc := range []struct {
		name, cache   string
		status        int
		trailer, body bool
		want          int
	}{
		{"staged miss", "MISS", http.StatusOK, true, true, 1},
		{"cache hit", "HIT", http.StatusOK, true, true, 0},
		{"uncacheable", "SKIP", http.StatusOK, true, true, 0},
		{"no staging", "MISS", http.StatusOK, false, true, 0},
		{"bodyless", "MISS", http.StatusNoContent, true, false, 0},
		{"empty response", "MISS", http.StatusOK, true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := &flushCounter{ResponseRecorder: httptest.NewRecorder()}
			started, finished := 0, 0
			w := &coldBodyWriter{responseWriter: &responseWriter{ResponseWriter: dst}, ctx: t.Context(), startBody: func(context.Context) func() {
				started++
				return func() { finished++ }
			}}
			w.Header().Set(httpcache.CacheHeader, tc.cache)
			if tc.trailer {
				w.Header().Add("Trailer", httpcache.CacheStagingHeader)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write(nil)
			if dst.calls != 0 {
				t.Fatal("flushed without body bytes")
			}
			if tc.body {
				for _, body := range []string{"first", "next"} {
					n, err := w.Write([]byte(body))
					if n != len(body) || err != nil {
						t.Fatalf("Write(%q) = %d, %v", body, n, err)
					}
				}
			}
			w.endStartup() // also releases a staged response with no body writes
			wantMarkers := 0
			if tc.status == http.StatusOK && tc.cache == "MISS" && tc.trailer {
				wantMarkers = 1
			}
			if started != wantMarkers || finished != wantMarkers {
				t.Fatalf("startup markers started=%d finished=%d want=%d", started, finished, wantMarkers)
			}
			if dst.calls != tc.want {
				t.Fatalf("flush calls %d, want %d", dst.calls, tc.want)
			}
		})
	}
}

func TestColdBodyPreservesWriteAndFlushErrors(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		writeErr, flushErr, want error
		n, calls                 int
	}{
		{"write failed", io.ErrClosedPipe, nil, io.ErrClosedPipe, 0, 0},
		{"flush failed", nil, io.ErrClosedPipe, io.ErrClosedPipe, 1, 1},
		{"flush unsupported", nil, http.ErrNotSupported, nil, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := &flushCounter{ResponseRecorder: httptest.NewRecorder(), writeErr: tc.writeErr, flushErr: tc.flushErr}
			finished := 0
			w := &coldBodyWriter{responseWriter: &responseWriter{ResponseWriter: dst}, flushBody: true, finishBody: func() { finished++ }}
			n, err := w.Write([]byte("x"))
			if finished != 1 {
				t.Fatalf("failed write/flush retained startup marker")
			}
			w.endStartup()
			if finished != 1 {
				t.Fatal("handler exit repeated marker release")
			}
			if n != tc.n || !errors.Is(err, tc.want) || dst.calls != tc.calls {
				t.Fatalf("Write = %d, %v; flush calls %d", n, err, dst.calls)
			}
		})
	}
}

type stalledFlushWriter struct {
	*httptest.ResponseRecorder
	entered, resume chan struct{}
}

func (w *stalledFlushWriter) FlushError() error {
	close(w.entered)
	<-w.resume
	return nil
}

func TestColdBodyStartupEndsAfterFlush(t *testing.T) {
	dst := &stalledFlushWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), resume: make(chan struct{})}
	finished := make(chan struct{})
	w := &coldBodyWriter{responseWriter: &responseWriter{ResponseWriter: dst}, flushBody: true, finishBody: func() { close(finished) }}
	done := make(chan error, 1)
	go func() { _, err := w.Write([]byte("d")); done <- err }()
	<-dst.entered
	select {
	case <-finished:
		t.Error("released startup marker before flush returned")
	default:
	}
	close(dst.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("completed flush retained startup marker")
	}
}
