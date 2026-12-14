package refreshlease

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

func closeLease(t *testing.T, lease *Lease) {
	t.Helper()
	t.Cleanup(func() {
		if errClose := lease.Close(); errClose != nil {
			t.Errorf("close lease: %v", errClose)
		}
	})
}

func TestSecondHandleDefersUntilFirstReleases(t *testing.T) {
	dir := t.TempDir()
	first, second := New(dir), New(dir)
	closeLease(t, first)
	closeLease(t, second)

	if errFirst := first.TryAcquire(); errFirst != nil {
		t.Fatalf("first TryAcquire() = %v, want nil", errFirst)
	}
	if errAgain := first.TryAcquire(); errAgain != nil {
		t.Fatalf("repeated TryAcquire() on the holder = %v, want nil", errAgain)
	}
	errSecond := second.TryAcquire()
	if !errors.Is(errSecond, ErrHeld) || !errors.Is(errSecond, baseauth.ErrRefreshDeferred) {
		t.Fatalf("second TryAcquire() = %v, want ErrHeld wrapping ErrRefreshDeferred", errSecond)
	}
	if errClose := first.Close(); errClose != nil {
		t.Fatalf("close first lease: %v", errClose)
	}
	if errSecond = second.TryAcquire(); errSecond != nil {
		t.Fatalf("second TryAcquire() after release = %v, want nil", errSecond)
	}
}

func TestProcessLeaseIsIdempotentAndExcludesOtherHandles(t *testing.T) {
	dir := t.TempDir()
	if errAcquire := TryAcquire(dir); errAcquire != nil {
		t.Fatalf("TryAcquire() = %v, want nil", errAcquire)
	}
	if errAgain := TryAcquire(dir + string(filepath.Separator)); errAgain != nil {
		t.Fatalf("repeated TryAcquire() = %v, want nil", errAgain)
	}
	other := New(dir)
	closeLease(t, other)
	if errOther := other.TryAcquire(); !errors.Is(errOther, ErrHeld) {
		t.Fatalf("other handle TryAcquire() = %v, want ErrHeld", errOther)
	}
	if _, errStat := os.Stat(filepath.Join(dir, FileName)); errStat != nil {
		t.Fatalf("lease file missing: %v", errStat)
	}
}

func TestTryAcquireReportsUnusableDirectory(t *testing.T) {
	errAcquire := New(filepath.Join(t.TempDir(), "missing")).TryAcquire()
	if errAcquire == nil || errors.Is(errAcquire, ErrHeld) {
		t.Fatalf("TryAcquire() on a missing directory = %v, want an I/O error", errAcquire)
	}
}

func TestProcessLeaseExcludesOtherProcesses(t *testing.T) {
	const dirEnv = "CLI_PROXY_TEST_REFRESH_LEASE_DIR"
	if dir := os.Getenv(dirEnv); dir != "" {
		if errAcquire := TryAcquire(dir); !errors.Is(errAcquire, ErrHeld) {
			t.Fatalf("child TryAcquire() = %v, want ErrHeld", errAcquire)
		}
		return
	}

	dir := t.TempDir()
	if errAcquire := TryAcquire(dir); errAcquire != nil {
		t.Fatalf("parent TryAcquire() = %v, want nil", errAcquire)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProcessLeaseExcludesOtherProcesses$")
	cmd.Env = append(os.Environ(), dirEnv+"="+dir)
	if output, errRun := cmd.CombinedOutput(); errRun != nil {
		t.Fatalf("child process: %v\n%s", errRun, output)
	}
}
