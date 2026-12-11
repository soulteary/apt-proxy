package sharedcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

// StageByHash accounts for the verified upstream copy held until response close.
const StageByHash httpcache.StageKind = "shared-byhash"

type verifiedTransport struct {
	next            http.RoundTripper
	policy          *Policy
	tempDir         string
	budget          httpcache.StagingBudget
	stages          *DirectStages
	deferFixedClose bool
}

func (p *Policy) WrapTransport(next http.RoundTripper, tempDir string) http.RoundTripper {
	return p.WrapTransportWithBudget(next, tempDir, nil)
}

// WrapTransportWithBudget charges the verified by-hash temporary copy until
// its response body closes, including time spent waiting for cache publication.
func (p *Policy) WrapTransportWithBudget(next http.RoundTripper, tempDir string, budget httpcache.StagingBudget) http.RoundTripper {
	return p.WrapTransportWithDirectStage(next, tempDir, budget, nil, false)
}

// WrapTransportWithDirectStage enables reuse of verified files when the
// handler and transport share this budget and spool directory.
func (p *Policy) WrapTransportWithDirectStage(next http.RoundTripper, tempDir string, budget httpcache.StagingBudget, stages *DirectStages, deferFixedClose bool) http.RoundTripper {
	if p == nil && !deferFixedClose {
		return next
	}
	return &verifiedTransport{next: next, policy: p, tempDir: tempDir, budget: budget, stages: stages, deferFixedClose: deferFixedClose}
}

type verifiedBody struct {
	*os.File
	lease httpcache.StagingLease
	once  sync.Once
	err   error
}

func (b *verifiedBody) Close() error {
	b.once.Do(func() {
		b.err = b.File.Close()
		if b.lease != nil {
			b.lease.Close()
		}
	})
	return b.err
}

type chargedWriter struct {
	ctx   context.Context
	f     *os.File
	lease httpcache.StagingLease
}

func (w *chargedWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.lease != nil {
		if err := w.lease.Reserve(int64(len(p))); err != nil {
			return 0, errors.Join(httpcache.ErrStagingBudgetExceeded, err)
		}
	}
	n, err := w.f.Write(p)
	if w.lease != nil && n < len(p) {
		w.lease.Release(int64(len(p) - n))
	}
	return n, err
}

// NewVerificationStage requests a publishable file only for a single complete
// GET representation. The cache handler supplies its capability on cold misses.
func (s *DirectStages) NewVerificationStage(req *http.Request, res *http.Response, dir string, kind httpcache.StageKind) (*httpcache.DirectStage, error) {
	if s == nil || req.Method != http.MethodGet || res.StatusCode != http.StatusOK ||
		len(res.Header.Values("Vary")) != 0 || res.Header.Get("Content-Range") != "" {
		return nil, httpcache.ErrDirectStageUnavailable
	}
	return httpcache.NewResponseStage(req.Context(), dir, kind)
}

// UseVerifiedBody installs a delivery reader independent of asynchronous cache
// publication. It takes ownership of the sealed file even when the offer fails.
func UseVerifiedBody(ctx context.Context, res *http.Response, body *httpcache.SealedBody) error {
	reader, err := body.OpenReader()
	if err != nil {
		return errors.Join(err, body.Close())
	}
	return installStageReader(res, reader, body, httpcache.OfferResponseStage(ctx, res, body))
}

// UsePendingBody exposes a completed download for delivery. Only the handler
// can promote it for publication after verifying the file and final response.
func (s *DirectStages) UsePendingBody(ctx context.Context, res *http.Response, body *httpcache.PendingBody) error {
	reader, err := body.OpenReaderWithBufferPool(s.BufferPool())
	if err != nil {
		return errors.Join(err, body.Close())
	}
	return installStageReader(res, reader, body, httpcache.OfferPendingResponseStage(ctx, res, body))
}

func installStageReader(res *http.Response, reader io.ReadCloser, body io.Closer, offered bool) error {
	if !offered {
		if err := body.Close(); err != nil {
			return errors.Join(err, reader.Close())
		}
	}
	res.Body = reader
	return nil
}

func (t *verifiedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _, digest, shared := t.policy.content(req)
	if !shared {
		res, err := t.next.RoundTrip(req)
		// Observe the original representation before the unknown-length
		// spool can supply a length. Shared by-hash never takes this arm.
		if t.deferFixedClose && err == nil && res != nil && res.ContentLength > 0 {
			httpcache.OfferFixedLengthResponse(req.Context(), res)
		}
		return res, err
	}
	out := req.Clone(req.Context())
	if req.Method == http.MethodGet {
		out.Header.Set("Accept-Encoding", "identity")
	}
	res, err := t.next.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	// HTTP 304 is protocol-bodyless and only freshens an existing verified
	// generation. Trusted transport wrappers may replace http.NoBody with an
	// owned closer; concrete Body identity cannot determine this status's
	// semantics. Content-Length may still describe the 200 representation.
	if res.StatusCode == http.StatusNotModified {
		return res, nil
	}
	if res.StatusCode != http.StatusOK {
		// Errors, redirects and partial representations do not establish the
		// content digest. Keep their status/body, but prevent one mirror from
		// publishing them under a shared immutable key, even with upstream
		// freshness directives or repository-policy negative caching.
		if res.Header == nil {
			res.Header = make(http.Header)
		}
		res.Header.Set("Cache-Control", "no-store")
		return res, nil
	}
	if req.Method != http.MethodGet {
		return res, nil
	}
	fail := func(err error) (*http.Response, error) { _ = res.Body.Close(); return nil, err }
	limit := t.policy.maxBytes
	if owner, ok := t.budget.(interface{ MaxObjectBytes() int64 }); ok {
		if objectLimit := owner.MaxObjectBytes(); objectLimit > 0 && objectLimit < limit {
			limit = objectLimit
		}
	}
	if res.ContentLength > limit || (res.Header.Get("Content-Encoding") != "" && res.Header.Get("Content-Encoding") != "identity") {
		return fail(fmt.Errorf("shared by-hash representation exceeds limits or changes encoding"))
	}
	stage, err := t.stages.NewVerificationStage(req, res, t.tempDir, StageByHash)
	if err == nil {
		defer func() { _ = stage.Close() }()
		n, err := t.stages.Copy(stage, io.LimitReader(res.Body, limit+1))
		var body *httpcache.SealedBody
		if err == nil {
			body, err = stage.Seal()
		}
		closeErr := res.Body.Close()
		if err != nil || closeErr != nil {
			if body != nil {
				closeErr = errors.Join(closeErr, body.Close())
			}
			return nil, errors.Join(err, closeErr)
		}
		sum := body.SHA256()
		if err := verifyByHash(n, limit, res.ContentLength, sum[:], digest); err != nil {
			return nil, errors.Join(err, body.Close())
		}
		if err := UseVerifiedBody(req.Context(), res, body); err != nil {
			return nil, err
		}
		res.ContentLength = n
		return res, nil
	}
	if !errors.Is(err, httpcache.ErrDirectStageUnavailable) {
		return fail(err)
	}
	var lease httpcache.StagingLease
	if t.budget != nil {
		lease, err = t.budget.NewLease(req.Context(), StageByHash)
		if err != nil || lease == nil {
			if lease != nil {
				lease.Close()
			}
			return fail(errors.Join(httpcache.ErrStagingBudgetExceeded, err))
		}
	}
	f, err := os.CreateTemp(t.tempDir, "apt-byhash-*")
	if err != nil {
		if lease != nil {
			lease.Close()
		}
		return fail(err)
	}
	b := &verifiedBody{File: f, lease: lease}
	if err = os.Remove(f.Name()); err != nil { // #nosec G703 -- unlink the file just created by os.CreateTemp.
		_ = b.Close()
		return fail(err)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(&chargedWriter{ctx: req.Context(), f: f, lease: lease}, h), io.LimitReader(res.Body, limit+1))
	_ = res.Body.Close()
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := verifyByHash(n, limit, res.ContentLength, h.Sum(nil), digest); err != nil {
		_ = b.Close()
		return nil, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		_ = b.Close()
		return nil, err
	}
	res.Body = b
	res.ContentLength = n
	return res, nil
}

func verifyByHash(n, limit, declared int64, sum []byte, expected string) error {
	if n > limit || (declared >= 0 && declared != n) || hex.EncodeToString(sum) != expected {
		return errors.New("shared by-hash body failed complete SHA256 verification")
	}
	return nil
}
