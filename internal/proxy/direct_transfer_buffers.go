package proxy

import "net/http/httputil"

const (
	directTransferSize  = 128 << 10
	directTransferSlots = 32
)

// The channel holds both unused slots and reusable network read buffers.
// A slow client can retain at most one. When all slots are in use the reverse
// proxy uses its usual read buffer; it does not wait for another transfer.
type transferBuffers chan []byte

func directTransferBuffers(enabled bool) httputil.BufferPool {
	if !enabled {
		return nil
	}
	buffers := make(transferBuffers, directTransferSlots)
	for range directTransferSlots {
		buffers <- nil
	}
	return buffers
}

func (p transferBuffers) Get() []byte {
	select {
	case b := <-p:
		if b == nil {
			b = make([]byte, directTransferSize)
		}
		return b
	default:
		return nil
	}
}

func (p transferBuffers) Put(b []byte) {
	if len(b) == directTransferSize {
		p <- b
	}
}
