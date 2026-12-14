package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func resetKVHandoffController(t *testing.T) {
	t.Helper()
	_ = kvstore.ShutdownLocal()
	previous := kvstore.RegisterHomeProvider(nil)
	t.Cleanup(func() {
		_ = kvstore.ShutdownLocal()
		kvstore.RegisterHomeProvider(previous)
	})
}

func newKVHandoffRouter(t *testing.T) *gin.Engine {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, nil)
	router := gin.New()
	router.Use(h.Middleware())
	router.POST("/kv/handoff/export", h.ExportKVHandoff)
	router.POST("/kv/handoff/import", h.ImportKVHandoff)
	return router
}

func postKVHandoff(router *gin.Engine, path, body, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	return res
}

func TestKVHandoffExportImportEndpoints(t *testing.T) {
	resetKVHandoffController(t)
	router := newKVHandoffRouter(t)
	dir := t.TempDir()
	kvPath := filepath.Join(dir, "kv.db")
	if errCfg := kvstore.ConfigureLocal(true, kvPath); errCfg != nil {
		t.Fatal(errCfg)
	}
	client, _, _ := kvstore.CurrentKVClient()
	if _, errSet := client.KVSet(context.Background(), "local", []byte("v"), kvstore.KVSetOptions{EX: time.Hour}); errSet != nil {
		t.Fatal(errSet)
	}

	res := postKVHandoff(router, "/kv/handoff/export", `{"name":"snap-1.db"}`, "test-management-key")
	if res.Code != http.StatusOK {
		t.Fatalf("export = %d %s", res.Code, res.Body)
	}
	var exported struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if errDecode := json.Unmarshal(res.Body.Bytes(), &exported); errDecode != nil {
		t.Fatal(errDecode)
	}
	handoffDir := filepath.Join(dir, "handoff")
	if exported.Name != "snap-1.db" || exported.Path != filepath.Join(handoffDir, "snap-1.db") || exported.Size <= 0 {
		t.Fatalf("export body = %s", res.Body)
	}
	if info, errStat := os.Stat(exported.Path); errStat != nil || info.Size() != exported.Size {
		t.Fatalf("exported file = %v, %v", info, errStat)
	}

	// The other instance's store, placed in this instance's handoff directory.
	other, errOpen := kvstore.OpenBoltStore(filepath.Join(dir, "other.db"), kvstore.WithSweepInterval(0))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() { _ = other.Close() })
	if _, errSet := other.KVSet(context.Background(), "remote", []byte("w"), kvstore.KVSetOptions{EX: time.Hour}); errSet != nil {
		t.Fatal(errSet)
	}
	if _, errExport := other.ExportTo(filepath.Join(handoffDir, "other.db")); errExport != nil {
		t.Fatal(errExport)
	}
	res = postKVHandoff(router, "/kv/handoff/import", `{"name":"other.db"}`, "test-management-key")
	if res.Code != http.StatusOK || res.Body.String() != `{"copied":1,"expired":0,"merged":0,"name":"other.db","skipped":0}` {
		t.Fatalf("import = %d %s", res.Code, res.Body)
	}
	if got, found, _ := client.KVGet(context.Background(), "remote"); !found || string(got) != "w" {
		t.Fatalf("imported key = %q, %v", got, found)
	}

	for _, tc := range []struct {
		path string
		body string
		want int
	}{
		{path: "/kv/handoff/import", body: `{"name":"missing.db"}`, want: http.StatusNotFound},
		{path: "/kv/handoff/import", body: `{"name":"../kv.db"}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `{"name":"../kv.db"}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `{"name":"sub/snap.db"}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `{"name":".."}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `{"name":"a b"}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `{"name":""}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `{}`, want: http.StatusBadRequest},
		{path: "/kv/handoff/export", body: `not json`, want: http.StatusBadRequest},
	} {
		if res := postKVHandoff(router, tc.path, tc.body, "test-management-key"); res.Code != tc.want {
			t.Fatalf("POST %s %s = %d %s, want %d", tc.path, tc.body, res.Code, res.Body, tc.want)
		}
	}
	if _, errStat := os.Stat(filepath.Join(dir, "snap.db")); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("a rejected name wrote outside the handoff directory: %v", errStat)
	}

	notStore := filepath.Join(handoffDir, "notes.txt")
	if errWrite := os.WriteFile(notStore, []byte(strings.Repeat("not a kv store\n", 512)), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if res := postKVHandoff(router, "/kv/handoff/import", `{"name":"notes.txt"}`, "test-management-key"); res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("import of a non-store file = %d %s", res.Code, res.Body)
	}
}

func TestKVHandoffEndpointsRequireManagementKey(t *testing.T) {
	resetKVHandoffController(t)
	router := newKVHandoffRouter(t)
	if errCfg := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "kv.db")); errCfg != nil {
		t.Fatal(errCfg)
	}
	for _, path := range []string{"/kv/handoff/export", "/kv/handoff/import"} {
		if res := postKVHandoff(router, path, `{"name":"snap.db"}`, ""); res.Code != http.StatusUnauthorized {
			t.Fatalf("POST %s without key = %d %s", path, res.Code, res.Body)
		}
		if res := postKVHandoff(router, path, `{"name":"snap.db"}`, "wrong-key"); res.Code != http.StatusUnauthorized {
			t.Fatalf("POST %s with wrong key = %d %s", path, res.Code, res.Body)
		}
	}
}

func TestKVHandoffEndpointsOutsideLocalKVMode(t *testing.T) {
	resetKVHandoffController(t)
	router := newKVHandoffRouter(t)
	dir := t.TempDir()
	check := func(state string, want int) {
		t.Helper()
		for _, path := range []string{"/kv/handoff/export", "/kv/handoff/import"} {
			if res := postKVHandoff(router, path, `{"name":"snap.db"}`, "test-management-key"); res.Code != want {
				t.Fatalf("%s: POST %s = %d %s, want %d", state, path, res.Code, res.Body, want)
			}
		}
	}

	check("disabled", http.StatusConflict)

	if errCfg := kvstore.ConfigureLocal(true, filepath.Join(dir, "kv.db")); errCfg != nil {
		t.Fatal(errCfg)
	}
	kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return nil, true, nil })
	check("home mode", http.StatusConflict)
	kvstore.RegisterHomeProvider(nil)

	blocker := filepath.Join(dir, "blocker")
	if errWrite := os.WriteFile(blocker, nil, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	_ = kvstore.ConfigureLocal(true, filepath.Join(blocker, "kv.db"))
	check("unavailable", http.StatusServiceUnavailable)
}
