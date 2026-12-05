//go:build unix

// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ClearClients uses the actual wall clock. Keep the simulated process
// timeline in its current retention window, with complete hours to inspect.
var cutStart = time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)

type cutFixture struct {
	dir   string
	clock *diskClock
	key   [32]byte
	files [2][]byte
	redo  []byte
}

func newCutFixture(t *testing.T) cutFixture {
	t.Helper()
	c := new(diskClock)
	c.set(cutStart)
	f := cutFixture{dir: filepath.Join(t.TempDir(), "rankings"), clock: c}
	s := openDiskTest(t, c, f.dir, "peer", true, true)
	f.key = s.ClientKey()
	s.Add(Packages, "repo/pkg", 10)
	s.Add(Clients, clientFixture, 10)
	c.set(cutStart.Add(10 * time.Minute))
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	// The process has a newer consistent cut ready to persist.
	s.Add(Packages, "repo/pkg", 20)
	s.Add(Clients, clientFixture, 20)
	c.set(cutStart.Add(20 * time.Minute))
	h, saved := s.snapshotHours(cutStart.Unix())
	for i, k := range [...]Kind{Packages, Clients} {
		var epoch [16]byte
		if k == Clients {
			epoch = s.disk.epoch
		}
		b, err := encodeHour(k, h[k][0], saved, epoch)
		if err != nil {
			t.Fatal(err)
		}
		f.files[i] = b
	}
	f.redo = encodeRedo(s.disk.epoch, f.files)
	// Simulate process exit without its graceful final checkpoint.
	s.disk.once.Do(func() {
		close(s.disk.stop)
		<-s.disk.done
		s.disk.closeErr = errors.Join(s.disk.lock.Close(), s.disk.folder.close())
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f cutFixture) put(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func (f cutFixture) verify(t *testing.T, s *Store, kind Kind, count, weight uint64) {
	t.Helper()
	r := s.Report(kind, Bytes, 24*time.Hour, 10)
	if count == 0 && len(r.Rows) == 0 {
		return
	}
	if len(r.Rows) != 1 || r.Rows[0].Requests != (Bounds{count, count}) || r.Rows[0].Bytes != (Bounds{weight, weight}) {
		t.Fatalf("%s: %+v", kind, r)
	}
}

func TestPairedCheckpointCrashBoundaries(t *testing.T) {
	for _, phase := range []string{"prepared", "committed", "packages installed", "both installed"} {
		t.Run(phase, func(t *testing.T) {
			f := newCutFixture(t)
			n, weight := uint64(2), uint64(30)
			at := cutStart.Unix()
			if phase == "prepared" {
				f.put(t, tempPrefix+"not-published", f.redo)
				n, weight = 1, 10
			} else {
				f.put(t, redoName(at), f.redo)
				if phase == "packages installed" || phase == "both installed" {
					f.put(t, hourName(Packages, at), f.files[0])
				}
				if phase == "both installed" {
					f.put(t, hourName(Clients, at), f.files[1])
				}
			}
			f.clock.set(cutStart.Add(time.Hour))
			for range 2 {
				s := openDiskTest(t, f.clock, f.dir, "peer", true, true)
				f.verify(t, s, Packages, n, weight)
				f.verify(t, s, Clients, n, weight)
				if s.ClientKey() != f.key {
					t.Fatal("recovery changed client identity")
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{redoName(at), tempPrefix + "not-published"} {
				if _, err := os.Stat(filepath.Join(f.dir, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("left %s: %v", name, err)
				}
			}
		})
	}
}

func TestPendingCutBeforeClientEpochChange(t *testing.T) {
	for _, op := range []string{"clear", "memory", "new policy"} {
		t.Run(op, func(t *testing.T) {
			f := newCutFixture(t)
			f.put(t, redoName(cutStart.Unix()), f.redo)
			f.clock.set(cutStart.Add(time.Hour))
			policy := "peer"
			switch op {
			case "clear":
				if err := ClearClients(f.dir); err != nil {
					t.Fatal(err)
				}
			case "memory":
				m, err := openMemory(true, true, f.dir, f.clock.now)
				if err != nil {
					t.Fatal(err)
				}
				if err = m.Close(); err != nil {
					t.Fatal(err)
				}
			case "new policy":
				policy = "other"
			}
			for range 2 {
				s := openDiskTest(t, f.clock, f.dir, policy, true, true)
				f.verify(t, s, Packages, 2, 30)
				f.verify(t, s, Clients, 0, 0)
				if s.ClientKey() == f.key {
					t.Fatal("old key survived epoch change")
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPairedCheckpointQuotaReservesRecoverySpace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(cutStart)
	s := openDiskTest(t, &c, dir, "peer", true, true)
	s.Add(Packages, "repo/pkg", 10)
	s.Add(Clients, clientFixture, 10)
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	at := cutStart.Unix()
	read := func(k Kind) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, hourName(k, at)))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	oldPkg, oldClients := read(Packages), read(Clients)
	s.Add(Packages, "repo/pkg", 20)
	s.Add(Clients, clientFixture, 20)
	used, err := s.disk.folder.bytes()
	if err != nil {
		t.Fatal(err)
	}
	// Both cuts have the same encoded lengths. One byte below the budget must
	// reject the commit before publishing the redo record or any final shard.
	peak := int64(redoHeaderSize + len(oldPkg) + len(oldClients) + max(len(oldPkg), len(oldClients)))
	reserve := filepath.Join(dir, "reserved")
	if err := os.WriteFile(reserve, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(reserve, diskLimit-used-peak+1); err != nil {
		t.Fatal(err)
	}
	if err := s.checkpoint(); err == nil {
		t.Fatal("committed without recovery space")
	}
	if !bytes.Equal(oldPkg, read(Packages)) || !bytes.Equal(oldClients, read(Clients)) {
		t.Fatal("rejected cut replaced a final file")
	}
	if _, err := os.Stat(filepath.Join(dir, redoName(at))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("quota rejection left a redo marker")
	}
	if err := os.Truncate(reserve, diskLimit-used-peak); err != nil {
		t.Fatal(err)
	}
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reserve); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(oldPkg, read(Packages)) || bytes.Equal(oldClients, read(Clients)) {
		t.Fatal("retry lost updates")
	}
}

func TestUnknownOrDamagedPendingCutIsPreserved(t *testing.T) {
	for _, bad := range []string{"future", "bad checksum", "mixed time", "wrong epoch"} {
		t.Run(bad, func(t *testing.T) {
			f := newCutFixture(t)
			switch bad {
			case "future":
				copy(f.redo[:4], "ARP2")
			case "bad checksum":
				f.redo[len(f.redo)-1] ^= 1
			case "wrong epoch":
				f.redo[4] ^= 1
			case "mixed time":
				at := cutStart.Unix()
				h, saved, err := decodeHour(f.files[0], Packages, at, [16]byte{})
				if err != nil {
					t.Fatal(err)
				}
				f.files[0], err = encodeHour(Packages, h, saved.Add(time.Second), [16]byte{})
				if err != nil {
					t.Fatal(err)
				}
				var epoch [16]byte
				copy(epoch[:], f.redo[4:redoHeaderSize-4])
				f.redo = encodeRedo(epoch, f.files)
			}
			name := redoName(cutStart.Unix())
			f.put(t, name, f.redo)
			s, err := openStore(true, true, f.dir, "peer", f.clock.now)
			if err == nil || s.Persistence() != "degraded" {
				t.Fatal("accepted damaged pending cut", err)
			}
			_ = s.Close()
			if err = ClearClients(f.dir); err == nil {
				t.Fatal("reported successful clear with unresolved client history")
			}
			data, err := os.ReadFile(filepath.Join(f.dir, name))
			if err != nil || !bytes.Equal(data, f.redo) {
				t.Fatal("destroyed pending cut")
			}
		})
	}
}

func TestPendingCutDoesNotRollBackInstalledHistory(t *testing.T) {
	for _, state := range []string{"both newer", "only packages newer", "future cut", "new epoch"} {
		t.Run(state, func(t *testing.T) {
			f := newCutFixture(t)
			at := cutStart.Unix()
			if state == "both newer" || state == "only packages newer" {
				cut, err := decodeRedo(f.redo, at)
				if err != nil {
					t.Fatal(err)
				}
				for i, k := range [...]Kind{Packages, Clients} {
					if state == "only packages newer" && k == Clients {
						continue
					}
					h := cut.hours[i]
					h.Covered = 30 * time.Minute
					h.Requests.Entries[0].Count = 3
					h.Requests.Total = 3
					h.Bytes.Entries[0].Count = 41
					h.Bytes.Total = 41
					var epoch [16]byte
					if k == Clients {
						epoch = cut.epoch
					}
					b, err := encodeHour(k, h, cutStart.Add(30*time.Minute), epoch)
					if err != nil {
						t.Fatal(err)
					}
					f.put(t, hourName(k, at), b)
				}
			}
			if state == "new epoch" {
				if err := ClearClients(f.dir); err != nil {
					t.Fatal(err)
				}
				f.clock.set(cutStart.Add(15 * time.Minute))
				s := openDiskTest(t, f.clock, f.dir, "peer", true, true)
				if s.ClientKey() == f.key {
					t.Fatal("test did not start a new epoch")
				}
				s.Add(Clients, clientFixture, 7)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if state == "future cut" {
				f.clock.set(cutStart.Add(15 * time.Minute))
			} else {
				f.clock.set(cutStart.Add(time.Hour))
			}
			read := func(k Kind) []byte {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(f.dir, hourName(k, at)))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			beforePkg, beforeCl := read(Packages), read(Clients)
			f.put(t, redoName(at), f.redo)
			s, err := openStore(true, true, f.dir, "peer", f.clock.now)
			defer func() { _ = s.Close() }()
			switch state {
			case "only packages newer", "future cut":
				if err == nil || s.Persistence() != "degraded" || !bytes.Equal(read(Packages), beforePkg) || !bytes.Equal(read(Clients), beforeCl) {
					t.Fatal("replayed indeterminate or future cut", err)
				}
				if _, err := os.Stat(filepath.Join(f.dir, redoName(at))); err != nil {
					t.Fatal("discarded unresolved cut")
				}
			case "both newer":
				if err != nil {
					t.Fatal(err)
				}
				f.verify(t, s, Packages, 3, 41)
				f.verify(t, s, Clients, 3, 41)
			case "new epoch":
				if err != nil {
					t.Fatal(err)
				}
				f.verify(t, s, Packages, 2, 30)
				f.verify(t, s, Clients, 1, 7)
			}
		})
	}
}

func TestClearUnderRecoveryPressure(t *testing.T) {
	f := newCutFixture(t)
	at := cutStart.Unix()
	f.put(t, redoName(at), f.redo)
	reserve := filepath.Join(f.dir, "reserved")
	if err := os.WriteFile(reserve, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(reserve, diskLimit); err != nil {
		t.Fatal(err)
	}
	if err := ClearClients(f.dir); err == nil {
		t.Fatal("reported erasure before finishing the pending cut")
	}
	if k, err := ReadClientKey(f.dir); err != nil || k != f.key {
		t.Fatal("changed identity after failed erasure", err)
	}
	if err := os.Remove(reserve); err != nil {
		t.Fatal(err)
	}
	if err := ClearClients(f.dir); err != nil {
		t.Fatal(err)
	}
	f.clock.set(cutStart.Add(time.Hour))
	for range 2 {
		s := openDiskTest(t, f.clock, f.dir, "peer", true, true)
		f.verify(t, s, Clients, 0, 0)
		f.verify(t, s, Packages, 2, 30)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExpiredUnreadablePendingCutDoesNotBlockRecovery(t *testing.T) {
	f := newCutFixture(t)
	now := cutStart.Add(time.Hour)
	// Neither a damaged record nor an unknown former layout can extend the
	// retention of an hour identified by its canonical filename.
	old := now.Truncate(time.Hour).Add(-retention - time.Hour).Unix()
	paths := []string{redoName(old), redoName(old - hourSeconds)}
	f.put(t, paths[0], []byte("damaged"))
	f.put(t, paths[1], []byte("ARP2"))
	f.put(t, redoName(cutStart.Unix()), f.redo)
	f.clock.set(now)
	s := openDiskTest(t, f.clock, f.dir, "peer", true, true)
	f.verify(t, s, Packages, 2, 30)
	f.verify(t, s, Clients, 2, 30)
	for _, name := range paths {
		if _, err := os.Stat(filepath.Join(f.dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retained expired %s, %v", name, err)
		}
	}
}
