package kvstore

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"
)

// A handoff moves the local KV state from one proxy process to another, for
// example during a blue/green deploy where each process owns its own bbolt file.
// The old process exports a hot snapshot, the new one merges it into its own
// store. Merging only ever adds or extends unexpired state:
//
//   - a source entry already expired at merge time is never copied;
//   - a key absent, expired or unreadable locally takes the source envelope as is,
//     so the value and its absolute expiry (the remaining TTL) are preserved;
//   - a key live on both sides keeps the entry that expires later. An entry
//     without an expiry never expires, so it counts as later than any finite
//     expiry; on a tie (including two entries without an expiry) the local entry
//     is kept, which makes merging the same file again a no-op;
//   - keys under a prefix registered with RegisterHandoffMerge are combined by
//     that prefix's merge function instead, with the later of the two expiries.
//
// Deletions are not carried over: a key deleted locally after an earlier import
// is taken again from a later source that still holds it.

const (
	handoffDirName     = "handoff"
	handoffOpenTimeout = time.Second
	handoffMaxNameLen  = 255
)

// Merge chunk bounds: each chunk is one write transaction on the local store, so
// these bound how long a merge can delay request-path writes.
var (
	handoffMergeChunkEntries = 256
	handoffMergeChunkBytes   = 1 << 20
)

var (
	// ErrHandoffInvalidName reports a handoff file name outside [A-Za-z0-9._-].
	ErrHandoffInvalidName = errors.New("kvstore: invalid handoff file name")
	// ErrHandoffRemoteKV reports that the active KV store is Home (remote), which has no local file to hand off.
	ErrHandoffRemoteKV = errors.New("kvstore: kv store is remote (home mode), handoff applies only to the local store")
	// ErrHandoffDisabled reports that the local KV store is disabled.
	ErrHandoffDisabled = errors.New("kvstore: local kv store is disabled")
	// ErrHandoffUnavailable reports that the local KV store is enabled but not open.
	ErrHandoffUnavailable = errors.New("kvstore: local kv store is unavailable")
	// ErrHandoffSourceLocked reports that another process still holds the source file open for writing.
	ErrHandoffSourceLocked = errors.New("kvstore: handoff source is locked by another process")
	// ErrHandoffSourceInvalid reports a source file that is not a readable KV store.
	ErrHandoffSourceInvalid = errors.New("kvstore: handoff source is not a kv store file")
)

// HandoffMergeFunc combines the live local payload of a key with the incoming
// one. It returns false when it cannot combine them, in which case the expiry
// rule decides which entry is kept.
type HandoffMergeFunc func(local, incoming []byte) ([]byte, bool)

type handoffPrefixMerge struct {
	prefix []byte
	merge  HandoffMergeFunc
}

var handoffMerges struct {
	sync.RWMutex
	list []handoffPrefixMerge
}

// RegisterHandoffMerge makes MergeFrom combine live entries under prefix with
// merge instead of keeping the one that expires later. Use it for values that
// accumulate, such as release tombstones that keep the latest release time.
func RegisterHandoffMerge(prefix string, merge HandoffMergeFunc) {
	if prefix == "" || merge == nil {
		return
	}
	handoffMerges.Lock()
	handoffMerges.list = append(handoffMerges.list, handoffPrefixMerge{prefix: []byte(prefix), merge: merge})
	handoffMerges.Unlock()
}

func registeredHandoffMerges() []handoffPrefixMerge {
	handoffMerges.RLock()
	defer handoffMerges.RUnlock()
	return append([]handoffPrefixMerge(nil), handoffMerges.list...)
}

func handoffMergeFor(merges []handoffPrefixMerge, key []byte) HandoffMergeFunc {
	for _, m := range merges {
		if bytes.HasPrefix(key, m.prefix) {
			return m.merge
		}
	}
	return nil
}

// MergeResult counts what MergeFrom did with each source entry.
type MergeResult struct {
	// Copied entries took the source envelope (absent, expired or later-expiring locally).
	Copied int
	// Merged entries were combined with a registered merge function.
	Merged int
	// Skipped entries kept the local entry, or were unreadable in the source.
	Skipped int
	// Expired entries had already expired in the source at merge time.
	Expired int
}

func (r *MergeResult) add(other MergeResult) {
	r.Copied += other.Copied
	r.Merged += other.Merged
	r.Skipped += other.Skipped
	r.Expired += other.Expired
}

// ExportResult describes a written handoff snapshot.
type ExportResult struct {
	Path string
	Size int64
}

// ExportTo writes a consistent snapshot of the store to path while the store
// stays in use. The snapshot is written to a temporary file in the target
// directory, synced and renamed into place, so path is either absent, the
// previous file, or the complete snapshot. It returns the snapshot size.
func (s *BoltStore) ExportTo(path string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errStoreClosed
	}
	target, errAbs := filepath.Abs(path)
	if errAbs != nil {
		return 0, fmt.Errorf("kvstore: resolve export path: %w", errAbs)
	}
	if sameFilePath(target, s.path) {
		return 0, fmt.Errorf("kvstore: export path is the live store file")
	}
	dir := filepath.Dir(target)
	tmp, errCreate := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if errCreate != nil {
		return 0, fmt.Errorf("kvstore: create export temp file: %w", errCreate)
	}
	tmpName := tmp.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			if errClose := tmp.Close(); errClose != nil {
				log.Warnf("kvstore: close export temp file: %v", errClose)
			}
		}
		if !renamed {
			if errRemove := os.Remove(tmpName); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
				log.Warnf("kvstore: remove export temp file: %v", errRemove)
			}
		}
	}()
	if errChmod := tmp.Chmod(0o600); errChmod != nil {
		return 0, fmt.Errorf("kvstore: chmod export temp file: %w", errChmod)
	}
	var size int64
	if errView := s.db.View(func(tx *bbolt.Tx) error {
		n, errWrite := tx.WriteTo(tmp)
		size = n
		return errWrite
	}); errView != nil {
		return 0, fmt.Errorf("kvstore: write snapshot: %w", errView)
	}
	if errSync := tmp.Sync(); errSync != nil {
		return 0, fmt.Errorf("kvstore: sync snapshot: %w", errSync)
	}
	closed = true
	if errClose := tmp.Close(); errClose != nil {
		return 0, fmt.Errorf("kvstore: close snapshot: %w", errClose)
	}
	if errRename := os.Rename(tmpName, target); errRename != nil {
		return 0, fmt.Errorf("kvstore: rename snapshot into place: %w", errRename)
	}
	renamed = true
	syncDir(dir)
	return size, nil
}

// MergeFrom merges the unexpired entries of the KV store file at path into s
// under the rules described at the top of this file. The source is opened
// read-only, so it may be a snapshot written by ExportTo or the closed store of
// a process that has exited; a source still open for writing by a live process
// fails with ErrHandoffSourceLocked. Entries are applied in bounded write
// transactions so concurrent request-path writes are only briefly delayed.
func (s *BoltStore) MergeFrom(path string) (MergeResult, error) {
	var result MergeResult
	if s == nil || s.db == nil {
		return result, errStoreClosed
	}
	source, errAbs := filepath.Abs(path)
	if errAbs != nil {
		return result, fmt.Errorf("kvstore: resolve import path: %w", errAbs)
	}
	if sameFilePath(source, s.path) {
		return result, fmt.Errorf("kvstore: import path is the live store file")
	}
	info, errStat := os.Stat(source)
	if errStat != nil {
		return result, fmt.Errorf("kvstore: stat handoff source: %w", errStat)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return result, ErrHandoffSourceInvalid
	}
	src, errOpen := bbolt.Open(source, 0o600, &bbolt.Options{ReadOnly: true, Timeout: handoffOpenTimeout})
	if errOpen != nil {
		if errors.Is(errOpen, bbolterrors.ErrTimeout) {
			return result, ErrHandoffSourceLocked
		}
		return result, fmt.Errorf("%w: %v", ErrHandoffSourceInvalid, errOpen)
	}
	defer func() {
		if errClose := src.Close(); errClose != nil {
			log.Warnf("kvstore: close handoff source: %v", errClose)
		}
	}()

	merges := registeredHandoffMerges()
	errView := src.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return nil
		}
		chunk := make([]handoffEntry, 0, handoffMergeChunkEntries)
		chunkBytes := 0
		flush := func() error {
			if len(chunk) == 0 {
				return nil
			}
			counts, errChunk := s.mergeChunk(chunk, merges)
			if errChunk != nil {
				return errChunk
			}
			result.add(counts)
			chunk = chunk[:0]
			chunkBytes = 0
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if v == nil {
				continue
			}
			chunk = append(chunk, handoffEntry{key: bytes.Clone(k), raw: bytes.Clone(v)})
			chunkBytes += len(k) + len(v)
			if len(chunk) >= handoffMergeChunkEntries || chunkBytes >= handoffMergeChunkBytes {
				if errFlush := flush(); errFlush != nil {
					return errFlush
				}
			}
		}
		return flush()
	})
	if errView != nil {
		return result, fmt.Errorf("kvstore: merge handoff source: %w", errView)
	}
	return result, nil
}

type handoffEntry struct {
	key []byte
	raw []byte
}

// mergeChunk applies entries in one local write transaction.
func (s *BoltStore) mergeChunk(entries []handoffEntry, merges []handoffPrefixMerge) (MergeResult, error) {
	var counts MergeResult
	errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
		counts = MergeResult{}
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return fmt.Errorf("kvstore: bucket not found")
		}
		mutated := false
		for _, entry := range entries {
			srcPayload, srcExp, srcExpired, errSrc := decodeEnvelope(entry.raw, nowNano)
			if errSrc != nil {
				counts.Skipped++
				continue
			}
			if srcExpired {
				counts.Expired++
				continue
			}
			localRaw := b.Get(entry.key)
			var localPayload []byte
			var localExp int64
			localLive := false
			if localRaw != nil {
				payload, exp, expired, errLocal := decodeEnvelope(localRaw, nowNano)
				if errLocal == nil && !expired {
					localPayload, localExp, localLive = payload, exp, true
				}
			}
			if !localLive {
				if errPut := b.Put(entry.key, entry.raw); errPut != nil {
					return errPut
				}
				mutated = true
				counts.Copied++
				continue
			}
			if merge := handoffMergeFor(merges, entry.key); merge != nil {
				if merged, ok := merge(localPayload, srcPayload); ok {
					exp := laterExpiry(localExp, srcExp)
					if exp == localExp && bytes.Equal(merged, localPayload) {
						counts.Skipped++
						continue
					}
					if errPut := b.Put(entry.key, encodeEnvelope(merged, exp)); errPut != nil {
						return errPut
					}
					mutated = true
					counts.Merged++
					continue
				}
			}
			if !expiresLater(srcExp, localExp) {
				counts.Skipped++
				continue
			}
			if errPut := b.Put(entry.key, entry.raw); errPut != nil {
				return errPut
			}
			mutated = true
			counts.Copied++
		}
		if !mutated && !s.batchWrites {
			return errNoMutation
		}
		return nil
	})
	if errUpdate != nil {
		return MergeResult{}, errUpdate
	}
	if s.afterMergeChunk != nil {
		s.afterMergeChunk(len(entries))
	}
	return counts, nil
}

// expiresLater reports whether expiry a is strictly later than b, where 0 means
// the entry never expires.
func expiresLater(a, b int64) bool {
	if a == 0 {
		return b != 0
	}
	return b != 0 && a > b
}

func laterExpiry(a, b int64) int64 {
	if expiresLater(a, b) {
		return a
	}
	return b
}

func sameFilePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func syncDir(dir string) {
	d, errOpen := os.Open(dir)
	if errOpen != nil {
		log.Warnf("kvstore: open directory for sync: %v", errOpen)
		return
	}
	if errSync := d.Sync(); errSync != nil {
		log.Warnf("kvstore: sync directory: %v", errSync)
	}
	if errClose := d.Close(); errClose != nil {
		log.Warnf("kvstore: close directory: %v", errClose)
	}
}

// ValidateHandoffName reports whether name is a plain handoff file name: 1 to
// 255 characters from [A-Za-z0-9._-], not starting with a dot (temporary
// snapshot files start with one) and without "..".
func ValidateHandoffName(name string) error {
	if name == "" || len(name) > handoffMaxNameLen || name[0] == '.' || strings.Contains(name, "..") {
		return ErrHandoffInvalidName
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', ch == '.', ch == '_', ch == '-':
		default:
			return ErrHandoffInvalidName
		}
	}
	return nil
}

// localHandoffTarget returns the process-wide local store and the absolute path
// of name inside its handoff directory, creating the directory (0700) if needed.
func localHandoffTarget(name string) (*BoltStore, string, error) {
	if errName := ValidateHandoffName(name); errName != nil {
		return nil, "", errName
	}
	if _, homeMode, _ := CurrentHomeKVClient(); homeMode {
		return nil, "", ErrHandoffRemoteKV
	}
	controllerMu.RLock()
	enabled, store, storePath, storeErr := localEnabled, localStore, localPath, localErr
	controllerMu.RUnlock()
	if !enabled {
		return nil, "", ErrHandoffDisabled
	}
	if storeErr != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrHandoffUnavailable, storeErr)
	}
	if store == nil {
		return nil, "", ErrHandoffUnavailable
	}
	dir := filepath.Join(filepath.Dir(storePath), handoffDirName)
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		return nil, "", fmt.Errorf("kvstore: create handoff directory: %w", errMkdir)
	}
	return store, filepath.Join(dir, name), nil
}

// ExportLocal writes a snapshot of the process-wide local KV store to name in
// the handoff directory, "handoff/" next to the KV file.
func ExportLocal(name string) (ExportResult, error) {
	store, target, errTarget := localHandoffTarget(name)
	if errTarget != nil {
		return ExportResult{}, errTarget
	}
	size, errExport := store.ExportTo(target)
	if errExport != nil {
		return ExportResult{}, errExport
	}
	log.WithFields(log.Fields{"file": name, "size": size}).Info("kvstore: exported handoff snapshot")
	return ExportResult{Path: target, Size: size}, nil
}

// ImportLocal merges the KV store file name from the handoff directory into the
// process-wide local KV store.
func ImportLocal(name string) (MergeResult, error) {
	store, source, errTarget := localHandoffTarget(name)
	if errTarget != nil {
		return MergeResult{}, errTarget
	}
	info, errStat := os.Lstat(source)
	if errStat != nil {
		return MergeResult{}, fmt.Errorf("kvstore: stat handoff source: %w", errStat)
	}
	if !info.Mode().IsRegular() {
		return MergeResult{}, ErrHandoffSourceInvalid
	}
	result, errMerge := store.MergeFrom(source)
	if errMerge != nil {
		return result, errMerge
	}
	log.WithFields(log.Fields{
		"file":    name,
		"copied":  result.Copied,
		"merged":  result.Merged,
		"skipped": result.Skipped,
		"expired": result.Expired,
	}).Info("kvstore: imported handoff snapshot")
	return result, nil
}
