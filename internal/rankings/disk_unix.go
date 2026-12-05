//go:build unix

// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A privileged process may access a different user's 0700 directory or 0600
// key. Only the effective service account may supply the instance's identity.
func checkOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(os.Geteuid()) {
		return errors.New("ranking history must belong to the effective user")
	}
	return nil
}

func checkPrivateDirectory(info os.FileInfo) error {
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("ranking history requires a private directory")
	}
	return checkOwner(info)
}

func (d *rankingDir) openPrivateFile(name string, lock bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if lock {
		flags = unix.O_RDWR | unix.O_CREAT | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	}
	if lock {
		// A second writer must not acquire a replacement .lock in a directory
		// already owned by this version. Keep the file lock for older writers.
		if err := unix.Flock(int(d.file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return nil, err
		}
	}
	fd, err := unix.Openat(int(d.file.Fd()), name, flags, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm() != 0600) {
		err = fmt.Errorf("ranking file %q must be regular with mode 0600", info.Name())
	}
	if err == nil {
		err = checkOwner(info)
	}
	if err == nil && lock {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
