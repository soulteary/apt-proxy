// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	diskLimit     = 64 << 20
	clientKeyFile = "clients.key"
	lockFile      = ".lock"
	tempPrefix    = ".checkpoint-"
	keyMagic      = "ARK1"
)

type dormantPackageHour struct {
	at   int64
	file os.FileInfo
}

type diskStore struct {
	retained   []dormantPackageHour // disk package hours retained across a switch to memory
	dir        string
	lock       *os.File
	key        [32]byte
	epoch      [16]byte
	since      int64
	failed     atomic.Bool
	mu         sync.Mutex // serializes checkpoints
	once       sync.Once
	stop, done chan struct{}
	closeErr   error
}

// Open uses dir exclusively or returns an independent memory-only store and
// the initialization error. An empty directory selects memory explicitly.
func Open(packages, clients bool, dir, clientPolicy string) (*Store, error) {
	return openStore(packages, clients, dir, clientPolicy, time.Now)
}

// OpenMemory clears any previous disk client identity before starting a RAM-only
// epoch. Enabled package history remains available across the unobserved gap;
// disabled package history is removed along with the old client data.
func OpenMemory(packages, clients bool, previousDir string) (*Store, error) {
	return openMemory(packages, clients, previousDir, time.Now)
}

func openMemory(packages, clients bool, dir string, now func() time.Time) (*Store, error) {
	var retained []dormantPackageHour
	err := withExistingDisk(dir, func() error {
		if err := removeHistory(dir, !packages); err != nil || !packages {
			return err
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		minimum := now().UTC().Truncate(time.Hour).Add(-retention).Unix()
		for _, f := range files {
			base, bad := strings.CutSuffix(f.Name(), ".bad")
			k, at, ok := parseHour(base)
			if !ok || k != Packages {
				continue
			}
			if !bad && at >= minimum {
				info, err := f.Info()
				if err != nil {
					return err
				}
				retained = append(retained, dormantPackageHour{at, info})
			} else if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
				return err
			}
		}
		return syncDirectory(dir)
	})
	s, _ := memoryStore(packages, clients, now, err)
	if err == nil && len(retained) != 0 {
		sort.Slice(retained, func(i, j int) bool { return retained[i].at < retained[j].at })
		s.disk.mu.Lock()
		s.disk.dir, s.disk.retained = dir, retained
		s.disk.mu.Unlock()
	}
	return s, err
}

func memoryStore(packages, clients bool, now func() time.Time, cause error) (*Store, error) {
	s := newStore(packages, clients, now)
	s.disk = &diskStore{}
	if clients {
		_, _ = rand.Read(s.disk.key[:])
	}
	s.disk.failed.Store(cause != nil)
	s.startMemoryExpiry()
	return s, cause
}

func openStore(packages, clients bool, dir, policy string, now func() time.Time) (*Store, error) {
	if dir == "" {
		return memoryStore(packages, clients, now, nil)
	}
	if !packages && !clients {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return memoryStore(packages, clients, now, nil)
		}
	} else if err := os.MkdirAll(dir, 0700); err != nil {
		return memoryStore(packages, clients, now, err)
	}
	lock, err := acquireDisk(dir)
	if err != nil {
		return memoryStore(packages, clients, now, err)
	}
	d := &diskStore{dir: dir, lock: lock}
	// Take the start timestamp after acquiring ownership, so the departing
	// writer can finish its final checkpoint before rollback is evaluated.
	s := newStore(packages, clients, now)
	s.disk = d
	d.since = s.active
	err = d.initialize(s, clients, policy)
	if err != nil {
		_ = lock.Close()
		return memoryStore(packages, clients, now, err)
	}
	if !packages && !clients {
		_ = lock.Close()
		return memoryStore(packages, clients, now, nil)
	}
	d.stop, d.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(d.done)
		// Align checkpoints with UTC minute boundaries so an idle store
		// prunes the hour that expires at midnight or any other full hour.
		untilNextMinute := func() time.Duration {
			now := time.Now()
			return now.Truncate(time.Minute).Add(time.Minute).Sub(now)
		}
		timer := time.NewTimer(untilNextMinute())
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				_ = s.checkpoint()
				timer.Reset(untilNextMinute())
			case <-d.stop:
				return
			}
		}
	}()
	return s, nil
}

func privateDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("ranking history requires a private directory")
	}
	return nil
}

func acquireDisk(dir string) (*os.File, error) {
	if err := privateDirectory(dir); err != nil {
		return nil, err
	}
	return openPrivateFile(filepath.Join(dir, lockFile), true)
}

func (s *Store) ClientKey() (key [32]byte) {
	if s != nil && s.disk != nil {
		return s.disk.key
	}
	return key
}
func (s *Store) Persistence() string {
	if s != nil && s.disk != nil {
		if s.disk.failed.Load() {
			return "degraded"
		}
		if s.disk.lock != nil {
			return "disk"
		}
	}
	return "memory"
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	if s.disk == nil || s.disk.lock == nil {
		s.stopMemoryExpiry()
		if s.disk != nil {
			s.disk.mu.Lock()
			s.disk.retained = nil
			s.disk.mu.Unlock()
		}
		return nil
	}
	d := s.disk
	d.once.Do(func() {
		close(d.stop)
		<-d.done
		d.closeErr = errors.Join(s.checkpoint(), d.lock.Close())
	})
	return d.closeErr
}

func syncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func hourName(k Kind, at int64) string { return string(k) + "-" + strconv.FormatInt(at, 10) + ".bin" }
func parseHour(name string) (Kind, int64, bool) {
	for _, k := range []Kind{Packages, Clients} {
		raw, ok := strings.CutPrefix(name, string(k)+"-")
		if !ok {
			continue
		}
		raw, ok = strings.CutSuffix(raw, ".bin")
		if !ok {
			continue
		}
		at, err := strconv.ParseInt(raw, 10, 64)
		if err == nil && at%hourSeconds == 0 && name == hourName(k, at) {
			return k, at, true
		}
	}
	return "", 0, false
}

func readPrivate(dir, name string, limit int64) ([]byte, error) {
	f, err := openPrivateFile(filepath.Join(dir, name), false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

func (d *diskStore) initialize(s *Store, clients bool, policy string) error {
	if err := d.prune(s, s.active); err != nil {
		return err
	}
	if clients {
		if err := d.loadClientKey(policy); err != nil {
			return err
		}
	} else if err := removeHistory(d.dir, false); err != nil {
		return err
	}
	files, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		kind, at, ok := parseHour(f.Name())
		if !ok {
			continue
		}
		data, err := readPrivate(d.dir, f.Name(), maxShardBytes)
		if err != nil {
			return err
		}
		var epoch [16]byte
		if kind == Clients {
			epoch = d.epoch
		}
		h, saved, err := decodeHour(data, kind, at, epoch)
		if errors.Is(err, errUnknownShard) {
			return err
		}
		if err != nil {
			// Discard the damaged hour. Its missing coverage remains visible;
			// a corrupt file must not consume the live retention budget.
			if err := os.Remove(filepath.Join(d.dir, f.Name())); err != nil {
				return err
			}
			continue
		}
		if saved.After(s.clock) {
			return errors.New("ranking checkpoint is ahead of the local clock")
		}
		s.restoreHours(kind, []hourSnapshot{h})
	}
	return nil
}

func (d *diskStore) prune(s *Store, current int64) error {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	minimum := current - int64(retention/time.Second)
	for _, f := range entries {
		name := f.Name()
		original, bad := strings.CutSuffix(name, ".bad")
		kind, at, owned := parseHour(original)
		discard := strings.HasPrefix(name, tempPrefix)
		if owned {
			if !bad && s.Enabled(kind) && at > current {
				return errors.New("ranking hour is ahead of the local clock")
			}
			discard = bad || !s.Enabled(kind) || at < minimum
		}
		if discard {
			if f.IsDir() {
				return fmt.Errorf("unexpected directory %s", name)
			}
			if err := os.Remove(filepath.Join(d.dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func directoryBytes(dir string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, f := range entries {
		info, err := f.Info()
		if err != nil {
			return 0, err
		}
		if info.Size() > diskLimit-total {
			return diskLimit, nil
		}
		total += info.Size()
	}
	return total, nil
}

// The old file and complete temporary replacement coexist until rename. The
// caller holds the instance lock and deducts the temporary bytes before write.
func writePrivate(dir, name string, data []byte, used *int64) error {
	if int64(len(data)) > diskLimit-*used {
		return errors.New("ranking history disk limit reached")
	}
	target := filepath.Join(dir, name)
	var previous int64
	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("ranking target must be a regular file")
		}
		previous = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(dir, tempPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), target); err != nil {
		return err
	}
	*used += int64(len(data)) - previous
	return nil
}

func (s *Store) checkpoint() error {
	d := s.disk
	d.mu.Lock()
	defer d.mu.Unlock()
	err := s.writeCheckpoint()
	wasFailed := d.failed.Swap(err != nil)
	if err != nil && !wasFailed {
		slog.Warn("could not checkpoint traffic rankings", "err", err)
	}
	return err
}

func (s *Store) writeCheckpoint() error {
	d := s.disk
	s.mu.Lock()
	s.advance()
	current := s.active
	s.mu.Unlock()
	if err := d.prune(s, current); err != nil {
		return err
	}
	used, err := directoryBytes(d.dir)
	if err != nil {
		return err
	}
	for _, kind := range []Kind{Packages, Clients} {
		if !s.Enabled(kind) {
			continue
		}
		hours, saved := s.snapshotHours(kind, d.since)
		var epoch [16]byte
		if kind == Clients {
			epoch = d.epoch
		}
		for _, h := range hours {
			data, err := encodeHour(kind, h, saved, epoch)
			if err != nil {
				return err
			}
			if err = writePrivate(d.dir, hourName(kind, h.At), data, &used); err != nil {
				return err
			}
		}
	}
	if err = syncDirectory(d.dir); err != nil {
		return err
	}
	d.since = current
	return nil
}

var errUnknownClientKey = errors.New("unsupported ranking client key format")

func parseClientKey(b []byte) (key [32]byte, policy [32]byte, err error) {
	if len(b) >= len(keyMagic) && string(b[:3]) == "ARK" && string(b[:4]) != keyMagic {
		return key, policy, errUnknownClientKey
	}
	if len(b) != len(keyMagic)+len(key)+len(policy) || string(b[:len(keyMagic)]) != keyMagic {
		return key, policy, errors.New("invalid ranking client key")
	}
	copy(key[:], b[len(keyMagic):])
	copy(policy[:], b[len(keyMagic)+len(key):])
	return key, policy, nil
}

// ReadClientKey reads one atomically published key, also while the owner is
// running. It never acquires ownership or creates a key for an offline lookup.
func ReadClientKey(dir string) ([32]byte, error) {
	var zero [32]byte
	if err := privateDirectory(dir); err != nil {
		return zero, err
	}
	b, err := readPrivate(dir, clientKeyFile, 68)
	if err != nil {
		return zero, err
	}
	key, _, err := parseClientKey(b)
	return key, err
}

func (d *diskStore) loadClientKey(policy string) error {
	want := sha256.Sum256([]byte(policy))
	b, err := readPrivate(d.dir, clientKeyFile, 68)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key, previous, parseErr := parseClientKey(b)
	if errors.Is(parseErr, errUnknownClientKey) {
		return parseErr
	}
	if parseErr != nil || previous != want {
		// Remove all records under the old identity before publishing a new
		// key. An interrupted rotation is repeated on the next startup.
		if err := removeHistory(d.dir, false); err != nil {
			return err
		}
		_, _ = rand.Read(key[:])
		data := append([]byte(keyMagic), key[:]...)
		data = append(data, want[:]...)
		used, err := directoryBytes(d.dir)
		if err != nil {
			return err
		}
		if err := writePrivate(d.dir, clientKeyFile, data, &used); err != nil {
			return err
		}
		if err := syncDirectory(d.dir); err != nil {
			return err
		}
	}
	d.key = key
	fingerprint := sha256.Sum256(key[:])
	copy(d.epoch[:], fingerprint[:16])
	return nil
}

func removeHistory(dir string, includePackages bool) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	changed := false
	for _, f := range files {
		name := f.Name()
		k, _, ok := parseHour(strings.TrimSuffix(name, ".bad"))
		owned := name == clientKeyFile || strings.HasPrefix(name, tempPrefix) || (ok && (k == Clients || includePackages))
		if !owned {
			continue
		}
		if f.IsDir() {
			return errors.New("unexpected directory in ranking client history")
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		return syncDirectory(dir)
	}
	return nil
}

// ClearClients is an offline operation. Package hours survive the reset;
// a subsequent client-enabled process creates its own new identity epoch.
func ClearClients(dir string) error {
	return withExistingDisk(dir, func() error { return removeHistory(dir, false) })
}

func withExistingDisk(dir string, task func() error) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	lock, err := acquireDisk(dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	return task()
}

// Memory mode never checkpoints. It may retain existing package files until
// their normal expiry. Take the disk lock only while retiring those known hours.
func (s *Store) pruneDormantPackages(now time.Time) {
	d := s.disk
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	minimum := now.UTC().Truncate(time.Hour).Add(-retention).Unix()
	n := sort.Search(len(d.retained), func(i int) bool { return d.retained[i].at >= minimum })
	if n == 0 {
		return
	}
	err := withExistingDisk(d.dir, func() error {
		for _, h := range d.retained[:n] {
			name := filepath.Join(d.dir, hourName(Packages, h.at))
			current, err := os.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			// A later disk owner may have atomically replaced this hour.
			if !os.SameFile(current, h.file) {
				continue
			}
			if err = os.Remove(name); err != nil {
				return err
			}
		}
		return syncDirectory(d.dir)
	})
	if err == nil {
		d.retained = d.retained[n:]
	}
	wasFailed := d.failed.Swap(err != nil)
	if err != nil && !wasFailed {
		slog.Warn("could not expire ranking hours", "err", err)
	}
}
