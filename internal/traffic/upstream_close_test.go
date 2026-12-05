// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"
)

// A response body can have buffered bytes when Close interrupts a read.
type interruptedBody struct {
	reading chan struct{}
	closed  chan struct{}
	once    sync.Once
	err     error
}

func (b *interruptedBody) Read(p []byte) (int, error) {
	n := copy(p, "partial body")
	close(b.reading)
	<-b.closed
	return n, b.err
}

func (b *interruptedBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func TestUpstreamCloseDuringRead(t *testing.T) {
	for _, finalErr := range []error{io.EOF, io.ErrUnexpectedEOF} {
		t.Run(finalErr.Error(), func(t *testing.T) {
			src := &interruptedBody{reading: make(chan struct{}), closed: make(chan struct{}), err: finalErr}
			t.Cleanup(func() { _ = src.Close() })
			stats := &recordingTraffic{}
			group := Group{Kind: "repository", ID: "debian"}
			body := &upstreamBody{ReadCloser: src, recorder: stats, group: group}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			read := make(chan error, 1)
			var received [32]byte
			var n int
			go func() {
				var err error
				n, err = body.Read(received[:])
				read <- err
			}()
			select {
			case <-src.reading:
			case <-ctx.Done():
				t.Fatal("upstream read did not start")
			}
			closed := make(chan error, 1)
			go func() { closed <- body.Close() }()
			select {
			case err := <-read:
				if err != finalErr || string(received[:n]) != "partial body" {
					t.Fatalf("read %q, %v", received[:n], err)
				}
			case <-ctx.Done():
				t.Fatal("Close did not interrupt the read")
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("Close blocked after the read returned")
			}
			if stats.attempts != 1 || stats.up != uint64(n) || stats.g != group {
				t.Fatalf("recorded %d attempts and %d bytes for %+v", stats.attempts, stats.up, stats.g)
			}
		})
	}
}
