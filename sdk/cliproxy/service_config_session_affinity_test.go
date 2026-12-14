package cliproxy

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A routing config edit replaces the affinity selector; the replacement must
// restore active sessions from the KV store rather than start cold.
func TestApplyManagerConfigKeepsSessionAffinityAcrossRoutingChange(t *testing.T) {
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

	service := &Service{coreManager: coreauth.NewManager(nil, nil, nil)}
	apply := func(strategy string) coreauth.Selector {
		t.Helper()
		commit := configCommit{cfg: &internalconfig.Config{Routing: internalconfig.RoutingConfig{
			Strategy:        strategy,
			SessionAffinity: true,
		}}, sequence: 1}
		if !service.applyManagerConfig(context.Background(), commit) {
			t.Fatal("applyManagerConfig failed")
		}
		return service.coreManager.Selector()
	}
	auths := []*coreauth.Auth{{ID: "reload-a"}, {ID: "reload-b"}, {ID: "reload-c"}}
	pick := func(selector coreauth.Selector, sessionID string) string {
		t.Helper()
		opts := cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": []string{sessionID}}}
		picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", opts, auths)
		if errPick != nil || picked == nil {
			t.Fatalf("Pick(%q) = (%v, %v)", sessionID, picked, errPick)
		}
		return picked.ID
	}

	before := apply("round-robin")
	pick(before, "reload-warm")
	bound := pick(before, "reload-session")
	if bound != "reload-b" {
		t.Fatalf("setup bound %q, want reload-b", bound)
	}

	after := apply("fill-first")
	if after == before {
		t.Fatal("routing change did not replace the selector")
	}
	if cold := pick(after, "reload-cold"); cold != "reload-a" {
		t.Fatalf("fill-first cold Pick() = %q, want reload-a", cold)
	}
	if got := pick(after, "reload-session"); got != bound {
		t.Fatalf("Pick() after routing change = %q, want %q", got, bound)
	}
}
