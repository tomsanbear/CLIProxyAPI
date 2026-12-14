// Package refreshlease lets only one proxy process per auth directory exchange
// OAuth refresh tokens. Several providers issue single-use refresh tokens, so two
// processes sharing an auth directory (for example during a blue/green deploy)
// must never both exchange the same one.
//
// The lease is an exclusive, non-blocking flock on a file in the auth directory.
// It is held until the process exits; the kernel drops it on exit or crash.
package refreshlease

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gofrs/flock"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

// FileName is the lease file inside the auth directory. It is not a .json name,
// so the auth watcher and token stores ignore it.
const FileName = ".refresh-lease.lock"

// ErrHeld reports that another process holds the lease. It wraps
// baseauth.ErrRefreshDeferred so the refresh is retried later without marking
// the credential failed.
var ErrHeld = fmt.Errorf("refresh lease held by another process: %w", baseauth.ErrRefreshDeferred)

// Lease is one handle on the lease file. Locks belong to the open file, so two
// handles in one process exclude each other just as two processes do.
type Lease struct {
	lock *flock.Flock
}

// New returns an unlocked handle on the lease file in authDir.
func New(authDir string) *Lease {
	return &Lease{lock: flock.New(filepath.Join(authDir, FileName))}
}

// TryAcquire takes the lease without blocking. It returns nil when this handle
// holds the lease (including on repeated calls), ErrHeld when another handle or
// process holds it, and any other error when the lease file cannot be locked.
func (l *Lease) TryAcquire() error {
	locked, errLock := l.lock.TryLock()
	if errLock != nil {
		return fmt.Errorf("lock %s: %w", l.lock.Path(), errLock)
	}
	if !locked {
		return ErrHeld
	}
	return nil
}

// Close releases this handle's lock. The refresh path never calls it: a refreshed
// token is persisted after the refresh returns, so the lease lives until exit.
func (l *Lease) Close() error {
	return l.lock.Close()
}

var (
	processMu     sync.Mutex
	processLeases = make(map[string]*Lease)
)

// TryAcquire takes this process's lease on authDir. It is idempotent within the
// process: once acquired, later calls return nil until the process exits.
func TryAcquire(authDir string) error {
	dir := canonicalDir(authDir)
	processMu.Lock()
	lease := processLeases[dir]
	if lease == nil {
		lease = New(dir)
		processLeases[dir] = lease
	}
	processMu.Unlock()
	return lease.TryAcquire()
}

func canonicalDir(dir string) string {
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	if abs, errAbs := filepath.Abs(cleaned); errAbs == nil {
		cleaned = abs
	}
	if real, errEval := filepath.EvalSymlinks(cleaned); errEval == nil {
		cleaned = real
	}
	return cleaned
}
