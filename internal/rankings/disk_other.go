//go:build !unix

// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"errors"
	"os"
)

func checkPrivateDirectory(os.FileInfo) error { return errors.ErrUnsupported }

func (d *rankingDir) openPrivateFile(string, bool) (*os.File, error) {
	return nil, errors.New("disk rankings require private files and a local advisory lock")
}
