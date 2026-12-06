// Copyright 2022 Su Yang
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"sync"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
	logger "github.com/soulteary/logger-kit/v3"

	"github.com/soulteary/apt-proxy/internal/resource"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
)

// abortSafeHandler runs the reverse proxy inside the cache's worker goroutine,
// which has no net/http panic recovery above it: a panic escaping here would
// end the process.
//
// ReverseProxy panics with http.ErrAbortHandler when copying the response
// fails. That signal is absorbed so the cache can close its stream and finish
// the miss flight; the cache's length check rejects the incomplete object and
// abortTrackingBody tells the client's goroutine about a truncated upstream.
//
// Any other panic is a defect. It is logged with its stack and fails this
// request only: 502 when no response has started, an aborted connection
// otherwise.
type abortSafeHandler struct{ handler http.Handler }

func (h *abortSafeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tracked := &startedWriter{ResponseWriter: w}
	defer func() {
		recovered := recover()
		if recovered == nil || recovered == http.ErrAbortHandler {
			return
		}
		logger.Default().Error().
			Str("panic", fmt.Sprint(recovered)).
			Str("stack", string(debug.Stack())).
			Msg("upstream handler panicked")
		if tracked.started {
			markUpstreamAborted(r.Context())
			return
		}
		tracked.WriteHeader(http.StatusBadGateway)
	}()
	h.handler.ServeHTTP(tracked, r)
}

// startedWriter records whether a response has begun. It is used by a single
// goroutine.
type startedWriter struct {
	http.ResponseWriter
	started bool
}

func (w *startedWriter) WriteHeader(status int) {
	w.started = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *startedWriter) Write(p []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the wrapped writer.
func (w *startedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// completeUnknownBodyTransport verifies unknown-length bodies before exposing
// their headers to the cache. A clean EOF is the only completeness signal for
// chunked/decompressed responses; spooling keeps memory bounded and makes that
// signal observable before any partial object can be cached.
type completeUnknownBodyTransport struct {
	http.RoundTripper
	tempDir     string
	maxBytes    int64
	timeout     time.Duration
	budget      *spoolBudget
	resources   *resource.Manager
	stages      *sharedcache.DirectStages
	deferSHA256 bool
	initOnce    sync.Once
}

func (t *completeUnknownBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.initOnce.Do(func() {
		if t.maxBytes == 0 {
			t.maxBytes = DefaultMaxSpoolBytes
		}
		if t.timeout == 0 {
			t.timeout = DefaultDownloadTimeout
		}
		if t.budget == nil {
			t.budget = &spoolBudget{limit: DefaultTotalSpoolBytes}
		}
	})
	var admission *resource.DownloadLease
	if t.resources != nil {
		var err error
		admission, err = t.resources.AcquireRepositoryDownload(r.Context())
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), t.timeout)
	if t.resources.BatchesDiskProbes() {
		ctx = context.WithValue(ctx, firstMirrorBodyKey{}, admission)
	}
	if admission != nil {
		context.AfterFunc(ctx, admission.Close)
	}
	downloadReq := r.WithContext(ctx)
	res, err := t.RoundTripper.RoundTrip(downloadReq)
	if err != nil {
		cancel()
		admission.Close()
		return nil, err
	}
	if res.StatusCode == http.StatusSwitchingProtocols {
		admission.FirstBodyReceived()
		if body, ok := res.Body.(io.ReadWriteCloser); ok {
			upgrade := &timeoutUpgradeBody{ReadWriteCloser: body, cancel: cancel, release: admission.Close}
			// The HTTP transport transfers connection ownership after 101 and no
			// longer interrupts reads when the request context expires.
			upgrade.stop = context.AfterFunc(ctx, func() { _ = upgrade.closeBody() })
			if halfCloser, ok := body.(interface{ CloseWrite() error }); ok {
				res.Body = &timeoutUpgradeHalfCloser{timeoutUpgradeBody: upgrade, closeWriter: halfCloser}
			} else {
				res.Body = upgrade
			}
		} else {
			cancel()
			admission.Close()
		}
		return res, nil
	}
	if r.Method == http.MethodHead || res.StatusCode < 200 || res.StatusCode == 204 || res.StatusCode == 304 || res.Body == nil || res.Body == http.NoBody {
		cancel()
		admission.Close()
		return res, nil
	}
	res.Body = &timeoutBody{ReadCloser: res.Body, ctx: ctx, cancel: cancel}
	if t.resources != nil {
		res.Body = &admittedDownloadBody{ReadCloser: res.Body, lease: admission, max: t.resources.MaxObjectBytes()}
		if err := t.resources.CheckObjectSize(res.ContentLength); err != nil {
			_ = res.Body.Close()
			return nil, err
		}
	}
	if res.ContentLength >= 0 {
		return res, nil
	}
	defer cancel()
	stage, err := t.stages.NewVerificationStage(downloadReq, res, t.tempDir, resource.StageUnknownSpool)
	var size int64
	switch {
	case err == nil:
		size, err = t.spoolDirect(ctx, res, stage)
	case errors.Is(err, httpcache.ErrDirectStageUnavailable):
		size, err = t.spoolAnonymous(ctx, res)
	default:
		_ = res.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	res.ContentLength = size
	res.TransferEncoding = nil
	if res.Header == nil {
		res.Header = make(http.Header)
	}
	// EOF has populated trailer values. Promote them before switching to
	// fixed-length framing, which cannot serialize HTTP/1 trailing fields.
	for name, values := range res.Trailer {
		for _, value := range values {
			res.Header.Add(name, value)
		}
	}
	res.Trailer = nil
	res.Header.Del("Trailer")
	res.Header.Set("Content-Length", fmt.Sprint(size))
	return res, nil
}

func (t *completeUnknownBodyTransport) spoolDirect(ctx context.Context, res *http.Response, stage *httpcache.DirectStage) (int64, error) {
	if t.deferSHA256 {
		deferred, err := stage.DeferSHA256()
		if err == nil {
			return spoolUnknownStage(ctx, t, res, deferred, t.stages.UsePendingBody)
		}
		if !errors.Is(err, httpcache.ErrDirectStageUnavailable) {
			return 0, errors.Join(err, res.Body.Close(), stage.Close())
		}
	}
	return spoolUnknownStage(ctx, t, res, stage, sharedcache.UseVerifiedBody)
}

func spoolUnknownStage[B io.Closer](ctx context.Context, t *completeUnknownBodyTransport, res *http.Response, stage interface {
	io.WriteCloser
	Seal() (B, error)
}, install func(context.Context, *http.Response, B) error) (int64, error) {
	defer func() { _ = stage.Close() }()
	// The stage charges the global file budget. This writer also enforces
	// the existing per-download and aggregate unknown-length spool limits.
	writer := &budgetWriter{writer: stage, budget: t.budget, max: t.maxBytes}
	size, err := t.stages.Copy(writer, res.Body)
	var body B
	var sealed bool
	if err == nil {
		// Closing the upstream body cancels its download context.
		body, err = stage.Seal()
		sealed = err == nil
	}
	closeErr := res.Body.Close()
	if err != nil || closeErr != nil {
		writer.release()
		if sealed {
			closeErr = errors.Join(closeErr, body.Close())
		}
		return 0, fmt.Errorf("incomplete unknown-length download: %w", errors.Join(err, closeErr))
	}
	if err := install(ctx, res, body); err != nil {
		writer.release()
		return 0, err
	}
	res.Body = &verifiedDownload{ReadCloser: res.Body, release: writer.release}
	return size, nil
}

func (t *completeUnknownBodyTransport) spoolAnonymous(ctx context.Context, res *http.Response) (int64, error) {
	file, err := os.CreateTemp(t.tempDir, "apt-proxy-download-*.tmp")
	if err != nil {
		_ = res.Body.Close()
		return 0, fmt.Errorf("prepare unknown-length download: %w", err)
	}
	path := file.Name()
	// Linux and macOS keep an unlinked file readable through its open descriptor.
	// Remove the name before writing any body bytes, so process exit (including
	// SIGKILL) reclaims the spool without depending on application cleanup. Do not
	// sweep a shared directory: another proxy may have an active download there.
	if err := os.Remove(path); err != nil { // #nosec G703 -- unlink the file just created by os.CreateTemp.
		_ = file.Close()
		_ = res.Body.Close()
		return 0, fmt.Errorf("unlink unknown-length download: %w", err)
	}
	writer := &budgetWriter{writer: file, budget: t.budget, max: t.maxBytes}
	if t.resources != nil {
		writer.lease, err = t.resources.NewLease(ctx, resource.StageUnknownSpool)
		if err != nil {
			_ = file.Close()
			_ = res.Body.Close()
			return 0, err
		}
	}
	size, copyErr := io.Copy(writer, res.Body)
	closeErr := res.Body.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil {
		_, copyErr = file.Seek(0, io.SeekStart)
	}
	if copyErr != nil {
		spool := &downloadFile{File: file, path: path, unlinked: true, release: writer.release}
		cleanupErr := spool.Close()
		return 0, fmt.Errorf("incomplete unknown-length download: %w", errors.Join(copyErr, cleanupErr))
	}
	res.Body = &downloadFile{File: file, path: path, unlinked: true, release: writer.release}
	return size, nil
}

type downloadFile struct {
	*os.File
	path      string
	unlinked  bool
	release   func()
	closeOnce sync.Once
	closeErr  error
	cleanupMu sync.Mutex
}

func (f *downloadFile) Close() error {
	f.cleanupMu.Lock()
	defer f.cleanupMu.Unlock()
	f.closeOnce.Do(func() { f.closeErr = f.File.Close() })
	var removeErr error
	if !f.unlinked {
		removeErr = os.Remove(f.path)
	}
	if os.IsNotExist(removeErr) {
		removeErr = nil
	}
	// Failed deletion still consumes disk: keep it charged, allowing a later
	// Close to retry removal without closing the file descriptor again.
	if removeErr == nil && f.release != nil {
		f.release()
	}
	return errors.Join(f.closeErr, removeErr)
}
