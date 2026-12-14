package auth

import (
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

// A KV handoff between two processes keeps the latest release of a credential or
// session from either side, the same max-merge writeSessionAffinityRelease applies
// within one store, so neither process's release is lost by keeping the other's
// tombstone whole.
func init() {
	kvstore.RegisterHandoffMerge(sessionAffinityAuthReleaseKVPrefix, mergeSessionAffinityReleaseTombstones)
	kvstore.RegisterHandoffMerge(sessionAffinitySessionReleaseKVPrefix, mergeSessionAffinityReleaseTombstones)
}

func mergeSessionAffinityReleaseTombstones(local, incoming []byte) ([]byte, bool) {
	var a, b persistedSessionAffinityRelease
	if json.Unmarshal(local, &a) != nil || json.Unmarshal(incoming, &b) != nil {
		return nil, false
	}
	merged := persistedSessionAffinityRelease{
		ReleasedAt:            max(a.ReleasedAt, b.ReleasedAt),
		UnprotectedReleasedAt: max(a.UnprotectedReleasedAt, b.UnprotectedReleasedAt),
	}
	if merged == a {
		return local, true
	}
	raw, errMarshal := json.Marshal(merged)
	if errMarshal != nil {
		return nil, false
	}
	return raw, true
}
