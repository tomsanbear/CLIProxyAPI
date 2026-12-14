package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/refreshlease"
)

func newRefreshLeaseManager(t *testing.T, authDir string) (*Manager, *unauthorizedRefreshExecutor, *Auth) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	manager.SetConfigSnapshot(&internalconfig.Config{AuthDir: authDir})
	executor := &unauthorizedRefreshExecutor{id: "claude", refreshTokens: map[string]string{"claude-lease": "rotated-access"}}
	manager.RegisterExecutor(executor)
	registered, errRegister := manager.Register(context.Background(), &Auth{
		ID:       "claude-lease",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "current-access",
			"refresh_token": "single-use-refresh",
			"expired":       time.Now().Add(2 * time.Hour).Format(time.RFC3339),
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	return manager, executor, registered
}

func TestRefreshDefersWhileAnotherProcessHoldsLease(t *testing.T) {
	ctx := context.Background()
	authDir := t.TempDir()
	otherProcess := refreshlease.New(authDir)
	if errHold := otherProcess.TryAcquire(); errHold != nil {
		t.Fatalf("other process TryAcquire() = %v", errHold)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = otherProcess.Close()
		}
	})
	manager, executor, registered := newRefreshLeaseManager(t, authDir)
	before, _ := manager.GetByID(registered.ID)

	loop := newAuthAutoRefreshLoop(manager, refreshCheckInterval, 1)
	start := time.Now()
	job := manager.markRefreshPending(loop, registered.ID, registered.RegistrationEpoch, start)
	if job == nil || !manager.beginRefreshJob(ctx, job) {
		t.Fatal("expected a running refresh job")
	}
	_, errRefresh := manager.refreshAuthForRequestAtEpoch(ctx, job.id, "", job.registrationEpoch)
	end := time.Now()
	manager.finishRefreshJob(job, time.Time{}, false)

	if !errors.Is(errRefresh, refreshlease.ErrHeld) || !errors.Is(errRefresh, baseauth.ErrRefreshDeferred) {
		t.Fatalf("refresh error = %v, want a deferral wrapping ErrRefreshDeferred", errRefresh)
	}
	if calls := executor.RefreshCalls(); calls != 0 {
		t.Fatalf("executor Refresh calls = %d, want 0 while another process holds the lease", calls)
	}
	after, _ := manager.GetByID(registered.ID)
	if after.Status != before.Status || after.StatusMessage != before.StatusMessage || after.Unavailable != before.Unavailable ||
		after.RefreshFailures != before.RefreshFailures || after.RequiresSignIn != before.RequiresSignIn ||
		after.LastError != nil || after.RefreshError != nil || after.RejectedRefreshToken != "" {
		t.Fatalf("deferred refresh changed credential state: before=%+v after=%+v", before, after)
	}
	if authRefreshToken(after) != "single-use-refresh" || authAccessToken(after) != "current-access" {
		t.Fatal("deferred refresh changed credential tokens")
	}
	if after.NextRefreshAfter.Before(start.Add(refreshCheckInterval)) || after.NextRefreshAfter.After(end.Add(refreshCheckInterval)) {
		t.Fatalf("NextRefreshAfter = %v, want a retry %v after the attempt", after.NextRefreshAfter, refreshCheckInterval)
	}

	if errClose := otherProcess.Close(); errClose != nil {
		t.Fatalf("release other process lease: %v", errClose)
	}
	released = true
	refreshed, errRetry := manager.refreshAuthForRequest(ctx, registered.ID, "")
	if errRetry != nil {
		t.Fatalf("refresh after the other process exited = %v", errRetry)
	}
	if calls := executor.RefreshCalls(); calls != 1 || authAccessToken(refreshed) != "rotated-access" {
		t.Fatalf("retry Refresh calls = %d, access token = %q; want one exchange", calls, authAccessToken(refreshed))
	}
}

func TestRefreshWithoutCompetingProcessTakesLeaseAndRefreshes(t *testing.T) {
	authDir := t.TempDir()
	manager, executor, registered := newRefreshLeaseManager(t, authDir)

	refreshed, errRefresh := manager.refreshAuthForRequest(context.Background(), registered.ID, "")
	if errRefresh != nil {
		t.Fatalf("refresh = %v", errRefresh)
	}
	if calls := executor.RefreshCalls(); calls != 1 || authAccessToken(refreshed) != "rotated-access" {
		t.Fatalf("Refresh calls = %d, access token = %q; want one exchange", calls, authAccessToken(refreshed))
	}
	if refreshed.Status != StatusActive || refreshed.RefreshFailures != 0 || refreshed.LastError != nil {
		t.Fatalf("single-process refresh left unexpected state: %+v", refreshed)
	}
	if _, errStat := os.Stat(filepath.Join(authDir, refreshlease.FileName)); errStat != nil {
		t.Fatalf("lease file missing after refresh: %v", errStat)
	}
	otherProcess := refreshlease.New(authDir)
	t.Cleanup(func() { _ = otherProcess.Close() })
	if errOther := otherProcess.TryAcquire(); !errors.Is(errOther, refreshlease.ErrHeld) {
		t.Fatalf("other process TryAcquire() = %v, want ErrHeld while this process lives", errOther)
	}
}
