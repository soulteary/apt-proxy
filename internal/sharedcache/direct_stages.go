package sharedcache

import (
	"io"
	"net/http/httputil"
)

const (
	directTransferSize  = 128 << 10
	directTransferSlots = 32
)

// DirectStages shares a bounded pool of network read buffers between the
// verification spool, reverse proxy and deferred file verification. An empty
// pool uses the standard copy buffer for network transfers. The file verifier
// reads directly into the caller's buffer if it cannot borrow a slot.
type DirectStages struct {
	buffers chan []byte
}

func NewDirectStages() *DirectStages {
	buffers := make(chan []byte, directTransferSlots)
	for range cap(buffers) {
		buffers <- nil
	}
	return &DirectStages{buffers: buffers}
}

// BufferPool returns a nil interface when the optimization is disabled.
func (s *DirectStages) BufferPool() httputil.BufferPool {
	if s == nil {
		return nil
	}
	return s
}

func (s *DirectStages) Get() []byte {
	select {
	case b := <-s.buffers:
		if b == nil {
			b = make([]byte, directTransferSize)
		}
		return b
	default:
		return nil
	}
}

func (s *DirectStages) Put(b []byte) {
	if len(b) == directTransferSize {
		s.buffers <- b
	}
}

// Copy writes each successful mirror read immediately, including a short
// read accompanied by an error. A slow mirror cannot delay admission for
// bytes it has already delivered while the proxy waits for a full buffer.
func (s *DirectStages) Copy(dst io.Writer, src io.Reader) (int64, error) {
	b := s.Get()
	defer s.Put(b)
	return io.CopyBuffer(dst, src, b)
}
