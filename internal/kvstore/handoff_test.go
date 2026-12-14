package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"go.etcd.io/bbolt"
)

// handoffClock is shared by both stores of a test: two instances on one host
// see the same wall clock, which is what makes absolute expiries portable.
type handoffClock struct {
	mu  sync.Mutex
	now time.Time
}

func newHandoffClock() *handoffClock {
	return &handoffClock{now: time.Unix(1_800_000_000, 0).UTC()}
}

func (c *handoffClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *handoffClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func openHandoffStore(t *testing.T, path string, clock *handoffClock, opts ...BoltStoreOption) *BoltStore {
	t.Helper()
	all := []BoltStoreOption{WithSweepInterval(0)}
	if clock != nil {
		all = append(all, WithNowFunc(clock.Now))
	}
	store, errOpen := OpenBoltStore(path, append(all, opts...)...)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(%q) error = %v", path, errOpen)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func mustSet(t *testing.T, store *BoltStore, key, value string, opts KVSetOptions) {
	t.Helper()
	if written, errSet := store.KVSet(context.Background(), key, []byte(value), opts); errSet != nil || !written {
		t.Fatalf("KVSet(%q) = %v, %v", key, written, errSet)
	}
}

func expectValueTTL(t *testing.T, store *BoltStore, key, wantValue string, wantTTL time.Duration) {
	t.Helper()
	ctx := context.Background()
	got, found, errGet := store.KVGet(ctx, key)
	if errGet != nil || !found || string(got) != wantValue {
		t.Fatalf("KVGet(%q) = %q, %v, %v; want %q", key, got, found, errGet, wantValue)
	}
	ttl, exists, errTTL := store.KVTTL(ctx, key)
	if errTTL != nil || !exists || ttl != wantTTL {
		t.Fatalf("KVTTL(%q) = %v, %v, %v; want %v", key, ttl, exists, errTTL, wantTTL)
	}
}

func rawSnapshot(t *testing.T, store *BoltStore) map[string]string {
	t.Helper()
	out := make(map[string]string)
	if errView := store.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(boltKVBucket).ForEach(func(k, v []byte) error {
			out[string(k)] = string(v)
			return nil
		})
	}); errView != nil {
		t.Fatalf("raw snapshot: %v", errView)
	}
	return out
}

func exportForTest(t *testing.T, store *BoltStore, name string) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), name)
	size, errExport := store.ExportTo(target)
	if errExport != nil {
		t.Fatalf("ExportTo(%q) error = %v", target, errExport)
	}
	info, errStat := os.Stat(target)
	if errStat != nil || info.Size() != size {
		t.Fatalf("exported file stat = %v, %v; want size %d", info, errStat, size)
	}
	return target
}

func TestHandoffRoundTripPreservesValuesAndRemainingTTL(t *testing.T) {
	clock := newHandoffClock()
	dir := t.TempDir()
	// The old instance runs in periodic mode, whose file carries no freelist.
	src := openHandoffStore(t, filepath.Join(dir, "old.db"), clock, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(0))
	dst := openHandoffStore(t, filepath.Join(dir, "new.db"), clock)

	mustSet(t, src, "claude:thread-auth:v1:a:b", "auth-1", KVSetOptions{EX: time.Minute})
	mustSet(t, src, "affinity:v1:scope:key", `{"auth_id":"auth-2"}`, KVSetOptions{EX: time.Hour})
	mustSet(t, src, "plain", "forever", KVSetOptions{})
	mustSet(t, src, "empty", "", KVSetOptions{EX: time.Hour})
	mustSet(t, src, "short", "gone", KVSetOptions{PX: 1500 * time.Millisecond})
	clock.Advance(10 * time.Second)

	snapshot := exportForTest(t, src, "snap.db")
	result, errMerge := dst.MergeFrom(snapshot)
	if errMerge != nil {
		t.Fatalf("MergeFrom() error = %v", errMerge)
	}
	if want := (MergeResult{Copied: 4, Expired: 1}); result != want {
		t.Fatalf("MergeFrom() = %+v, want %+v", result, want)
	}
	expectValueTTL(t, dst, "claude:thread-auth:v1:a:b", "auth-1", 50*time.Second)
	expectValueTTL(t, dst, "affinity:v1:scope:key", `{"auth_id":"auth-2"}`, time.Hour-10*time.Second)
	expectValueTTL(t, dst, "plain", "forever", 0)
	expectValueTTL(t, dst, "empty", "", time.Hour-10*time.Second)
	if _, found, _ := dst.KVGet(context.Background(), "short"); found {
		t.Fatal("expired source entry was imported")
	}
	if _, present := rawSnapshot(t, dst)["short"]; present {
		t.Fatal("expired source entry was written")
	}

	// The closed store file of an exited instance merges the same way.
	mustSet(t, src, "late", "after-export", KVSetOptions{EX: time.Hour})
	if errClose := src.Close(); errClose != nil {
		t.Fatalf("Close() error = %v", errClose)
	}
	result, errMerge = dst.MergeFrom(src.Path())
	if errMerge != nil {
		t.Fatalf("MergeFrom(closed store) error = %v", errMerge)
	}
	if want := (MergeResult{Copied: 1, Skipped: 4, Expired: 1}); result != want {
		t.Fatalf("MergeFrom(closed store) = %+v, want %+v", result, want)
	}
	expectValueTTL(t, dst, "late", "after-export", time.Hour)
}

func TestHandoffMergePrecedenceAndIdempotence(t *testing.T) {
	clock := newHandoffClock()
	dir := t.TempDir()
	src := openHandoffStore(t, filepath.Join(dir, "old.db"), clock)
	dst := openHandoffStore(t, filepath.Join(dir, "new.db"), clock)

	mustSet(t, dst, "expired-local", "L", KVSetOptions{EX: time.Second})
	mustSet(t, src, "expired-source", "S", KVSetOptions{EX: time.Second})
	clock.Advance(2 * time.Second)

	for key, opts := range map[string]KVSetOptions{
		"later-local":   {EX: 10 * time.Minute},
		"later-source":  {EX: time.Hour},
		"absent":        {EX: time.Hour},
		"expired-local": {EX: time.Hour},
		"noexp-source":  {},
		"noexp-local":   {EX: time.Hour},
		"noexp-both":    {},
		"tie":           {EX: time.Hour},
	} {
		mustSet(t, src, key, "S", opts)
	}
	for key, opts := range map[string]KVSetOptions{
		"later-local":  {EX: time.Hour},
		"later-source": {EX: 10 * time.Minute},
		"noexp-source": {EX: time.Hour},
		"noexp-local":  {},
		"noexp-both":   {},
		"tie":          {EX: time.Hour},
	} {
		mustSet(t, dst, key, "L", opts)
	}
	clock.Advance(time.Second)

	snapshot := exportForTest(t, src, "snap.db")
	result, errMerge := dst.MergeFrom(snapshot)
	if errMerge != nil {
		t.Fatalf("MergeFrom() error = %v", errMerge)
	}
	if want := (MergeResult{Copied: 4, Skipped: 4, Expired: 1}); result != want {
		t.Fatalf("MergeFrom() = %+v, want %+v", result, want)
	}
	expectValueTTL(t, dst, "later-local", "L", time.Hour-time.Second)
	expectValueTTL(t, dst, "later-source", "S", time.Hour-time.Second)
	expectValueTTL(t, dst, "absent", "S", time.Hour-time.Second)
	expectValueTTL(t, dst, "expired-local", "S", time.Hour-time.Second)
	// An entry without an expiry never expires, so it outlasts any finite one.
	expectValueTTL(t, dst, "noexp-source", "S", 0)
	expectValueTTL(t, dst, "noexp-local", "L", 0)
	// Ties keep the local entry.
	expectValueTTL(t, dst, "noexp-both", "L", 0)
	expectValueTTL(t, dst, "tie", "L", time.Hour-time.Second)
	if _, found, _ := dst.KVGet(context.Background(), "expired-source"); found {
		t.Fatal("expired source entry was imported")
	}

	before := rawSnapshot(t, dst)
	again, errAgain := dst.MergeFrom(snapshot)
	if errAgain != nil {
		t.Fatalf("second MergeFrom() error = %v", errAgain)
	}
	if want := (MergeResult{Skipped: 8, Expired: 1}); again != want {
		t.Fatalf("second MergeFrom() = %+v, want %+v", again, want)
	}
	after := rawSnapshot(t, dst)
	if len(before) != len(after) {
		t.Fatalf("second merge changed the key set: %d -> %d keys", len(before), len(after))
	}
	for key, raw := range before {
		if after[key] != raw {
			t.Fatalf("second merge changed %q", key)
		}
	}
}

var registerHandoffTestMerge sync.Once

const handoffTestMaxPrefix = "handoff-test-max:"

// maxIntMerge keeps the larger of two base-10 integers, like a release tombstone.
func maxIntMerge(local, incoming []byte) ([]byte, bool) {
	a, errA := strconv.ParseInt(string(local), 10, 64)
	b, errB := strconv.ParseInt(string(incoming), 10, 64)
	if errA != nil || errB != nil {
		return nil, false
	}
	if a >= b {
		return local, true
	}
	return incoming, true
}

func TestHandoffRegisteredMergeCombinesLiveEntries(t *testing.T) {
	registerHandoffTestMerge.Do(func() { RegisterHandoffMerge(handoffTestMaxPrefix, maxIntMerge) })
	clock := newHandoffClock()
	dir := t.TempDir()
	src := openHandoffStore(t, filepath.Join(dir, "old.db"), clock)
	dst := openHandoffStore(t, filepath.Join(dir, "new.db"), clock)

	// Source value is larger but expires sooner: the value is merged, the later expiry kept.
	mustSet(t, src, handoffTestMaxPrefix+"value-from-source", "200", KVSetOptions{EX: 10 * time.Minute})
	mustSet(t, dst, handoffTestMaxPrefix+"value-from-source", "100", KVSetOptions{EX: time.Hour})
	// Local value is larger but expires sooner: only the expiry moves.
	mustSet(t, src, handoffTestMaxPrefix+"expiry-from-source", "100", KVSetOptions{EX: time.Hour})
	mustSet(t, dst, handoffTestMaxPrefix+"expiry-from-source", "200", KVSetOptions{EX: 10 * time.Minute})
	// Unparseable values fall back to the expiry rule.
	mustSet(t, src, handoffTestMaxPrefix+"fallback", "x", KVSetOptions{EX: time.Hour})
	mustSet(t, dst, handoffTestMaxPrefix+"fallback", "y", KVSetOptions{EX: 10 * time.Minute})

	snapshot := exportForTest(t, src, "snap.db")
	result, errMerge := dst.MergeFrom(snapshot)
	if errMerge != nil {
		t.Fatalf("MergeFrom() error = %v", errMerge)
	}
	if want := (MergeResult{Copied: 1, Merged: 2}); result != want {
		t.Fatalf("MergeFrom() = %+v, want %+v", result, want)
	}
	expectValueTTL(t, dst, handoffTestMaxPrefix+"value-from-source", "200", time.Hour)
	expectValueTTL(t, dst, handoffTestMaxPrefix+"expiry-from-source", "200", time.Hour)
	expectValueTTL(t, dst, handoffTestMaxPrefix+"fallback", "x", time.Hour)

	again, errAgain := dst.MergeFrom(snapshot)
	if errAgain != nil {
		t.Fatalf("second MergeFrom() error = %v", errAgain)
	}
	if want := (MergeResult{Skipped: 3}); again != want {
		t.Fatalf("second MergeFrom() = %+v, want %+v", again, want)
	}
}

func chunkSizes(total, size int) []int {
	var out []int
	for ; total > size; total -= size {
		out = append(out, size)
	}
	return append(out, total)
}

func TestHandoffMergeRunsInBoundedTransactions(t *testing.T) {
	prevEntries, prevBytes := handoffMergeChunkEntries, handoffMergeChunkBytes
	t.Cleanup(func() { handoffMergeChunkEntries, handoffMergeChunkBytes = prevEntries, prevBytes })

	dir := t.TempDir()
	src := openHandoffStore(t, filepath.Join(dir, "old.db"), nil)
	for i := 0; i < 95; i++ {
		mustSet(t, src, fmt.Sprintf("k:%03d", i), strings.Repeat("v", 100), KVSetOptions{EX: time.Hour})
	}
	snapshot := exportForTest(t, src, "snap.db")

	for _, tc := range []struct {
		name       string
		entries    int
		bytes      int
		wantChunks []int
	}{
		{name: "entries", entries: 10, bytes: 1 << 20, wantChunks: chunkSizes(95, 10)},
		// Each entry is 5 key bytes + 9 header bytes + 100 value bytes = 114 bytes.
		{name: "bytes", entries: 1000, bytes: 4 * 114, wantChunks: chunkSizes(95, 4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handoffMergeChunkEntries, handoffMergeChunkBytes = tc.entries, tc.bytes
			dst := openHandoffStore(t, filepath.Join(t.TempDir(), "new.db"), nil)
			var chunks []int
			dst.afterMergeChunk = func(entries int) {
				chunks = append(chunks, entries)
				// Request-path writes and reads proceed between chunks; this would
				// deadlock if the merge held one write transaction throughout.
				key := "request:" + strconv.Itoa(len(chunks))
				mustSet(t, dst, key, "live", KVSetOptions{EX: time.Hour})
				if _, found, errGet := dst.KVGet(context.Background(), key); errGet != nil || !found {
					t.Fatalf("KVGet(%q) during merge = %v, %v", key, found, errGet)
				}
			}
			result, errMerge := dst.MergeFrom(snapshot)
			if errMerge != nil {
				t.Fatalf("MergeFrom() error = %v", errMerge)
			}
			if result.Copied != 95 {
				t.Fatalf("MergeFrom() = %+v, want 95 copied", result)
			}
			if fmt.Sprint(chunks) != fmt.Sprint(tc.wantChunks) {
				t.Fatalf("chunks = %v, want %v", chunks, tc.wantChunks)
			}
		})
	}
}

func TestHandoffExportWhileWritingIsConsistent(t *testing.T) {
	dir := t.TempDir()
	src := openHandoffStore(t, filepath.Join(dir, "old.db"), nil)

	progress := make(chan int, 1)
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, errSet := src.KVSet(context.Background(), fmt.Sprintf("w:%06d", i), []byte(strconv.Itoa(i)), KVSetOptions{EX: time.Hour}); errSet != nil {
				done <- errSet
				return
			}
			if i == 200 {
				progress <- i
			}
		}
	}()
	<-progress
	target := filepath.Join(dir, "snap.db")
	_, errExport := src.ExportTo(target)
	close(stop)
	if errWriter := <-done; errWriter != nil {
		t.Fatalf("writer error = %v", errWriter)
	}
	if errExport != nil {
		t.Fatalf("ExportTo() error = %v", errExport)
	}

	snap, errOpen := bbolt.Open(target, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if errOpen != nil {
		t.Fatalf("open snapshot: %v", errOpen)
	}
	defer func() { _ = snap.Close() }()
	if errView := snap.View(func(tx *bbolt.Tx) error {
		var checkErrs []error
		for errCheck := range tx.Check() {
			checkErrs = append(checkErrs, errCheck)
		}
		if len(checkErrs) > 0 {
			return errors.Join(checkErrs...)
		}
		// Writes are sequential commits, so a consistent snapshot holds exactly a prefix of them.
		count := 0
		errEach := tx.Bucket(boltKVBucket).ForEach(func(k, v []byte) error {
			if want := fmt.Sprintf("w:%06d", count); string(k) != want {
				return fmt.Errorf("key %q at position %d, want %q", k, count, want)
			}
			if payload, _, _, errDecode := decodeEnvelope(v, 0); errDecode != nil || string(payload) != strconv.Itoa(count) {
				return fmt.Errorf("value of %q = %q, %v", k, payload, errDecode)
			}
			count++
			return nil
		})
		if errEach == nil && count < 201 {
			return fmt.Errorf("snapshot holds %d keys, want at least 201", count)
		}
		return errEach
	}); errView != nil {
		t.Fatalf("snapshot check: %v", errView)
	}
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		t.Fatal(errRead)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("temporary export file left behind: %s", entry.Name())
		}
	}
}

func TestHandoffMergeRejectsUnusableSources(t *testing.T) {
	dir := t.TempDir()
	dst := openHandoffStore(t, filepath.Join(dir, "new.db"), nil)

	if _, errMerge := dst.MergeFrom(filepath.Join(dir, "missing.db")); !errors.Is(errMerge, os.ErrNotExist) {
		t.Fatalf("missing source error = %v, want os.ErrNotExist", errMerge)
	}
	empty := filepath.Join(dir, "empty.db")
	if errWrite := os.WriteFile(empty, nil, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if _, errMerge := dst.MergeFrom(empty); !errors.Is(errMerge, ErrHandoffSourceInvalid) {
		t.Fatalf("empty source error = %v, want ErrHandoffSourceInvalid", errMerge)
	}
	garbage := filepath.Join(dir, "garbage.db")
	if errWrite := os.WriteFile(garbage, bytes.Repeat([]byte("not a bolt file "), 1024), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if _, errMerge := dst.MergeFrom(garbage); !errors.Is(errMerge, ErrHandoffSourceInvalid) {
		t.Fatalf("garbage source error = %v, want ErrHandoffSourceInvalid", errMerge)
	}
	if _, errMerge := dst.MergeFrom(dst.Path()); errMerge == nil {
		t.Fatal("merging the live store into itself succeeded")
	}
	if _, errExport := dst.ExportTo(dst.Path()); errExport == nil {
		t.Fatal("exporting over the live store succeeded")
	}

	// A store still open in a live process holds an exclusive lock.
	live := openHandoffStore(t, filepath.Join(dir, "live.db"), nil)
	if _, errMerge := dst.MergeFrom(live.Path()); !errors.Is(errMerge, ErrHandoffSourceLocked) {
		t.Fatalf("locked source error = %v, want ErrHandoffSourceLocked", errMerge)
	}
}

func TestValidateHandoffName(t *testing.T) {
	for _, name := range []string{"snap.db", "kv-2026-12-14T10.db", "A_b.c-9", strings.Repeat("a", 255)} {
		if errName := ValidateHandoffName(name); errName != nil {
			t.Fatalf("ValidateHandoffName(%q) = %v, want nil", name, errName)
		}
	}
	for _, name := range []string{"", ".", "..", "../kv.db", "a/b", `a\b`, "a..b", ".hidden", "x y", "ü.db", "a:b", strings.Repeat("a", 256)} {
		if errName := ValidateHandoffName(name); !errors.Is(errName, ErrHandoffInvalidName) {
			t.Fatalf("ValidateHandoffName(%q) = %v, want ErrHandoffInvalidName", name, errName)
		}
	}
}

func TestHandoffLocalExportImportThroughController(t *testing.T) {
	resetControllerForTest(t)
	dir := t.TempDir()

	if _, errExport := ExportLocal("snap.db"); !errors.Is(errExport, ErrHandoffDisabled) {
		t.Fatalf("ExportLocal() while disabled = %v, want ErrHandoffDisabled", errExport)
	}

	kvPath := filepath.Join(dir, "data", "kv.db")
	if errCfg := ConfigureLocal(true, kvPath); errCfg != nil {
		t.Fatalf("ConfigureLocal() error = %v", errCfg)
	}
	for _, name := range []string{"../kv.db", "a/b", ".."} {
		if _, errExport := ExportLocal(name); !errors.Is(errExport, ErrHandoffInvalidName) {
			t.Fatalf("ExportLocal(%q) = %v, want ErrHandoffInvalidName", name, errExport)
		}
		if _, errImport := ImportLocal(name); !errors.Is(errImport, ErrHandoffInvalidName) {
			t.Fatalf("ImportLocal(%q) = %v, want ErrHandoffInvalidName", name, errImport)
		}
	}

	client, _, _ := CurrentKVClient()
	if _, errSet := client.KVSet(context.Background(), "local", []byte("v"), KVSetOptions{EX: time.Hour}); errSet != nil {
		t.Fatal(errSet)
	}
	exported, errExport := ExportLocal("snap.db")
	if errExport != nil {
		t.Fatalf("ExportLocal() error = %v", errExport)
	}
	handoffDir := filepath.Join(dir, "data", "handoff")
	if exported.Path != filepath.Join(handoffDir, "snap.db") || exported.Size <= 0 {
		t.Fatalf("ExportLocal() = %+v", exported)
	}
	info, errStat := os.Stat(handoffDir)
	if errStat != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("handoff dir stat = %v, %v; want mode 0700", info, errStat)
	}

	// Another instance's store, exported into this instance's handoff directory.
	other := openHandoffStore(t, filepath.Join(dir, "other.db"), nil)
	mustSet(t, other, "remote", "w", KVSetOptions{EX: time.Hour})
	if _, errOther := other.ExportTo(filepath.Join(handoffDir, "other.db")); errOther != nil {
		t.Fatal(errOther)
	}
	result, errImport := ImportLocal("other.db")
	if errImport != nil || result != (MergeResult{Copied: 1}) {
		t.Fatalf("ImportLocal() = %+v, %v", result, errImport)
	}
	if got, found, _ := client.KVGet(context.Background(), "remote"); !found || string(got) != "w" {
		t.Fatalf("imported key = %q, %v", got, found)
	}
	if _, errImport := ImportLocal("missing.db"); !errors.Is(errImport, os.ErrNotExist) {
		t.Fatalf("ImportLocal(missing) = %v, want os.ErrNotExist", errImport)
	}

	RegisterHomeProvider(func() (KVClient, bool, error) { return nil, true, errors.New("home down") })
	if _, errExport := ExportLocal("snap.db"); !errors.Is(errExport, ErrHandoffRemoteKV) {
		t.Fatalf("ExportLocal() in home mode = %v, want ErrHandoffRemoteKV", errExport)
	}
	if _, errImport := ImportLocal("other.db"); !errors.Is(errImport, ErrHandoffRemoteKV) {
		t.Fatalf("ImportLocal() in home mode = %v, want ErrHandoffRemoteKV", errImport)
	}
	RegisterHomeProvider(nil)

	// A store that failed to open is unavailable rather than disabled.
	blocker := filepath.Join(dir, "blocker")
	if errWrite := os.WriteFile(blocker, nil, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	_ = ConfigureLocal(true, filepath.Join(blocker, "kv.db"))
	if _, errExport := ExportLocal("snap.db"); !errors.Is(errExport, ErrHandoffUnavailable) {
		t.Fatalf("ExportLocal() with failed store = %v, want ErrHandoffUnavailable", errExport)
	}
}
