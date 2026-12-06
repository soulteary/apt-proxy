package sharedcache

import "testing"

func TestDirectTransferBufferLimit(t *testing.T) {
	var off *DirectStages
	if off.BufferPool() != nil {
		t.Fatal("disabled option installed a buffer pool")
	}
	pool := NewDirectStages().BufferPool()
	held := make([][]byte, directTransferSlots)
	for i := range held {
		held[i] = pool.Get()
		if len(held[i]) != directTransferSize {
			t.Fatalf("buffer %d has length %d", i, len(held[i]))
		}
	}
	if pool.Get() != nil {
		t.Fatal("exhausted pool allocated another buffer")
	}
	pool.Put(nil)
	pool.Put(held[0])
	b := pool.Get()
	if len(b) == 0 || &b[0] != &held[0][0] {
		t.Fatal("returned buffer was not reused")
	}
}
