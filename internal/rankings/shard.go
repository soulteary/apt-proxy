// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"time"
)

const (
	shardMagic    = "ARH1"
	maxShardBytes = 48 << 10
)

type hourHeader struct {
	Kind         byte
	At           int64
	Saved        int64
	Epoch        [16]byte
	Covered      time.Duration
	Unattributed uint64
}

func wireKind(k Kind) byte {
	if k == Clients {
		return 2
	}
	return 1
}

var errInvalidShard = errors.New("invalid ranking hour")
var errUnknownShard = errors.New("unsupported ranking hour format")

// Hour files contain absolute counters. Package keys use at most 144 bytes;
// client identifiers always occupy 16 bytes, irrespective of their display form.
func encodeHour(kind Kind, hour hourSnapshot, saved time.Time, epoch [16]byte) ([]byte, error) {
	header := hourHeader{wireKind(kind), hour.At, saved.UnixNano(), epoch, hour.Covered, hour.Unattributed}
	out, err := binary.Append([]byte(shardMagic), binary.LittleEndian, header)
	if err != nil {
		return nil, err
	}
	for _, s := range []summary{hour.Requests, hour.Bytes} {
		if len(s.Entries) > capacity {
			return nil, errInvalidShard
		}
		out = binary.LittleEndian.AppendUint64(out, s.Decrement)
		out = binary.LittleEndian.AppendUint64(out, s.Total)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(s.Entries))) // #nosec G115 -- at most capacity (128) entries.
		for _, e := range s.Entries {
			if kind == Clients {
				var token [16]byte
				if len(e.Key) != hex.EncodedLen(len(token)) {
					return nil, errInvalidShard
				}
				if _, err := hex.Decode(token[:], []byte(e.Key)); err != nil {
					return nil, errInvalidShard
				}
				out = append(out, token[:]...)
			} else {
				if len(e.Key) == 0 || len(e.Key) > MaxPackageKey {
					return nil, errInvalidShard
				}
				out = append(out, byte(len(e.Key))) // #nosec G115 -- bounded by MaxPackageKey.
				out = append(out, e.Key...)
			}
			out = binary.LittleEndian.AppendUint64(out, e.Count)
		}
	}
	return binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(out)), nil
}

func decodeHour(buf []byte, kind Kind, at int64, epoch [16]byte) (hourSnapshot, time.Time, error) {
	var h hourSnapshot
	var saved time.Time
	// A newer format may use larger hours. Recognize its prefix before
	// applying our layout limits, including when the bounded read was cut short.
	if len(buf) >= len(shardMagic) && string(buf[:3]) == "ARH" && string(buf[:4]) != shardMagic {
		return h, saved, errUnknownShard
	}
	if len(buf) < 8 || len(buf) > maxShardBytes {
		return h, saved, errInvalidShard
	}
	payload := buf[:len(buf)-4]
	if string(payload[:4]) != shardMagic || crc32.ChecksumIEEE(payload) != binary.LittleEndian.Uint32(buf[len(buf)-4:]) {
		return h, saved, errInvalidShard
	}
	r := bytes.NewReader(payload[4:])
	var header hourHeader
	if binary.Read(r, binary.LittleEndian, &header) != nil || header.Kind != wireKind(kind) || header.At != at || header.Epoch != epoch {
		return h, saved, errInvalidShard
	}
	h.At, h.Covered, h.Unattributed = header.At, header.Covered, header.Unattributed
	saved = time.Unix(0, header.Saved).UTC()
	start := time.Unix(at, 0)
	if saved.Before(start) || h.Covered < 0 || h.Covered > min(time.Hour, saved.Sub(start)) {
		return h, saved, errInvalidShard
	}
	for _, s := range []*summary{&h.Requests, &h.Bytes} {
		var n uint16
		if binary.Read(r, binary.LittleEndian, &s.Decrement) != nil || binary.Read(r, binary.LittleEndian, &s.Total) != nil || binary.Read(r, binary.LittleEndian, &n) != nil || n > capacity || s.Decrement > s.Total {
			return h, saved, errInvalidShard
		}
		s.Entries = make([]entry, 0, int(n))
		var sum uint64
		for i := 0; i < int(n); i++ {
			size := 16
			if kind == Packages {
				k, err := r.ReadByte()
				if err != nil || k == 0 || k > MaxPackageKey {
					return h, saved, errInvalidShard
				}
				size = int(k)
			}
			k := make([]byte, size)
			var e entry
			if _, err := io.ReadFull(r, k); err != nil || binary.Read(r, binary.LittleEndian, &e.Count) != nil || e.Count == 0 {
				return h, saved, errInvalidShard
			}
			e.Key = string(k)
			if kind == Clients {
				e.Key = hex.EncodeToString(k)
			}
			if i > 0 && e.Key <= s.Entries[i-1].Key {
				return h, saved, fmt.Errorf("%w: unordered candidates", errInvalidShard)
			}
			s.Entries = append(s.Entries, e)
			sum = plus(sum, e.Count)
		}
		// Each unit of decrement removes a unit from all candidates and
		// the incoming key. Use the same saturating arithmetic as Add.
		if s.Decrement > math.MaxUint64/(capacity+1) {
			sum = math.MaxUint64
		} else {
			sum = plus(sum, (capacity+1)*s.Decrement)
		}
		if sum != s.Total {
			return h, saved, errInvalidShard
		}
	}
	if r.Len() != 0 {
		return h, saved, errInvalidShard
	}
	return h, saved, nil
}
