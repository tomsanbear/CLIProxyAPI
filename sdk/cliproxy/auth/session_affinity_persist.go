package auth

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

// Session-affinity bindings are persisted in the KV store as a best-effort
// read-through behind SessionCache, so a restart or a selector rebuild keeps
// every active session on the credential it was using. The KV store is only a
// hint: a restored binding is seeded into the cache through the same guarded
// setter a fresh selection uses, and Pick then applies its normal availability
// and rebind checks. Every KV failure falls back to the in-memory behaviour.
//
// Records are self-contained (wall-clock times, stable credential IDs, the full
// cache key) so a KV store handed to another process restores the same way.

const (
	sessionAffinityKVPrefix               = "affinity:v1:"
	sessionAffinityAuthReleaseKVPrefix    = sessionAffinityKVPrefix + "released-auth:"
	sessionAffinitySessionReleaseKVPrefix = sessionAffinityKVPrefix + "released-session:"
	// A persisted TTL is extended only once a tenth of it has elapsed, which bounds
	// the write rate per active binding without the store's own refresh threshold.
	sessionAffinityKVRefreshDivisor = 10
)

// persistedSessionBinding is the KV value of one SessionCache key.
type persistedSessionBinding struct {
	AuthID       string `json:"auth_id"`
	Provider     string `json:"provider"`
	CacheKey     string `json:"cache_key"`
	SessionID    string `json:"session_id"`
	CrossAccount bool   `json:"cross_account"`
	// BoundAt is the wall-clock selection time in Unix nanoseconds. A record bound
	// at or before a release of its credential or session is never restored.
	BoundAt int64 `json:"bound_at"`
}

func (p persistedSessionBinding) sameBinding(other persistedSessionBinding) bool {
	return p.AuthID == other.AuthID && p.Provider == other.Provider && p.CacheKey == other.CacheKey &&
		p.SessionID == other.SessionID && p.CrossAccount == other.CrossAccount
}

// persistedSessionAffinityRelease is the KV tombstone of a released credential or session.
type persistedSessionAffinityRelease struct {
	ReleasedAt            int64 `json:"released_at,omitempty"`
	UnprotectedReleasedAt int64 `json:"unprotected_released_at,omitempty"`
}

// sessionAffinityReleaseMark records when bindings stopped being valid, in Unix nanoseconds.
type sessionAffinityReleaseMark struct {
	all         int64
	unprotected int64
	expiresAt   int64
}

func (m sessionAffinityReleaseMark) merge(other sessionAffinityReleaseMark) sessionAffinityReleaseMark {
	m.all = max(m.all, other.all)
	m.unprotected = max(m.unprotected, other.unprotected)
	m.expiresAt = max(m.expiresAt, other.expiresAt)
	return m
}

// sessionAffinityReleases is process-wide so a selector rebuilt by a routing
// config reload still honours releases recorded by its predecessor.
var sessionAffinityReleases = struct {
	sync.Mutex
	auths    map[string]sessionAffinityReleaseMark
	sessions map[string]sessionAffinityReleaseMark
}{
	auths:    make(map[string]sessionAffinityReleaseMark),
	sessions: make(map[string]sessionAffinityReleaseMark),
}

// noteSessionAffinityReleaseLocked merges mark into marks[id] and prunes marks
// that have outlived every binding they could reject. It returns the merged mark.
func noteSessionAffinityReleaseLocked(marks map[string]sessionAffinityReleaseMark, id string, mark sessionAffinityReleaseMark, now int64) sessionAffinityReleaseMark {
	for key, existing := range marks {
		if existing.expiresAt <= now {
			delete(marks, key)
		}
	}
	merged := marks[id].merge(mark)
	marks[id] = merged
	return merged
}

func localSessionAffinityReleaseMarks(authID string, sessionIDs []string) (sessionAffinityReleaseMark, sessionAffinityReleaseMark) {
	sessionAffinityReleases.Lock()
	defer sessionAffinityReleases.Unlock()
	authMark := sessionAffinityReleases.auths[authID]
	var sessionMark sessionAffinityReleaseMark
	for _, sid := range sessionIDs {
		sessionMark = sessionMark.merge(sessionAffinityReleases.sessions[sid])
	}
	return authMark, sessionMark
}

func currentSessionAffinityKV() kvstore.KVClient {
	client, kvMode, errClient := kvstore.CurrentKVClient()
	if !kvMode || errClient != nil || client == nil {
		return nil
	}
	return client
}

func sessionAffinityBindingKVKey(callerScope, cacheKey string) string {
	return sessionAffinityKVPrefix + kvstore.HashKeyPart(callerScope) + ":" + kvstore.HashKeyPart(cacheKey)
}

func sessionAffinityAuthReleaseKVKey(authID string) string {
	return sessionAffinityAuthReleaseKVPrefix + kvstore.HashKeyPart(authID)
}

func sessionAffinitySessionReleaseKVKey(sessionID string) string {
	return sessionAffinitySessionReleaseKVPrefix + kvstore.HashKeyPart(sessionID)
}

func decodePersistedSessionBinding(raw []byte, cacheKey string) (persistedSessionBinding, bool) {
	var rec persistedSessionBinding
	if errUnmarshal := json.Unmarshal(raw, &rec); errUnmarshal != nil {
		return persistedSessionBinding{}, false
	}
	rec.AuthID = strings.TrimSpace(rec.AuthID)
	if rec.AuthID == "" || rec.Provider == "" || rec.CacheKey != cacheKey {
		return persistedSessionBinding{}, false
	}
	return rec, true
}

func (s *SessionAffinitySelector) sessionAffinityTTL() time.Duration {
	if s != nil && s.cache != nil && s.cache.ttl > 0 {
		return s.cache.ttl
	}
	return time.Hour
}

// persistedBindingReleased reports whether rec was bound at or before a release
// that applies to it, so restoring it would undo that release.
func (s *SessionAffinitySelector) persistedBindingReleased(rec persistedSessionBinding, authMark, sessionMark sessionAffinityReleaseMark) bool {
	if authMark.all != 0 && rec.BoundAt <= authMark.all {
		return true
	}
	if authMark.unprotected != 0 && rec.BoundAt <= authMark.unprotected &&
		!s.isPerModelRebindNever(sessionAffinityCacheKeyModel(rec.CacheKey)) {
		return true
	}
	return sessionMark.all != 0 && rec.BoundAt <= sessionMark.all
}

// sessionBindingRestorer carries the request state Pick needs to restore a
// persisted binding on a cache miss.
type sessionBindingRestorer struct {
	s           *SessionAffinitySelector
	ctx         context.Context
	auths       []*Auth
	model       string
	callerScope string
	isAG        bool
	startEpoch  uint64
}

func (s *SessionAffinitySelector) sessionBindingRestorer(ctx context.Context, auths []*Auth, model, callerScope string, isAG bool, startEpoch uint64) sessionBindingRestorer {
	return sessionBindingRestorer{s: s, ctx: ctx, auths: auths, model: model, callerScope: callerScope, isAG: isAG, startEpoch: startEpoch}
}

// explicitAffinityBinding runs the normal lookup and, when it misses, restores
// the persisted binding for key and runs the same lookup again.
func (r sessionBindingRestorer) explicitAffinityBinding(sessionID, key string, agProviders map[string]struct{}, preferExactModel bool) (string, []string, string, string, bool, bool) {
	canonical, aliases, authID, boundProvider, crossAccount, ok := r.s.explicitAffinityBinding(sessionID, key, r.callerScope, agProviders, true, preferExactModel)
	if ok || !r.restore(key, sessionID) {
		return canonical, aliases, authID, boundProvider, crossAccount, ok
	}
	return r.s.explicitAffinityBinding(sessionID, key, r.callerScope, agProviders, true, preferExactModel)
}

// refusesFailover mirrors the Pick conditions under which a bound credential that
// is not selectable produces an error instead of a rebind.
func (r sessionBindingRestorer) refusesFailover(rec persistedSessionBinding) bool {
	return r.s.rebindNeverForModel(r.model) || (r.isAG && rec.CrossAccount && isAntigravityBindingProvider(rec.Provider))
}

// knownAuth reports whether authID is a credential this request could use or
// that the manager reported as transiently unavailable.
func (r sessionBindingRestorer) knownAuth(authID string) bool {
	for _, candidate := range r.auths {
		if candidate != nil && candidate.ID == authID {
			return true
		}
	}
	_, transient := sessionAffinityTransientAuthIDsFromContext(r.ctx)[authID]
	return transient
}

// restore seeds the persisted binding for key into the cache. It must only be
// called after the normal lookup for key missed.
func (r sessionBindingRestorer) restore(key, sessionID string) bool {
	s := r.s
	if s == nil || s.cache == nil || key == "" || sessionID == "" {
		return false
	}
	client := currentSessionAffinityKV()
	if client == nil {
		return false
	}
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	entry := selectorLogEntry(ctx)
	raw, found, errGet := client.KVGet(ctx, sessionAffinityBindingKVKey(r.callerScope, key))
	if errGet != nil {
		entry.Debugf("session-affinity: kv restore skipped, read failed: %v", errGet)
		return false
	}
	if !found {
		return false
	}
	rec, ok := decodePersistedSessionBinding(raw, key)
	if !ok {
		return false
	}
	canonical := rec.SessionID
	if canonical == "" {
		canonical = sessionID
	}
	sessionIDs := mergeSessionAliases(nil, canonical, sessionID)
	authMark, sessionMark, okMarks := s.sessionAffinityReleaseMarks(ctx, client, rec.AuthID, sessionIDs)
	if !okMarks {
		return false
	}
	if s.persistedBindingReleased(rec, authMark, sessionMark) {
		entry.Debugf("session-affinity: kv binding released since it was bound, not restored | session=%s auth=%s", truncateSessionID(sessionID), rec.AuthID)
		return false
	}
	if r.refusesFailover(rec) && !r.knownAuth(rec.AuthID) {
		// A credential deleted while the process was down would otherwise pin the
		// session to an error until the binding expires.
		entry.Debugf("session-affinity: kv binding names an unknown credential under a no-failover policy, not restored | session=%s auth=%s", truncateSessionID(sessionID), rec.AuthID)
		return false
	}
	restored := s.cache.setSessionAliasesPreserveForeignOwnersIfEpoch(rec.AuthID, rec.Provider, canonical, key, rec.CrossAccount, []string{key}, map[string]string{key: sessionID}, nil, r.startEpoch, sessionIDs, r.callerScope)
	if restored {
		entry.Infof("session-affinity: restored binding from kv | session=%s auth=%s provider=%s", truncateSessionID(sessionID), rec.AuthID, rec.Provider)
	}
	return restored
}

// sessionAffinityReleaseMarks merges in-process releases with the KV tombstones
// for authID and sessionIDs. Tombstones found in KV are adopted locally so later
// writes do not keep a record they would reject. It reports false when the
// tombstones cannot be read, in which case nothing is restored.
func (s *SessionAffinitySelector) sessionAffinityReleaseMarks(ctx context.Context, client kvstore.KVClient, authID string, sessionIDs []string) (sessionAffinityReleaseMark, sessionAffinityReleaseMark, bool) {
	keys := make([]string, 0, 1+len(sessionIDs))
	keys = append(keys, sessionAffinityAuthReleaseKVKey(authID))
	for _, sid := range sessionIDs {
		keys = append(keys, sessionAffinitySessionReleaseKVKey(sid))
	}
	values, found, errGet := client.KVMGet(ctx, keys...)
	if errGet != nil || len(values) != len(keys) || len(found) != len(keys) {
		selectorLogEntry(ctx).Debugf("session-affinity: kv restore skipped, release read failed: %v", errGet)
		return sessionAffinityReleaseMark{}, sessionAffinityReleaseMark{}, false
	}
	now := time.Now().UnixNano()
	expiresAt := now + int64(s.sessionAffinityTTL())
	sessionAffinityReleases.Lock()
	for idx := range keys {
		if !found[idx] {
			continue
		}
		var tomb persistedSessionAffinityRelease
		if errUnmarshal := json.Unmarshal(values[idx], &tomb); errUnmarshal != nil {
			continue
		}
		mark := sessionAffinityReleaseMark{all: tomb.ReleasedAt, unprotected: tomb.UnprotectedReleasedAt, expiresAt: expiresAt}
		if idx == 0 {
			noteSessionAffinityReleaseLocked(sessionAffinityReleases.auths, authID, mark, now)
		} else {
			noteSessionAffinityReleaseLocked(sessionAffinityReleases.sessions, sessionIDs[idx-1], mark, now)
		}
	}
	sessionAffinityReleases.Unlock()
	authMark, sessionMark := localSessionAffinityReleaseMarks(authID, sessionIDs)
	return authMark, sessionMark, true
}

// persistSessionBindings writes the cache bindings of keySessionIDs (cache key
// to the session ID it was looked up by) to KV after Pick selected authID. An
// unchanged record keeps its original bound_at and only has its TTL extended, so
// a reused binding costs reads rather than writes.
func (s *SessionAffinitySelector) persistSessionBindings(ctx context.Context, callerScope, authID string, boundAt time.Time, keySessionIDs map[string]string) {
	if s == nil || s.cache == nil || authID == "" || len(keySessionIDs) == 0 {
		return
	}
	client := currentSessionAffinityKV()
	if client == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	entry := selectorLogEntry(ctx)
	ttl := s.sessionAffinityTTL()
	for key, keySessionID := range keySessionIDs {
		canonical, _, boundAuthID, boundProvider, crossAccount, ok := s.cache.peekWithBindingProvider(key)
		if !ok || boundAuthID != authID || boundProvider == "" {
			continue
		}
		rec := persistedSessionBinding{
			AuthID:       authID,
			Provider:     boundProvider,
			CacheKey:     key,
			SessionID:    canonical,
			CrossAccount: crossAccount,
			BoundAt:      boundAt.UnixNano(),
		}
		kvKey := sessionAffinityBindingKVKey(callerScope, key)
		raw, found, errGet := client.KVGet(ctx, kvKey)
		if errGet != nil {
			entry.Debugf("session-affinity: kv persist skipped, read failed: %v", errGet)
			continue
		}
		if found {
			if existing, okExisting := decodePersistedSessionBinding(raw, key); okExisting && existing.sameBinding(rec) {
				authMark, sessionMark := localSessionAffinityReleaseMarks(existing.AuthID, mergeSessionAliases(nil, existing.SessionID, keySessionID))
				if !s.persistedBindingReleased(existing, authMark, sessionMark) {
					refreshSessionAffinityKVTTL(ctx, client, kvKey, ttl)
					continue
				}
			}
		}
		payload, errMarshal := json.Marshal(rec)
		if errMarshal != nil {
			continue
		}
		if _, errSet := client.KVSet(ctx, kvKey, payload, kvstore.KVSetOptions{EX: ttl}); errSet != nil {
			entry.Debugf("session-affinity: kv persist failed: %v", errSet)
		}
	}
}

func refreshSessionAffinityKVTTL(ctx context.Context, client kvstore.KVClient, kvKey string, ttl time.Duration) {
	remaining, exists, errTTL := client.KVTTL(ctx, kvKey)
	if errTTL != nil || !exists || remaining <= 0 || ttl-remaining < ttl/sessionAffinityKVRefreshDivisor {
		return
	}
	if _, errExpire := client.KVExpire(ctx, kvKey, ttl); errExpire != nil {
		selectorLogEntry(ctx).Debugf("session-affinity: kv ttl refresh failed: %v", errExpire)
	}
}

// compareAndDeleteSessionBinding releases key from the cache when it is bound to
// authID and then drops its persisted record, so a restart cannot undo the release.
func (s *SessionAffinitySelector) compareAndDeleteSessionBinding(callerScope, key, authID string) {
	if s == nil || s.cache == nil || !s.cache.CompareAndDelete(key, authID) {
		return
	}
	client := currentSessionAffinityKV()
	if client == nil {
		return
	}
	if _, errDel := client.KVDel(context.Background(), sessionAffinityBindingKVKey(callerScope, key)); errDel != nil {
		selectorLogEntry(nil).Debugf("session-affinity: kv delete failed: %v", errDel)
	}
}

// recordAuthAffinityRelease marks every binding of authID bound until now as
// released. unprotectedOnly limits the release to models without rebind-on: never.
func (s *SessionAffinitySelector) recordAuthAffinityRelease(authID string, unprotectedOnly bool) {
	if s == nil || authID == "" {
		return
	}
	ttl := s.sessionAffinityTTL()
	now := time.Now().UnixNano()
	mark := sessionAffinityReleaseMark{expiresAt: now + int64(ttl)}
	if unprotectedOnly {
		mark.unprotected = now
	} else {
		mark.all = now
	}
	sessionAffinityReleases.Lock()
	merged := noteSessionAffinityReleaseLocked(sessionAffinityReleases.auths, authID, mark, now)
	sessionAffinityReleases.Unlock()
	writeSessionAffinityRelease(sessionAffinityAuthReleaseKVKey(authID), merged, ttl)
}

// recordSessionAffinityRelease marks every binding owned by sessionIDs bound until now as released.
func (s *SessionAffinitySelector) recordSessionAffinityRelease(sessionIDs []string) {
	if s == nil || len(sessionIDs) == 0 {
		return
	}
	ttl := s.sessionAffinityTTL()
	now := time.Now().UnixNano()
	mark := sessionAffinityReleaseMark{all: now, expiresAt: now + int64(ttl)}
	merged := make([]sessionAffinityReleaseMark, len(sessionIDs))
	sessionAffinityReleases.Lock()
	for idx, sid := range sessionIDs {
		merged[idx] = noteSessionAffinityReleaseLocked(sessionAffinityReleases.sessions, sid, mark, now)
	}
	sessionAffinityReleases.Unlock()
	for idx, sid := range sessionIDs {
		writeSessionAffinityRelease(sessionAffinitySessionReleaseKVKey(sid), merged[idx], ttl)
	}
}

// writeSessionAffinityRelease stores mark as a tombstone, keeping any later
// release another process already recorded under the same key.
func writeSessionAffinityRelease(kvKey string, mark sessionAffinityReleaseMark, ttl time.Duration) {
	client := currentSessionAffinityKV()
	if client == nil {
		return
	}
	ctx := context.Background()
	entry := selectorLogEntry(ctx)
	tomb := persistedSessionAffinityRelease{ReleasedAt: mark.all, UnprotectedReleasedAt: mark.unprotected}
	raw, found, errGet := client.KVGet(ctx, kvKey)
	if errGet != nil {
		entry.Debugf("session-affinity: kv release read failed: %v", errGet)
	} else if found {
		var existing persistedSessionAffinityRelease
		if errUnmarshal := json.Unmarshal(raw, &existing); errUnmarshal == nil {
			tomb.ReleasedAt = max(tomb.ReleasedAt, existing.ReleasedAt)
			tomb.UnprotectedReleasedAt = max(tomb.UnprotectedReleasedAt, existing.UnprotectedReleasedAt)
		}
	}
	payload, errMarshal := json.Marshal(tomb)
	if errMarshal != nil {
		return
	}
	if _, errSet := client.KVSet(ctx, kvKey, payload, kvstore.KVSetOptions{EX: ttl}); errSet != nil {
		entry.Debugf("session-affinity: kv release write failed: %v", errSet)
	}
}
