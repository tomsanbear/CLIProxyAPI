package helps

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/MoeForge/moego/json"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// claudeDiskTokenKeys are the fields one refresh-token exchange rewrites.
var claudeDiskTokenKeys = []string{"access_token", "refresh_token", "expired", "last_refresh"}

// ClaudeAdoptRotatedTokensFromDisk re-reads the credential file behind auth and
// reports whether another process rotated its tokens since auth was loaded: the
// file holds a different refresh token whose access token expires later. If so,
// it copies the token fields into auth.Metadata. The expiry check keeps a file
// that is older than memory (for example after a failed persist) from rolling
// the credential back to a consumed refresh token.
func ClaudeAdoptRotatedTokensFromDisk(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	path := claudeCredentialDiskPath(cfg, auth)
	if path == "" {
		return false
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		log.WithField("auth_id", auth.ID).Debugf("claude credential re-read skipped: %v", errRead)
		return false
	}
	var disk map[string]any
	if errUnmarshal := json.Unmarshal(raw, &disk); errUnmarshal != nil {
		log.WithField("auth_id", auth.ID).Debugf("claude credential re-read skipped: %v", errUnmarshal)
		return false
	}
	diskRefresh, _ := disk["refresh_token"].(string)
	diskAccess, _ := disk["access_token"].(string)
	memRefresh := claudeauth.ReadMetadataString(&auth.Metadata, "refresh_token")
	if memRefresh == "" {
		memRefresh = claudeauth.ReadMetadataString(&auth.Metadata, "refreshToken")
	}
	if strings.TrimSpace(diskRefresh) == "" || strings.TrimSpace(diskAccess) == "" || strings.TrimSpace(diskRefresh) == strings.TrimSpace(memRefresh) {
		return false
	}
	diskExpiry, okDisk := (&cliproxyauth.Auth{Metadata: disk}).AccessTokenExpirationTime()
	if !okDisk {
		return false
	}
	if memExpiry, okMem := auth.AccessTokenExpirationTime(); okMem && !diskExpiry.After(memExpiry) {
		return false
	}
	for _, key := range claudeDiskTokenKeys {
		if value, ok := disk[key]; ok {
			claudeauth.StoreMetadataValue(&auth.Metadata, key, value)
		}
	}
	return true
}

// claudeCredentialDiskPath resolves the credential file the same way the file
// store and the Codex executor do; it returns "" when no file exists.
func claudeCredentialDiskPath(cfg *config.Config, auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	var candidates []string
	if p := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); p != "" {
		candidates = append(candidates, p)
	}
	if s := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); s != "" && !strings.Contains(s, ":") {
		candidates = append(candidates, s)
	}
	authDir := ""
	if cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		if resolved, errResolve := util.ResolveAuthDir(strings.TrimSpace(cfg.AuthDir)); errResolve == nil {
			authDir = resolved
		}
	}
	for _, name := range []string{strings.TrimSpace(auth.FileName), strings.TrimSpace(auth.ID)} {
		if name == "" {
			continue
		}
		name = cliproxyauth.EnsureAuthJSONFileName(name)
		if filepath.IsAbs(name) {
			candidates = append(candidates, name)
		} else if authDir != "" {
			candidates = append(candidates, filepath.Join(authDir, name))
		}
	}
	for _, candidate := range candidates {
		if info, errStat := os.Stat(candidate); errStat == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}
