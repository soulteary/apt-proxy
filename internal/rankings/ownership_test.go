//go:build unix

// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

type ownershipInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i ownershipInfo) Sys() any { return &i.stat }

func TestRankingsChecksEffectiveOwner(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = checkOwner(info); err != nil {
		t.Fatal(err)
	}
	stat := *info.Sys().(*syscall.Stat_t)
	stat.Uid ^= 1
	if err = checkOwner(ownershipInfo{info, stat}); err == nil {
		t.Fatal("accepted a private entry owned by another user")
	}
}

func TestRankingsRejectForeignOwnerWithPrivateModes(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing the owner of test fixtures requires root")
	}
	for _, name := range []string{"directory", lockFile, clientKeyFile} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "rankings")
			store, err := Open(false, true, dir, "peer")
			if err != nil {
				t.Fatal(err)
			}
			old := store.ClientKey()
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			path := dir
			if name != "directory" {
				path = filepath.Join(dir, name)
			}
			if err = os.Chown(path, 65534, -1); err != nil {
				if errors.Is(err, os.ErrPermission) {
					t.Skip("cannot change ownership on the test mount")
				}
				t.Fatal(err)
			}
			if name != lockFile {
				if _, err := ReadClientKey(dir); err == nil {
					t.Error("offline identification accepted a foreign identity")
				}
			}
			next, err := Open(false, true, dir, "peer")
			defer func() { _ = next.Close() }()
			if err == nil || next.Persistence() != "degraded" || next.ClientKey() == old {
				t.Fatal("reused a foreign identity", err, next.Persistence())
			}
		})
	}
}

func TestReplacedRankingDirectoryKeepsNewOwnerHistory(t *testing.T) {
	var c diskClock
	c.set(epochStart)
	dir := filepath.Join(t.TempDir(), "rankings")
	old, err := openStore(true, true, dir, "peer", c.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	old.Add(Packages, "old/package", 1)
	old.Add(Clients, clientFixture, 1)
	if err := old.checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	current := openDiskTest(t, &c, dir, "peer", true, true)
	current.Add(Packages, "new/package", 7)
	current.Add(Clients, clientFixture, 7)
	if err := current.checkpoint(); err != nil {
		t.Fatal(err)
	}
	currentKey := current.ClientKey()
	// The old process must not publish either board into the new volume.
	if err := old.checkpoint(); err == nil || old.Persistence() != "degraded" {
		t.Fatal("displaced writer still owns replacement directory")
	}
	if err := old.Close(); err == nil {
		t.Fatal("reported a successful checkpoint after directory replacement")
	}
	if err := current.Close(); err != nil {
		t.Fatal(err)
	}
	c.set(epochStart.Add(time.Hour))
	restored := openDiskTest(t, &c, dir, "peer", true, true)
	defer func() { _ = restored.Close() }()
	if restored.ClientKey() != currentKey {
		t.Fatal("replacement lost its client key")
	}
	for kind, key := range map[Kind]string{Packages: "new/package", Clients: clientFixture} {
		r := restored.Report(kind, Bytes, 24*time.Hour, 10)
		if len(r.Rows) != 1 || r.Rows[0].Key != key || r.Rows[0].Bytes.Lower != 7 || r.Rows[0].Requests.Lower != 1 {
			t.Fatal(r)
		}
	}
}

func TestReplacedLockCannotAdmitSecondWriter(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	first, err := Open(false, true, dir, "peer")
	if err != nil {
		t.Fatal(err)
	}
	originalKey := first.ClientKey()
	if err := os.Rename(filepath.Join(dir, lockFile), filepath.Join(dir, "old.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, lockFile), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := first.checkpoint(); err == nil {
		t.Fatal("displaced lock accepted")
	}
	second, err := Open(false, true, dir, "peer")
	if err == nil || second.Persistence() != "degraded" || second.ClientKey() == originalKey {
		t.Fatal("second writer admitted")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err == nil {
		t.Fatal("accepted final checkpoint with a displaced lock")
	}
	again, err := Open(false, true, dir, "peer")
	if err != nil || again.ClientKey() != originalKey {
		t.Fatal("uncontended recovery failed", err)
	}
	defer func() { _ = again.Close() }()
}
