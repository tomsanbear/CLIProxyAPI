package auth

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestSessionAffinityTombstonesSurviveKVHandoff(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func(name string) *kvstore.BoltStore {
		store, errOpen := kvstore.OpenBoltStore(filepath.Join(dir, name), kvstore.WithSweepInterval(0))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore(%s) error = %v", name, errOpen)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	put := func(store *kvstore.BoltStore, key string, tomb persistedSessionAffinityRelease, ttl time.Duration) {
		raw, errMarshal := json.Marshal(tomb)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		if _, errSet := store.KVSet(ctx, key, raw, kvstore.KVSetOptions{EX: ttl}); errSet != nil {
			t.Fatal(errSet)
		}
	}
	get := func(store *kvstore.BoltStore, key string) persistedSessionAffinityRelease {
		raw, found, errGet := store.KVGet(ctx, key)
		if errGet != nil || !found {
			t.Fatalf("KVGet(%s) = %v, %v", key, found, errGet)
		}
		var tomb persistedSessionAffinityRelease
		if errUnmarshal := json.Unmarshal(raw, &tomb); errUnmarshal != nil {
			t.Fatal(errUnmarshal)
		}
		return tomb
	}

	src := open("old.db")
	dst := open("new.db")
	onlyOld := sessionAffinityAuthReleaseKVKey("auth-a")
	both := sessionAffinityAuthReleaseKVKey("auth-b")
	session := sessionAffinitySessionReleaseKVKey("session-1")

	put(src, onlyOld, persistedSessionAffinityRelease{ReleasedAt: 100}, time.Hour)
	put(src, session, persistedSessionAffinityRelease{ReleasedAt: 300}, time.Hour)
	// Each instance released auth-b differently; the local tombstone expires later.
	put(src, both, persistedSessionAffinityRelease{ReleasedAt: 500, UnprotectedReleasedAt: 50}, 30*time.Minute)
	put(dst, both, persistedSessionAffinityRelease{UnprotectedReleasedAt: 400}, time.Hour)

	snapshot := filepath.Join(dir, "snap.db")
	if _, errExport := src.ExportTo(snapshot); errExport != nil {
		t.Fatalf("ExportTo() error = %v", errExport)
	}
	result, errMerge := dst.MergeFrom(snapshot)
	if errMerge != nil {
		t.Fatalf("MergeFrom() error = %v", errMerge)
	}
	if want := (kvstore.MergeResult{Copied: 2, Merged: 1}); result != want {
		t.Fatalf("MergeFrom() = %+v, want %+v", result, want)
	}
	if got := get(dst, onlyOld); got != (persistedSessionAffinityRelease{ReleasedAt: 100}) {
		t.Fatalf("auth-a tombstone = %+v", got)
	}
	if got := get(dst, session); got != (persistedSessionAffinityRelease{ReleasedAt: 300}) {
		t.Fatalf("session tombstone = %+v", got)
	}
	if got := get(dst, both); got != (persistedSessionAffinityRelease{ReleasedAt: 500, UnprotectedReleasedAt: 400}) {
		t.Fatalf("auth-b tombstone = %+v, want both releases kept", got)
	}
	if ttl, exists, errTTL := dst.KVTTL(ctx, both); errTTL != nil || !exists || ttl <= 30*time.Minute {
		t.Fatalf("auth-b tombstone ttl = %v, %v, %v; want the later expiry", ttl, exists, errTTL)
	}

	again, errAgain := dst.MergeFrom(snapshot)
	if errAgain != nil {
		t.Fatalf("second MergeFrom() error = %v", errAgain)
	}
	if want := (kvstore.MergeResult{Skipped: 3}); again != want {
		t.Fatalf("second MergeFrom() = %+v, want %+v", again, want)
	}
}
