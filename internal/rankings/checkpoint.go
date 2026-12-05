// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// The two final files keep their existing format. Until both have been synced,
// this redo record contains the absolute values needed to finish either write.
const (
	redoMagic      = "ARP1"
	redoPrefix     = ".pending-hour-"
	redoHeaderSize = len(redoMagic) + 16 + 4 // client epoch, then package file size
)

func redoName(at int64) string { return redoPrefix + strconv.FormatInt(at, 10) + ".bin" }

func (d *diskStore) writeHours(hours map[Kind][]hourSnapshot, saved time.Time, used *int64) error {
	boards := [2][]hourSnapshot{hours[Packages], hours[Clients]}
	for len(boards[0])+len(boards[1]) > 0 {
		var at int64
		if len(boards[0]) == 0 || (len(boards[1]) > 0 && boards[1][0].At < boards[0][0].At) {
			at = boards[1][0].At
		} else {
			at = boards[0][0].At
		}
		var pair [2][]byte
		for i, kind := range [...]Kind{Packages, Clients} {
			if len(boards[i]) == 0 || boards[i][0].At != at {
				continue
			}
			h := boards[i][0]
			boards[i] = boards[i][1:]
			var epoch [16]byte
			if kind == Clients {
				epoch = d.epoch
			}
			b, err := encodeHour(kind, h, saved, epoch)
			if err != nil {
				return err
			}
			pair[i] = b
		}
		if err := d.folder.writeCut(at, d.epoch, pair, used); err != nil {
			return err
		}
	}
	return nil
}

func encodeRedo(epoch [16]byte, pair [2][]byte) []byte {
	data := make([]byte, 0, redoHeaderSize+len(pair[0])+len(pair[1]))
	data = append(data, redoMagic...)
	data = append(data, epoch[:]...)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(pair[0]))) // #nosec G115 -- encodeHour produces at most maxShardBytes.
	data = append(data, pair[0]...)
	return append(data, pair[1]...)
}

type recoveredCut struct {
	files [2][]byte
	hours [2]hourSnapshot
	saved time.Time
	epoch [16]byte
}

func decodeRedo(data []byte, at int64) (recoveredCut, error) {
	var cut recoveredCut
	if len(data) < redoHeaderSize || string(data[:4]) != redoMagic {
		return cut, errors.New("invalid or unsupported ranking checkpoint")
	}
	n := binary.LittleEndian.Uint32(data[redoHeaderSize-4 : redoHeaderSize])
	if n == 0 || n > maxShardBytes || int(n) >= len(data)-redoHeaderSize {
		return cut, errInvalidShard
	}
	split := redoHeaderSize + int(n)
	cut.files = [2][]byte{data[redoHeaderSize:split], data[split:]}
	copy(cut.epoch[:], data[4:redoHeaderSize-4])
	var err error
	cut.hours[0], cut.saved, err = decodeHour(cut.files[0], Packages, at, [16]byte{})
	if err != nil {
		return cut, err
	}
	var saved time.Time
	cut.hours[1], saved, err = decodeHour(cut.files[1], Clients, at, cut.epoch)
	if err == nil && !cut.saved.Equal(saved) {
		err = errors.New("inconsistent ranking checkpoint times")
	}
	return cut, err
}

func keyEpoch(key [32]byte) (epoch [16]byte) {
	hash := sha256.Sum256(key[:])
	copy(epoch[:], hash[:16])
	return epoch
}

// The disk key is authoritative if a backup restored an older pending record.
func (f *rankingDir) sameClientEpoch(epoch [16]byte) (bool, error) {
	data, err := f.readPrivate(clientKeyFile, 68)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	key, _, err := parseClientKey(data)
	if errors.Is(err, errUnknownClientKey) {
		return false, err
	}
	return err == nil && keyEpoch(key) == epoch, nil
}

// Check both destinations before modifying either one. A stale backup cannot
// replace a newer cut or publish clients from a retired identity epoch.
func (cut *recoveredCut) planReplay(f *rankingDir, at int64, now time.Time) error {
	if cut.saved.After(now) {
		return errors.New("ranking checkpoint is ahead of the local clock")
	}
	sameEpoch, err := f.sameClientEpoch(cut.epoch)
	if err != nil {
		return err
	}
	var newer bool
	for i, kind := range [...]Kind{Packages, Clients} {
		var epoch [16]byte
		if kind == Clients {
			if !sameEpoch {
				cut.files[i] = nil
				continue
			}
			epoch = cut.epoch
		}
		existing, err := f.readPrivate(hourName(kind, at), maxShardBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if bytes.Equal(existing, cut.files[i]) {
			cut.files[i] = nil
			continue
		}
		old, saved, err := decodeHour(existing, kind, at, epoch)
		if err != nil {
			return err
		}
		if saved.After(now) {
			return errors.New("ranking hour is ahead of the local clock")
		}
		if saved.After(cut.saved) {
			newer = true
			cut.files[i] = nil
			continue
		}
		next := cut.hours[i]
		// Absolute totals and coverage cannot decrease within this hour and epoch.
		if old.Covered > next.Covered || old.Unattributed > next.Unattributed || old.Requests.Total > next.Requests.Total || old.Bytes.Total > next.Bytes.Total {
			return errors.New("ranking checkpoint conflicts with installed counters")
		}
		if saved.Equal(cut.saved) && old.Covered == next.Covered && old.Unattributed == next.Unattributed && old.Requests.Total == next.Requests.Total && old.Bytes.Total == next.Bytes.Total {
			return errors.New("ranking checkpoint conflicts with installed candidates")
		}
	}
	if newer && (cut.files[0] != nil || cut.files[1] != nil) {
		return errors.New("ranking checkpoint conflicts with a newer installed hour")
	}
	return nil
}

func (f *rankingDir) writeCut(at int64, epoch [16]byte, pair [2][]byte, used *int64) error {
	if pair[0] == nil {
		return f.writePrivate(hourName(Clients, at), pair[1], used)
	}
	if pair[1] == nil {
		return f.writePrivate(hourName(Packages, at), pair[0], used)
	}
	oldPkg, err := f.targetSize(hourName(Packages, at))
	if err != nil {
		return err
	}
	if _, err = f.targetSize(hourName(Clients, at)); err != nil {
		return err
	}
	redo := encodeRedo(epoch, pair)
	// A temporary replacement coexists with the previous file until its rename.
	// Replacing packages frees oldPkg before the client temporary file is created.
	p, c := int64(len(pair[0])), int64(len(pair[1]))
	if int64(len(redo))+max(p, p-oldPkg+c) > diskLimit-*used {
		return errors.New("ranking history disk limit reached")
	}
	if err = f.writePrivate(redoName(at), redo, used); err != nil {
		return err
	}
	// Commit the recovery record before changing either final file.
	if err = f.file.Sync(); err != nil {
		return err
	}
	return f.installCut(at, pair, int64(len(redo)), used)
}

func (f *rankingDir) installCut(at int64, pair [2][]byte, redoSize int64, used *int64) error {
	for i, kind := range [...]Kind{Packages, Clients} {
		name := hourName(kind, at)
		if pair[i] == nil {
			continue
		}
		if err := f.writePrivate(name, pair[i], used); err != nil {
			return err
		}
	}
	// Both final names must be durable before the recovery record can disappear.
	if err := f.file.Sync(); err != nil {
		return err
	}
	if err := f.root.Remove(redoName(at)); err != nil {
		return err
	}
	*used -= redoSize
	return f.file.Sync()
}

// Recover under the instance lock, before restoration, key rotation or erasure.
// Unpublished temporary files can be discarded. An unreadable committed record
// requires operator attention because one final name may already be installed.
func (f *rankingDir) recoverPending(now time.Time) error {
	files, err := f.entries()
	if err != nil {
		return err
	}
	var hours []int64
	minimum := now.UTC().Truncate(time.Hour).Add(-retention).Unix()
	expired := false
	for _, file := range files {
		name := file.Name()
		if strings.HasPrefix(name, tempPrefix) {
			if file.IsDir() {
				return errors.New("unexpected directory in ranking checkpoint")
			}
			if err := f.root.Remove(name); err != nil {
				return err
			}
			continue
		}
		if suffix, ok := strings.CutPrefix(name, redoPrefix); ok {
			if _, at, ok := parseHour(string(Packages) + "-" + suffix); ok {
				if at < minimum {
					if file.IsDir() {
						return errors.New("unexpected directory in ranking checkpoint")
					}
					if err := f.root.Remove(name); err != nil {
						return err
					}
					expired = true
				} else {
					hours = append(hours, at)
				}
			}
		}
	}
	if expired {
		if err := f.file.Sync(); err != nil {
			return err
		}
	}
	if len(hours) == 0 {
		return nil
	}
	used, err := f.bytes()
	if err != nil {
		return err
	}
	for _, at := range hours {
		data, err := f.readPrivate(redoName(at), int64(redoHeaderSize+2*maxShardBytes))
		if err != nil {
			return err
		}
		cut, err := decodeRedo(data, at)
		if err == nil {
			err = cut.planReplay(f, at, now)
		}
		if err != nil {
			return fmt.Errorf("cannot recover ranking hour %d: %w", at, err)
		}
		if err = f.installCut(at, cut.files, int64(len(data)), &used); err != nil {
			return err
		}
	}
	return nil
}
