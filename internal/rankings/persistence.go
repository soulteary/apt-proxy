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
	"slices"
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
	folder     *rankingDir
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
// Equivalent policies are older encodings of the same effective trust ranges;
// a matching key file can be upgraded without discarding its client history.
func Open(packages, clients bool, dir, clientPolicy string, equivalentPolicies ...string) (*Store, error) {
	return openStore(packages, clients, dir, clientPolicy, time.Now, equivalentPolicies...)
}

// OpenMemory clears any previous disk client identity before starting a RAM-only
// epoch. Enabled package history remains available across the unobserved gap;
// disabled package history is removed along with the old client data.
func OpenMemory(packages, clients bool, previousDir string) (*Store, error) {
	return openMemory(packages, clients, previousDir, time.Now)
}

func openMemory(packages, clients bool, dir string, now func() time.Time) (*Store, error) {
	var retained []dormantPackageHour
	err := withExistingDisk(dir, now, func(folder *rankingDir) error {
		if err := folder.removeHistory(!packages); err != nil || !packages {
			return err
		}
		files, err := folder.entries()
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
				info, err := folder.root.Lstat(f.Name())
				if err != nil {
					return err
				}
				retained = append(retained, dormantPackageHour{at, info})
			} else if err := folder.root.Remove(f.Name()); err != nil {
				return err
			}
		}
		return folder.file.Sync()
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

func openStore(packages, clients bool, dir, policy string, now func() time.Time, equivalentPolicies ...string) (*Store, error) {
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
	folder, lock, err := acquireDisk(dir, now)
	if err != nil {
		return memoryStore(packages, clients, now, err)
	}
	d := &diskStore{dir: dir, folder: folder, lock: lock}
	// Take the start timestamp after acquiring ownership, so the departing
	// writer can finish its final checkpoint before rollback is evaluated.
	s := newStore(packages, clients, now)
	s.disk = d
	d.since = s.active
	err = d.initialize(s, clients, policy, equivalentPolicies)
	if err != nil {
		_ = lock.Close()
		_ = folder.close()
		return memoryStore(packages, clients, now, err)
	}
	if !packages && !clients {
		_ = lock.Close()
		_ = folder.close()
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

func acquireDisk(dir string, now func() time.Time) (*rankingDir, *os.File, error) {
	folder, err := openRankingDir(dir)
	if err != nil {
		return nil, nil, err
	}
	lock, err := folder.openPrivateFile(lockFile, true)
	if err != nil {
		_ = folder.close()
		return nil, nil, err
	}
	if err := folder.recoverPending(now()); err != nil {
		_ = lock.Close()
		_ = folder.close()
		return nil, nil, err
	}
	return folder, lock, nil
}

func (d *diskStore) checkOwnership() error {
	if err := d.folder.checkPath(); err != nil {
		return err
	}
	held, err := d.lock.Stat()
	if err != nil {
		return err
	}
	current, err := d.folder.root.Lstat(lockFile)
	if err != nil {
		return err
	}
	if !os.SameFile(held, current) {
		return errors.New("ranking lock was replaced")
	}
	return nil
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
		d.closeErr = errors.Join(s.checkpoint(), d.lock.Close(), d.folder.close())
	})
	return d.closeErr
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

func (folder *rankingDir) readPrivate(name string, limit int64) ([]byte, error) {
	f, err := folder.openPrivateFile(name, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

func (d *diskStore) initialize(s *Store, clients bool, policy string, equivalentPolicies []string) error {
	if err := d.prune(s, s.active); err != nil {
		return err
	}
	if clients {
		if err := d.loadClientKey(policy, equivalentPolicies); err != nil {
			return err
		}
	} else if err := d.folder.removeHistory(false); err != nil {
		return err
	}
	files, err := d.folder.entries()
	if err != nil {
		return err
	}
	for _, f := range files {
		kind, at, ok := parseHour(f.Name())
		if !ok {
			continue
		}
		data, err := d.folder.readPrivate(f.Name(), maxShardBytes)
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
			if err := d.folder.root.Remove(f.Name()); err != nil {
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
	entries, err := d.folder.entries()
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
			if err := d.folder.root.Remove(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (folder *rankingDir) bytes() (int64, error) {
	entries, err := folder.entries()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, f := range entries {
		info, err := folder.root.Lstat(f.Name())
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

func (folder *rankingDir) targetSize(name string) (int64, error) {
	info, err := folder.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("ranking target must be a regular file")
	}
	return info.Size(), nil
}

// The old file and complete temporary replacement coexist until rename. The
// caller holds the instance lock and deducts the temporary bytes before write.
func (folder *rankingDir) writePrivate(name string, data []byte, used *int64) error {
	if int64(len(data)) > diskLimit-*used {
		return errors.New("ranking history disk limit reached")
	}
	previous, err := folder.targetSize(name)
	if err != nil {
		return err
	}
	tempName := tempPrefix + rand.Text()
	tmp, err := folder.root.OpenFile(tempName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = folder.root.Remove(tempName) }()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	if err = folder.root.Rename(tempName, name); err != nil {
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
	if err := d.checkOwnership(); err != nil {
		return err
	}
	snapshots, saved := s.snapshotHours(d.since)
	if d.failed.Load() {
		if err := d.folder.recoverPending(saved); err != nil {
			return err
		}
	}
	current := saved.Truncate(time.Hour).Unix()
	if err := d.prune(s, current); err != nil {
		return err
	}
	used, err := d.folder.bytes()
	if err != nil {
		return err
	}
	if err := d.writeHours(snapshots, saved, &used); err != nil {
		return err
	}
	if err = d.folder.file.Sync(); err != nil {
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
	folder, err := openRankingDir(dir)
	if err != nil {
		return zero, err
	}
	defer func() { _ = folder.close() }()
	b, err := folder.readPrivate(clientKeyFile, 68)
	if err != nil {
		return zero, err
	}
	key, _, err := parseClientKey(b)
	return key, err
}

func (d *diskStore) loadClientKey(policy string, equivalentPolicies []string) error {
	want := sha256.Sum256([]byte(policy))
	b, err := d.folder.readPrivate(clientKeyFile, 68)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key, previous, parseErr := parseClientKey(b)
	if errors.Is(parseErr, errUnknownClientKey) {
		return parseErr
	}
	if parseErr != nil || previous != want {
		matchesLegacy := parseErr == nil && slices.ContainsFunc(equivalentPolicies, func(old string) bool {
			return old != "" && sha256.Sum256([]byte(old)) == previous
		})
		if !matchesLegacy {
			// Remove the old epoch before publishing a replacement identity.
			if err := d.folder.removeHistory(false); err != nil {
				return err
			}
			_, _ = rand.Read(key[:])
		}
		// An equivalent legacy encoding only needs a new policy digest.
		data := append([]byte(keyMagic), key[:]...)
		data = append(data, want[:]...)
		used, err := d.folder.bytes()
		if err != nil {
			return err
		}
		if err := d.folder.writePrivate(clientKeyFile, data, &used); err != nil {
			return err
		}
		if err := d.folder.file.Sync(); err != nil {
			return err
		}
	}
	d.key = key
	d.epoch = keyEpoch(key)
	return nil
}

func (folder *rankingDir) removeHistory(includePackages bool) error {
	files, err := folder.entries()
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
		if err := folder.root.Remove(name); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		return folder.file.Sync()
	}
	return nil
}

// ClearClients is an offline operation. Package hours survive the reset;
// a subsequent client-enabled process creates its own new identity epoch.
func ClearClients(dir string) error {
	return withExistingDisk(dir, time.Now, func(folder *rankingDir) error { return folder.removeHistory(false) })
}

func withExistingDisk(dir string, now func() time.Time, task func(*rankingDir) error) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	folder, lock, err := acquireDisk(dir, now)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close(); _ = folder.close() }()
	return task(folder)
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
	err := withExistingDisk(d.dir, func() time.Time { return now }, func(folder *rankingDir) error {
		for _, h := range d.retained[:n] {
			name := hourName(Packages, h.at)
			current, err := folder.root.Lstat(name)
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
			if err = folder.root.Remove(name); err != nil {
				return err
			}
		}
		return folder.file.Sync()
	})
	if err == nil {
		d.retained = d.retained[n:]
	}
	wasFailed := d.failed.Swap(err != nil)
	if err != nil && !wasFailed {
		slog.Warn("could not expire ranking hours", "err", err)
	}
}
