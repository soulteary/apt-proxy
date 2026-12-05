// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"errors"
	"io/fs"
	"os"
)

// Keep operations relative to the original directory even if an operator
// moves it or mounts a different volume at its configured path.
type rankingDir struct {
	root *os.Root
	file *os.File
}

func openRankingDir(path string) (*rankingDir, error) {
	// Reject non-directories before opening them (a FIFO can block on open).
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := checkPrivateDirectory(info); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	f, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	d := &rankingDir{root, f}
	if err := d.checkPath(); err != nil {
		_ = d.close()
		return nil, err
	}
	return d, nil
}

func (d *rankingDir) checkPath() error {
	held, err := d.file.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(d.root.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(held, current) {
		return errors.New("ranking directory was replaced")
	}
	return checkPrivateDirectory(held)
}

func (d *rankingDir) entries() ([]os.DirEntry, error) { return fs.ReadDir(d.root.FS(), ".") }
func (d *rankingDir) close() error                    { return errors.Join(d.file.Close(), d.root.Close()) }
