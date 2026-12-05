// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"context"
	"io"
	"net/http"
	"sync"

	"github.com/felixge/httpsnoop"
)

type observationKey struct{}

type observation struct {
	recorder    Recorder
	group       Group
	bypass      bool
	packages    bool
	packagePath string
}

// Attribute attaches the group chosen by routing before any upstream work begins.
// Requests that never match an accepted route do not enter the report.
func Attribute(ctx context.Context, group Group) {
	if obs, ok := ctx.Value(observationKey{}).(*observation); ok {
		obs.group = group
	}
}

// AttributeRepository retains the accepted route for package classification.
func AttributeRepository(r *http.Request, id string) {
	if obs, ok := r.Context().Value(observationKey{}).(*observation); ok {
		obs.group = Group{Kind: "repository", ID: id}
		if obs.packages {
			obs.packagePath = r.URL.EscapedPath()
		}
	}
}

// MarkSkip identifies local paths that deliberately bypass the cache handler.
func MarkSkip(ctx context.Context) {
	if obs, ok := ctx.Value(observationKey{}).(*observation); ok {
		obs.bypass = true
	}
}

// ObserveRequest records committed response headers and application bytes. The
// returned function belongs in a defer so that a streaming abort retains its
// partial response. The upstream response body is metered separately.
func ObserveRequest(ctx context.Context, w http.ResponseWriter, method string, recorder Recorder) (context.Context, http.ResponseWriter, func()) {
	return observeRequest(ctx, w, method, recorder, nil, nil)
}

// ObserveRepositoryRequest shares the final-response counter with the rankings.
func ObserveRepositoryRequest(r *http.Request, w http.ResponseWriter, recorder Recorder, ranks *RankingObserver) (context.Context, http.ResponseWriter, func()) {
	return observeRequest(r.Context(), w, r.Method, recorder, ranks, r)
}

func observeRequest(ctx context.Context, w http.ResponseWriter, method string, recorder Recorder, ranks *RankingObserver, req *http.Request) (context.Context, http.ResponseWriter, func()) {
	obs := &observation{recorder: recorder, packages: ranks != nil && ranks.packages && method == http.MethodGet}
	outcome := Other
	var finalStatus int
	var written uint64
	commit := func(code int) {
		if code < 200 || finalStatus != 0 {
			return
		}
		finalStatus = code
		if obs.bypass {
			outcome = Skip
			return
		}
		switch w.Header().Get("X-Cache") {
		case "HIT":
			outcome = Hit
		case "MISS":
			outcome = Miss
		case "SKIP":
			outcome = Skip
		}
	}
	add := func(n int64) {
		if n > 0 && method != http.MethodHead && finalStatus != http.StatusNoContent && finalStatus != http.StatusNotModified {
			written += uint64(n)
		}
	}
	wrapped := httpsnoop.Wrap(w, httpsnoop.Hooks{
		WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
			return func(code int) {
				commit(code)
				next(code)
			}
		},
		Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
			return func(p []byte) (int, error) {
				commit(http.StatusOK)
				n, err := next(p)
				add(int64(n))
				return n, err
			}
		},
		WriteString: func(next httpsnoop.WriteStringFunc) httpsnoop.WriteStringFunc {
			return func(s string) (int, error) {
				commit(http.StatusOK)
				n, err := next(s)
				add(int64(n))
				return n, err
			}
		},
		ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
			return func(src io.Reader) (int64, error) {
				commit(http.StatusOK)
				n, err := next(src)
				add(n)
				return n, err
			}
		},
		Flush: func(next httpsnoop.FlushFunc) httpsnoop.FlushFunc {
			return func() {
				commit(http.StatusOK)
				next()
			}
		},
		FlushError: func(next httpsnoop.FlushErrorFunc) httpsnoop.FlushErrorFunc {
			return func() error {
				commit(http.StatusOK)
				return next()
			}
		},
	})
	return context.WithValue(ctx, observationKey{}, obs), wrapped, func() {
		if obs.group.Kind != "" {
			// A bodyless handler may return without an explicit WriteHeader.
			// An interrupted request can also return before producing any headers.
			if finalStatus == 0 && ctx.Err() == nil {
				commit(http.StatusOK)
			}
			if recorder != nil {
				recorder.RecordResponse(obs.group, outcome, written)
			}
			if ranks != nil {
				ranks.record(req, obs, outcome, finalStatus, written)
			}
		}
	}
}

// UpstreamTransport counts response bodies at each network attempt, before
// retries, metadata verification, buffering or cache replays.
type UpstreamTransport struct{ http.RoundTripper }

func (t UpstreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.RoundTripper.RoundTrip(req)
	// A 101 response hands a bidirectional connection to ReverseProxy.
	// Its tunneled stream is outside HTTP response-body accounting.
	if err != nil || res == nil || res.Body == nil || res.Body == http.NoBody || res.StatusCode == http.StatusSwitchingProtocols {
		return res, err
	}
	if obs, ok := req.Context().Value(observationKey{}).(*observation); ok && obs.recorder != nil && obs.group.Kind != "" {
		res.Body = &upstreamBody{ReadCloser: res.Body, recorder: obs.recorder, group: obs.group}
	}
	return res, err
}

type upstreamBody struct {
	io.ReadCloser
	mu       sync.Mutex
	recorder Recorder
	group    Group
	n        uint64
}

func (b *upstreamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.ReadCloser.Read(p)
	if n > 0 { // A final Read can return both data and EOF.
		b.n += uint64(n)
	}
	if err == io.EOF {
		b.finish()
	}
	return n, err
}

func (b *upstreamBody) Close() error {
	// Close must be able to interrupt a Read blocked on the network.
	err := b.ReadCloser.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finish()
	return err
}

func (b *upstreamBody) finish() {
	if b.recorder != nil {
		b.recorder.RecordUpstream(b.group, b.n)
		b.recorder = nil
	}
}
