package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestManagementV8KVHandoffRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = kvstore.ShutdownLocal()
	previousHome := kvstore.RegisterHomeProvider(nil)
	t.Cleanup(func() {
		_ = kvstore.ShutdownLocal()
		kvstore.RegisterHomeProvider(previousHome)
	})

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("port: 8317\nremote-management: {secret-key: test-password}\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := management.NewHandler(cfg, cfgPath, nil)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	post := func(path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v8/management/kv/handoff/"+path, strings.NewReader(`{"name":"snap.db"}`))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res := httptest.NewRecorder()
		s.engine.ServeHTTP(res, req)
		return res
	}

	for _, path := range []string{"export", "import"} {
		if res := post(path, ""); res.Code != http.StatusUnauthorized {
			t.Fatalf("%s without key = %d %s", path, res.Code, res.Body)
		}
		if res := post(path, "test-password"); res.Code != http.StatusConflict {
			t.Fatalf("%s with local kv disabled = %d %s", path, res.Code, res.Body)
		}
	}

	if errCfg := kvstore.ConfigureLocal(true, filepath.Join(dir, "kv.db")); errCfg != nil {
		t.Fatal(errCfg)
	}
	if res := post("export", "test-password"); res.Code != http.StatusOK {
		t.Fatalf("export = %d %s", res.Code, res.Body)
	}
	if res := post("import", "test-password"); res.Code != http.StatusOK {
		t.Fatalf("import = %d %s", res.Code, res.Body)
	}
}
