package auth

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// These tests share the process-wide KV store, so none of them run in parallel.

const persistTestScope = "persist-test-scope"

func useSessionAffinityTestKV(t *testing.T) kvstore.KVClient {
	t.Helper()
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("ShutdownLocal() error = %v", errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "affinity.db")); errConfigure != nil {
		t.Fatalf("ConfigureLocal() error = %v", errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Errorf("ShutdownLocal() cleanup error = %v", errShutdown)
		}
	})
	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active || client == nil {
		t.Fatalf("CurrentKVClient() = (%v, %v, %v), want active local store", client, active, errClient)
	}
	return client
}

func persistTestOpts(sessionID string, extraHeaders ...string) cliproxyexecutor.Options {
	headers := http.Header{"X-Claude-Code-Session-Id": []string{sessionID}}
	for idx := 0; idx+1 < len(extraHeaders); idx += 2 {
		headers.Set(extraHeaders[idx], extraHeaders[idx+1])
	}
	return cliproxyexecutor.Options{
		Headers:  headers,
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: persistTestScope},
	}
}

func persistTestPick(t *testing.T, selector *SessionAffinitySelector, opts cliproxyexecutor.Options, auths []*Auth) *Auth {
	t.Helper()
	picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", opts, auths)
	if errPick != nil {
		t.Fatalf("Pick() error = %v", errPick)
	}
	if picked == nil {
		t.Fatal("Pick() returned nil")
	}
	return picked
}

func persistTestCacheKey(sessionID string) string {
	return sessionAffinityCacheKey("claude", "claude:"+sessionID, canonicalModelKey("claude-opus-5-5"), persistTestScope)
}

func newPersistTestSelector(t *testing.T, rebindOn string) *SessionAffinitySelector {
	t.Helper()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
		RebindOn: rebindOn,
	})
	t.Cleanup(selector.Stop)
	return selector
}

// bindPersistTestSession binds sessionID to auths[1] on a fresh selector, so a
// cold round-robin selector would pick auths[0] for it instead.
func bindPersistTestSession(t *testing.T, rebindOn, sessionID string, auths []*Auth) (*SessionAffinitySelector, *Auth) {
	t.Helper()
	selector := newPersistTestSelector(t, rebindOn)
	warm := persistTestPick(t, selector, persistTestOpts(sessionID+"-warm"), auths)
	bound := persistTestPick(t, selector, persistTestOpts(sessionID), auths)
	if warm.ID != auths[0].ID || bound.ID != auths[1].ID {
		t.Fatalf("setup picks = (%q, %q), want (%q, %q)", warm.ID, bound.ID, auths[0].ID, auths[1].ID)
	}
	return selector, bound
}

func readPersistTestRecord(t *testing.T, client kvstore.KVClient, sessionID string) (persistedSessionBinding, bool) {
	t.Helper()
	key := persistTestCacheKey(sessionID)
	raw, found, errGet := client.KVGet(context.Background(), sessionAffinityBindingKVKey(persistTestScope, key))
	if errGet != nil {
		t.Fatalf("KVGet() error = %v", errGet)
	}
	if !found {
		return persistedSessionBinding{}, false
	}
	rec, ok := decodePersistedSessionBinding(raw, key)
	if !ok {
		t.Fatalf("persisted record %s does not decode", raw)
	}
	return rec, true
}

func forgetLocalAffinityReleases(authIDs ...string) {
	sessionAffinityReleases.Lock()
	defer sessionAffinityReleases.Unlock()
	for _, authID := range authIDs {
		delete(sessionAffinityReleases.auths, authID)
	}
}

func TestSessionAffinityPersistedBindingSurvivesNewSelector(t *testing.T) {
	client := useSessionAffinityTestKV(t)
	auths := []*Auth{{ID: "persist-new-a"}, {ID: "persist-new-b"}, {ID: "persist-new-c"}}

	first, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-new-session", auths)
	rec, found := readPersistTestRecord(t, client, "persist-new-session")
	if !found || rec.AuthID != bound.ID || rec.Provider != "claude" || rec.SessionID != "claude:persist-new-session" || rec.BoundAt == 0 {
		t.Fatalf("persisted record = %+v (found=%v), want auth %q", rec, found, bound.ID)
	}
	first.Stop()

	second := newPersistTestSelector(t, SessionAffinityRebindOnAny)
	if got := persistTestPick(t, second, persistTestOpts("persist-new-session"), auths); got.ID != bound.ID {
		t.Fatalf("restored Pick() = %q, want %q", got.ID, bound.ID)
	}
	if cold := persistTestPick(t, second, persistTestOpts("persist-new-cold"), auths); cold.ID != auths[0].ID {
		t.Fatalf("cold Pick() = %q, want round-robin head %q", cold.ID, auths[0].ID)
	}

	// Reusing the restored binding keeps the original record instead of rewriting it.
	again, _ := readPersistTestRecord(t, client, "persist-new-session")
	if again.BoundAt != rec.BoundAt {
		t.Fatalf("bound_at changed on reuse: %d -> %d", rec.BoundAt, again.BoundAt)
	}
}

func TestSessionAffinityRestoredParentBindingCarriesSubagent(t *testing.T) {
	useSessionAffinityTestKV(t)
	auths := []*Auth{{ID: "persist-sub-a"}, {ID: "persist-sub-b"}, {ID: "persist-sub-c"}}

	first, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-sub-session", auths)
	first.Stop()

	second := newPersistTestSelector(t, SessionAffinityRebindOnAny)
	subagent := persistTestOpts("persist-sub-session", "X-Claude-Code-Agent-Id", "worker")
	if got := persistTestPick(t, second, subagent, auths); got.ID != bound.ID {
		t.Fatalf("subagent Pick() after restart = %q, want parent's %q", got.ID, bound.ID)
	}
}

func TestSessionAffinityPersistedBindingIgnoredAfterRelease(t *testing.T) {
	client := useSessionAffinityTestKV(t)

	t.Run("auth released in this process", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-rel-a"}, {ID: "persist-rel-b"}, {ID: "persist-rel-c"}}
		first, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-rel-session", auths)
		first.InvalidateAuth(bound.ID)
		// Without the tombstone only the in-process release can reject the record.
		if _, errDel := client.KVDel(context.Background(), sessionAffinityAuthReleaseKVKey(bound.ID)); errDel != nil {
			t.Fatalf("KVDel() error = %v", errDel)
		}
		if _, found := readPersistTestRecord(t, client, "persist-rel-session"); !found {
			t.Fatal("stale record missing; the test would not exercise the release check")
		}

		second := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		if got := persistTestPick(t, second, persistTestOpts("persist-rel-session"), auths); got.ID == bound.ID {
			t.Fatalf("Pick() restored released auth %q", got.ID)
		}
	})

	t.Run("auth released by a previous process", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-handoff-a"}, {ID: "persist-handoff-b"}, {ID: "persist-handoff-c"}}
		first, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-handoff-session", auths)
		first.InvalidateAuth(bound.ID)
		forgetLocalAffinityReleases(bound.ID)

		second := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		if got := persistTestPick(t, second, persistTestOpts("persist-handoff-session"), auths); got.ID == bound.ID {
			t.Fatalf("Pick() restored auth %q released by the KV tombstone", got.ID)
		}
		authMark, _ := localSessionAffinityReleaseMarks(bound.ID, nil)
		if authMark.all == 0 {
			t.Fatal("KV tombstone was not adopted by the in-process release registry")
		}
	})

	t.Run("session released", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-sess-a"}, {ID: "persist-sess-b"}, {ID: "persist-sess-c"}}
		first, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-sess-session", auths)
		if res := first.InvalidateSession("persist-sess-session"); res.CacheRemoved == 0 {
			t.Fatalf("InvalidateSession() = %+v, want a removed binding", res)
		}

		second := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		if got := persistTestPick(t, second, persistTestOpts("persist-sess-session"), auths); got.ID == bound.ID {
			t.Fatalf("Pick() restored released session binding %q", got.ID)
		}
	})

	t.Run("binding made after the release is restored", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-after-a"}, {ID: "persist-after-b"}, {ID: "persist-after-c"}}
		const releasedAt = int64(1_000_000)
		sessionAffinityReleases.Lock()
		noteSessionAffinityReleaseLocked(sessionAffinityReleases.auths, "persist-after-b", sessionAffinityReleaseMark{all: releasedAt, expiresAt: time.Now().Add(time.Hour).UnixNano()}, 0)
		sessionAffinityReleases.Unlock()
		t.Cleanup(func() { forgetLocalAffinityReleases("persist-after-b") })

		writeRecord := func(sessionID string, boundAt int64) {
			key := persistTestCacheKey(sessionID)
			payload, errMarshal := json.Marshal(persistedSessionBinding{AuthID: "persist-after-b", Provider: "claude", CacheKey: key, SessionID: "claude:" + sessionID, BoundAt: boundAt})
			if errMarshal != nil {
				t.Fatalf("Marshal() error = %v", errMarshal)
			}
			if _, errSet := client.KVSet(context.Background(), sessionAffinityBindingKVKey(persistTestScope, key), payload, kvstore.KVSetOptions{EX: time.Hour}); errSet != nil {
				t.Fatalf("KVSet() error = %v", errSet)
			}
		}
		writeRecord("persist-after-at", releasedAt)
		writeRecord("persist-after-later", releasedAt+1)

		selector := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		if got := persistTestPick(t, selector, persistTestOpts("persist-after-at"), auths); got.ID == "persist-after-b" {
			t.Fatal("Pick() restored a record bound at the release time")
		}
		if got := persistTestPick(t, selector, persistTestOpts("persist-after-later"), auths); got.ID != "persist-after-b" {
			t.Fatalf("Pick() = %q, want record bound after the release restored to persist-after-b", got.ID)
		}
	})

	t.Run("failure that releases the binding deletes the record", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-fail-a"}, {ID: "persist-fail-b"}, {ID: "persist-fail-c"}}
		selector := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		persistTestPick(t, selector, persistTestOpts("persist-fail-session-warm"), auths)
		opts := persistTestOpts("persist-fail-session")
		bound := persistTestPick(t, selector, opts, auths)
		selector.OnResult(Result{
			AuthID:   bound.ID,
			Provider: "claude",
			Model:    "claude-opus-5-5",
			Error:    &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"},
			Options:  opts,
		})
		if rec, found := readPersistTestRecord(t, client, "persist-fail-session"); found {
			t.Fatalf("record %+v survived the failure that released its binding", rec)
		}
	})
}

func TestSessionAffinityRestoredBindingToUnavailableAuth(t *testing.T) {
	client := useSessionAffinityTestKV(t)

	t.Run("rebind-on any rebinds like a fresh binding", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-down-a"}, {ID: "persist-down-b"}, {ID: "persist-down-c"}}
		first, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-down-session", auths)
		first.Stop()

		cooling := []*Auth{auths[0], {ID: bound.ID, Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)}, auths[2]}
		second := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		opts := persistTestOpts("persist-down-session")
		got := persistTestPick(t, second, opts, cooling)
		if got.ID == bound.ID {
			t.Fatalf("Pick() returned unavailable auth %q", got.ID)
		}
		if !isCrossAccountFailoverMetadata(opts.Metadata) {
			t.Fatal("rebind from the restored binding is not marked as a cross-account failover")
		}
		if rec, _ := readPersistTestRecord(t, client, "persist-down-session"); rec.AuthID != got.ID {
			t.Fatalf("persisted auth = %q, want the new binding %q", rec.AuthID, got.ID)
		}
	})

	t.Run("rebind-on never refuses like a fresh binding", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-never-a"}, {ID: "persist-never-b"}, {ID: "persist-never-c"}}
		first, bound := bindPersistTestSession(t, SessionAffinityRebindOnNever, "persist-never-session", auths)
		cooling := []*Auth{auths[0], {ID: bound.ID, Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)}, auths[2]}
		_, errFresh := first.Pick(context.Background(), "claude", "claude-opus-5-5", persistTestOpts("persist-never-session"), cooling)
		first.Stop()

		second := newPersistTestSelector(t, SessionAffinityRebindOnNever)
		_, errRestored := second.Pick(context.Background(), "claude", "claude-opus-5-5", persistTestOpts("persist-never-session"), cooling)
		var freshErr, restoredErr *Error
		if !errors.As(errFresh, &freshErr) || !errors.As(errRestored, &restoredErr) || freshErr.Code != restoredErr.Code {
			t.Fatalf("restored Pick() error = %v, want the fresh binding's error %v", errRestored, errFresh)
		}
	})

	t.Run("rebind-on never does not pin to a credential that no longer exists", func(t *testing.T) {
		auths := []*Auth{{ID: "persist-gone-a"}, {ID: "persist-gone-b"}, {ID: "persist-gone-c"}}
		first, bound := bindPersistTestSession(t, SessionAffinityRebindOnNever, "persist-gone-session", auths)
		first.Stop()

		remaining := []*Auth{auths[0], auths[2]}
		second := newPersistTestSelector(t, SessionAffinityRebindOnNever)
		if got := persistTestPick(t, second, persistTestOpts("persist-gone-session"), remaining); got.ID == bound.ID {
			t.Fatalf("Pick() returned removed auth %q", got.ID)
		}
	})
}

// failingKV fails every call the affinity persistence makes.
type failingKV struct {
	kvstore.KVClient
}

var errFailingKV = errors.New("kv unavailable")

func (failingKV) KVGet(context.Context, string) ([]byte, bool, error) {
	return nil, false, errFailingKV
}
func (failingKV) KVSet(context.Context, string, []byte, kvstore.KVSetOptions) (bool, error) {
	return false, errFailingKV
}
func (failingKV) KVDel(context.Context, ...string) (int64, error) { return 0, errFailingKV }
func (failingKV) KVExpire(context.Context, string, time.Duration) (bool, error) {
	return false, errFailingKV
}
func (failingKV) KVTTL(context.Context, string) (time.Duration, bool, error) {
	return 0, false, errFailingKV
}
func (failingKV) KVMGet(context.Context, ...string) ([][]byte, []bool, error) {
	return nil, nil, errFailingKV
}

func TestSessionAffinityKVErrorsDoNotSurface(t *testing.T) {
	for name, provider := range map[string]func() (kvstore.KVClient, bool, error){
		"failing client":     func() (kvstore.KVClient, bool, error) { return failingKV{}, true, nil },
		"unavailable client": func() (kvstore.KVClient, bool, error) { return nil, true, errFailingKV },
	} {
		t.Run(name, func(t *testing.T) {
			previous := kvstore.RegisterHomeProvider(provider)
			t.Cleanup(func() { kvstore.RegisterHomeProvider(previous) })

			auths := []*Auth{{ID: "persist-err-a"}, {ID: "persist-err-b"}, {ID: "persist-err-c"}}
			selector, bound := bindPersistTestSession(t, SessionAffinityRebindOnAny, "persist-err-session", auths)
			opts := persistTestOpts("persist-err-session")
			if got := persistTestPick(t, selector, opts, auths); got.ID != bound.ID {
				t.Fatalf("in-memory affinity broken by KV errors: got %q, want %q", got.ID, bound.ID)
			}
			selector.OnResult(Result{AuthID: bound.ID, Provider: "claude", Model: "claude-opus-5-5", Success: true, Options: opts})
			selector.OnResult(Result{AuthID: bound.ID, Provider: "claude", Model: "claude-opus-5-5", Error: &Error{HTTPStatus: http.StatusTooManyRequests}, Options: opts})
			selector.InvalidateSession("persist-err-session")
			selector.InvalidateAuth(bound.ID)
			forgetLocalAffinityReleases(bound.ID)

			fresh := newPersistTestSelector(t, SessionAffinityRebindOnAny)
			if got := persistTestPick(t, fresh, persistTestOpts("persist-err-other"), auths); got.ID != auths[0].ID {
				t.Fatalf("Pick() with failing KV = %q, want round-robin head %q", got.ID, auths[0].ID)
			}
		})
	}

	t.Run("corrupt or mismatched records", func(t *testing.T) {
		client := useSessionAffinityTestKV(t)
		auths := []*Auth{{ID: "persist-bad-a"}, {ID: "persist-bad-b"}, {ID: "persist-bad-c"}}
		corruptKey := sessionAffinityBindingKVKey(persistTestScope, persistTestCacheKey("persist-bad-corrupt"))
		if _, errSet := client.KVSet(context.Background(), corruptKey, []byte("{corrupt"), kvstore.KVSetOptions{EX: time.Hour}); errSet != nil {
			t.Fatalf("KVSet() error = %v", errSet)
		}
		mismatched, errMarshal := json.Marshal(persistedSessionBinding{AuthID: "persist-bad-c", Provider: "claude", CacheKey: "claude::someone-else::claude-opus-5-5", BoundAt: time.Now().UnixNano()})
		if errMarshal != nil {
			t.Fatalf("Marshal() error = %v", errMarshal)
		}
		mismatchedKey := sessionAffinityBindingKVKey(persistTestScope, persistTestCacheKey("persist-bad-mismatched"))
		if _, errSet := client.KVSet(context.Background(), mismatchedKey, mismatched, kvstore.KVSetOptions{EX: time.Hour}); errSet != nil {
			t.Fatalf("KVSet() error = %v", errSet)
		}

		selector := newPersistTestSelector(t, SessionAffinityRebindOnAny)
		if got := persistTestPick(t, selector, persistTestOpts("persist-bad-corrupt"), auths); got.ID != auths[0].ID {
			t.Fatalf("Pick() over a corrupt record = %q, want round-robin head %q", got.ID, auths[0].ID)
		}
		if got := persistTestPick(t, selector, persistTestOpts("persist-bad-mismatched"), auths); got.ID != auths[1].ID {
			t.Fatalf("Pick() over a mismatched record = %q, want round-robin successor %q", got.ID, auths[1].ID)
		}
		if rec, _ := readPersistTestRecord(t, client, "persist-bad-corrupt"); rec.AuthID != auths[0].ID {
			t.Fatalf("corrupt record not replaced by the new binding: %+v", rec)
		}
	})
}
