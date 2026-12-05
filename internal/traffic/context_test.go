package traffic

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

type recordingTraffic struct {
	g         Group
	out       Outcome
	down      uint64
	up        uint64
	responses int
	attempts  int
}

func (s *recordingTraffic) RecordResponse(g Group, o Outcome, n uint64) {
	s.g, s.out, s.down = g, o, n
	s.responses++
}
func (s *recordingTraffic) RecordUpstream(g Group, n uint64) {
	s.g = g
	s.up += n
	s.attempts++
}

type countingTestWriter struct {
	*httptest.ResponseRecorder
}

func (w countingTestWriter) WriteHeader(status int) {
	if status >= 200 {
		w.ResponseRecorder.WriteHeader(status)
	}
}

func (w countingTestWriter) ReadFrom(r io.Reader) (int64, error) { return io.Copy(w.Body, r) }
func (w countingTestWriter) FlushError() error                   { return io.ErrClosedPipe }

func TestObserveFinalResponse(t *testing.T) {
	g := Group{Kind: "repository", ID: "debian"}
	for _, tc := range []struct {
		name, method string
		serve        func(context.Context, http.ResponseWriter)
		out          Outcome
		n            uint64
	}{
		{"header", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("X-Cache", "MISS")
			w.WriteHeader(200)
			w.Header().Set("X-Cache", "SKIP") // Too late to change the committed result.
			_, _ = w.Write([]byte("0123"))
		}, Miss, 4},
		{"implicit-string", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.Header().Set("X-Cache", "HIT")
			_, _ = io.WriteString(w, "123")
		}, Hit, 3},
		{"read-from", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.Header().Set("X-Cache", "SKIP")
			_, _ = w.(io.ReaderFrom).ReadFrom(strings.NewReader("12345"))
		}, Skip, 5},
		{"head", "HEAD", func(_ context.Context, w http.ResponseWriter) {
			w.Header().Set("X-Cache", "HIT")
			_, _ = w.Write([]byte("hidden by HTTP"))
		}, Hit, 0},
		{"304", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.Header().Set("X-Cache", "HIT")
			w.WriteHeader(304)
		}, Hit, 0},
		{"204", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.WriteHeader(204)
		}, Other, 0},
		{"flush", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.Header().Set("X-Cache", "MISS")
			w.(http.Flusher).Flush()
			w.Header().Set("X-Cache", "HIT")
		}, Miss, 0},
		{"flush-error", "GET", func(_ context.Context, w http.ResponseWriter) {
			w.Header().Set("X-Cache", "SKIP")
			if !errors.Is(http.NewResponseController(w).Flush(), io.ErrClosedPipe) {
				t.Fatal("FlushError was lost")
			}
		}, Skip, 0},
		{"local-bypass", "GET", func(ctx context.Context, w http.ResponseWriter) {
			MarkSkip(ctx)
			w.Header().Set("X-Cache", "HIT")
		}, Skip, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &recordingTraffic{}
			ctx, w, done := ObserveRequest(t.Context(), countingTestWriter{httptest.NewRecorder()}, tc.method, s)
			Attribute(ctx, g)
			tc.serve(ctx, w)
			done()
			if s.g != g || s.out != tc.out || s.down != tc.n || s.responses != 1 {
				t.Fatalf("response %v", s)
			}
		})
	}
	s := &recordingTraffic{}
	_, _, done := ObserveRequest(t.Context(), httptest.NewRecorder(), "GET", s)
	done()
	if s.responses != 0 {
		t.Fatal("unmatched request was recorded")
	}
}

type partialTestWriter struct{ *httptest.ResponseRecorder }

func (p partialTestWriter) Write([]byte) (int, error) { return 3, io.ErrClosedPipe }

func TestPartialWriteBeforeAbort(t *testing.T) {
	stats := &recordingTraffic{}
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Fatal("expected abort")
			}
		}()
		ctx, w, done := ObserveRequest(t.Context(), partialTestWriter{httptest.NewRecorder()}, "GET", stats)
		defer done()
		Attribute(ctx, Group{Kind: "metalink"})
		w.Header().Set("X-Cache", "HIT")
		n, err := w.Write([]byte("abcdef"))
		if n != 3 || err != io.ErrClosedPipe {
			t.Fatal(n, err)
		}
		panic(http.ErrAbortHandler)
	}()
	if stats.down != 3 || stats.out != Hit || stats.responses != 1 {
		t.Fatalf("partial response %v", stats)
	}
}

type fixtureRT func(*http.Request) (*http.Response, error)

func (f fixtureRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestUpstreamAttempts(t *testing.T) {
	g := Group{Kind: "repository", ID: "debian"}
	s := &recordingTraffic{}
	ctx, _, done := ObserveRequest(t.Context(), httptest.NewRecorder(), "GET", s)
	defer done()
	Attribute(ctx, g)
	fetch := func(ctx context.Context, body io.ReadCloser) io.ReadCloser {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, "GET", "http://origin/", nil)
		rt := UpstreamTransport{fixtureRT(func(*http.Request) (*http.Response, error) { return &http.Response{Body: body}, nil })}
		res, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.Body
	}
	body := fetch(ctx, io.NopCloser(iotest.DataErrReader(strings.NewReader("abcd"))))
	var buf [8]byte
	if n, err := body.Read(buf[:]); n != 4 || err != io.EOF {
		t.Fatal(n, err)
	}
	if s.up != 4 || s.attempts != 1 {
		t.Fatalf("EOF before Close: %v", s)
	}
	_ = body.Close()
	body = fetch(ctx, io.NopCloser(strings.NewReader("0123456789")))
	_, _ = body.Read(buf[:2])
	_ = body.Close()
	if s.g != g || s.up != 6 || s.attempts != 2 {
		t.Fatalf("partial attempt: %v", s)
	}
	if got := fetch(ctx, http.NoBody); got != http.NoBody {
		t.Fatal("NoBody sentinel was wrapped")
	}
	_ = fetch(t.Context(), io.NopCloser(strings.NewReader("background"))).Close()
	tunnel := io.NopCloser(strings.NewReader("opaque tunnel"))
	req := httptest.NewRequestWithContext(ctx, "GET", "http://origin/", nil)
	rt := UpstreamTransport{fixtureRT(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: tunnel}, nil
	})}
	res, err := rt.RoundTrip(req)
	if err != nil || res.Body != tunnel {
		t.Fatal("protocol upgrade body replaced")
	}
	_ = res.Body.Close()
	if s.attempts != 2 {
		t.Fatal("unrelated request or NoBody was counted")
	}
}
