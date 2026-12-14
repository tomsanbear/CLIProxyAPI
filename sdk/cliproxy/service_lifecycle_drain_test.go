package cliproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

func TestShutdownBudget_AddsConfiguredDrainToBase(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		want time.Duration
	}{
		{name: "nil config", cfg: nil, want: 30 * time.Second},
		{name: "drain disabled", cfg: &config.Config{}, want: 30 * time.Second},
		{name: "negative drain", cfg: &config.Config{ShutdownTimeoutSeconds: -5}, want: 30 * time.Second},
		{name: "sixty second drain", cfg: &config.Config{ShutdownTimeoutSeconds: 60}, want: 90 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shutdownBudget(tc.cfg); got != tc.want {
				t.Fatalf("shutdownBudget() = %v, want %v", got, tc.want)
			}
		})
	}

	// Acceptance numbers from the ticket: with shutdown-timeout 60, a stream
	// still in flight 45s after SIGTERM must not be cut by the parent context,
	// and the drain keeps its full 60s on top of the non-drain shutdown work.
	budget := shutdownBudget(&config.Config{ShutdownTimeoutSeconds: 60})
	if budget <= 45*time.Second {
		t.Fatalf("shutdownBudget() = %v, want more than 45s", budget)
	}
	if budget-60*time.Second < shutdownBaseBudget {
		t.Fatalf("shutdownBudget() = %v leaves less than the %v base budget beside a 60s drain", budget, shutdownBaseBudget)
	}
}

// drainStartHook releases the upstream once Server.Stop announces its drain,
// so the rest of the stream is produced only while the drain is in progress.
type drainStartHook struct {
	once    sync.Once
	started chan struct{}
	onStart func()
}

func (h *drainStartHook) Levels() []log.Level { return []log.Level{log.DebugLevel} }

func (h *drainStartHook) Fire(entry *log.Entry) error {
	if strings.HasPrefix(entry.Message, "draining HTTP connections") {
		h.once.Do(func() {
			close(h.started)
			h.onStart()
		})
	}
	return nil
}

// TestServiceRun_DrainOutlivesBaseBudgetAndRunCancel shrinks the base shutdown
// budget to zero, so without the configured drain added to Run's shutdown
// context the drain would be cut the moment it starts. A Claude stream is
// proxied to a fake upstream that holds its second half until the drain has
// begun. The stream must complete, which also shows that cancelling the run
// context (what SIGTERM does) leaves in-flight upstream streams alone.
func TestServiceRun_DrainOutlivesBaseBudgetAndRunCancel(t *testing.T) {
	prevBase := shutdownBaseBudget
	shutdownBaseBudget = 0
	t.Cleanup(func() { shutdownBaseBudget = prevBase })

	upstreamRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(upstreamRelease) }) }
	var upstreamAborted atomic.Bool
	var upstreamCalls atomic.Int32

	const model = "claude-drain-budget-test"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		upstreamCalls.Add(1)
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_drain\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+model+"\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"before-drain\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-upstreamRelease:
		case <-r.Context().Done():
			upstreamAborted.Store(true)
			return
		}
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"after-drain\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(releaseUpstream)

	logger := log.StandardLogger()
	prevLevel := logger.GetLevel()
	prevOut := logger.Out
	hook := &drainStartHook{started: make(chan struct{}), onStart: releaseUpstream}
	merged := make(log.LevelHooks)
	for level, hooks := range logger.Hooks {
		merged[level] = append([]log.Hook(nil), hooks...)
	}
	merged.Add(hook)
	prevHooks := logger.ReplaceHooks(merged)
	logger.SetLevel(log.DebugLevel)
	logger.SetOutput(io.Discard)
	t.Cleanup(func() {
		logger.ReplaceHooks(prevHooks)
		logger.SetLevel(prevLevel)
		logger.SetOutput(prevOut)
	})

	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to listen: %v", errListen)
	}
	addr := ln.Addr().String()
	port := ln.Addr().(*net.TCPAddr).Port
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("failed to close listener: %v", errClose)
	}

	authDir := t.TempDir()
	cfgPath := filepath.Join(authDir, "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("{}"), 0o600); errWrite != nil {
		t.Fatalf("failed to write dummy config: %v", errWrite)
	}
	cfg := &config.Config{
		SDKConfig:              config.SDKConfig{APIKeys: []string{"drain-client-key"}},
		Host:                   "127.0.0.1",
		Port:                   port,
		AuthDir:                authDir,
		ShutdownTimeoutSeconds: 1,
		ClaudeKey: []config.ClaudeKey{{
			APIKey:  "drain-upstream-key",
			BaseURL: upstream.URL,
			Models:  []config.ClaudeModel{{Name: model, Alias: model}},
		}},
	}

	started := make(chan struct{})
	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(cfgPath).
		WithHooks(Hooks{OnAfterStart: func(*Service) { close(started) }}).
		Build()
	if errBuild != nil {
		t.Fatalf("failed to build service: %v", errBuild)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() {
		runDone <- service.Run(runCtx)
	}()

	select {
	case <-started:
	case errRun := <-runDone:
		t.Fatalf("service.Run exited before start: %v", errRun)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for service start")
	}
	if providers := internalregistry.GetGlobalRegistry().GetModelProviders(model); len(providers) == 0 {
		t.Fatalf("model %q has no registered provider after start", model)
	}

	body := `{"model":"` + model + `","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req, errReq := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/messages", strings.NewReader(body))
	if errReq != nil {
		t.Fatalf("failed to build request: %v", errReq)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "drain-client-key")
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, errDo := http.DefaultClient.Do(req)
	if errDo != nil {
		t.Fatalf("stream request failed: %v", errDo)
	}
	defer func() {
		if errCloseBody := resp.Body.Close(); errCloseBody != nil {
			t.Logf("response body close error: %v", errCloseBody)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream status = %d, body = %s", resp.StatusCode, payload)
	}

	// Read until the first half of the stream arrives, then shut down the way
	// SIGTERM does: cancel the context Run was started with.
	reader := bufio.NewReader(resp.Body)
	var received strings.Builder
	for !strings.Contains(received.String(), "before-drain") {
		line, errRead := reader.ReadString('\n')
		received.WriteString(line)
		if errRead != nil {
			t.Fatalf("stream ended before the first chunk: %v; got %q", errRead, received.String())
		}
	}
	cancelRun()

	rest := make(chan error, 1)
	go func() {
		_, errCopy := io.Copy(&received, reader)
		rest <- errCopy
	}()
	select {
	case errRest := <-rest:
		if errRest != nil {
			t.Fatalf("stream was cut during shutdown: %v; got %q", errRest, received.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out reading the rest of the stream")
	}

	select {
	case <-hook.started:
	default:
		t.Fatal("Server.Stop never started a drain")
	}
	if upstreamAborted.Load() {
		t.Fatal("upstream request context was cancelled during shutdown")
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	for _, want := range []string{"after-drain", "message_stop"} {
		if !strings.Contains(received.String(), want) {
			t.Fatalf("stream missing %q after shutdown; got %q", want, received.String())
		}
	}

	select {
	case errRun := <-runDone:
		if errRun != nil && !errors.Is(errRun, context.Canceled) {
			t.Fatalf("unexpected service.Run error: %v", errRun)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for service.Run to exit")
	}
	if conn, errDial := net.Dial("tcp", addr); errDial == nil {
		_ = conn.Close()
		t.Fatalf("expected %s to be closed after Run exit", addr)
	}
}
