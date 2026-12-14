package cliproxy

import (
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// shutdownBaseBudget is the time Run gives Shutdown for everything except the
// HTTP drain: stopping refresh, watchers, gateways, plugins and stores. Tests
// shrink it to exercise the drain without waiting on wall-clock time.
var shutdownBaseBudget = 30 * time.Second

// shutdownBudget sizes the context Run hands to Shutdown. It adds the
// configured server.shutdown-timeout to the base budget so the parent context
// never cuts a drain that Server.Stop already bounds by that same setting.
func shutdownBudget(cfg *config.Config) time.Duration {
	budget := shutdownBaseBudget
	if cfg != nil && cfg.ShutdownTimeoutSeconds > 0 {
		budget += time.Duration(cfg.ShutdownTimeoutSeconds) * time.Second
	}
	return budget
}
