package management

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestGetLogsMergedInterleavesDirectoriesInTimestampOrder(t *testing.T) {
	own, extra := t.TempDir(), t.TempDir()
	writeMainLog(t, own, logLines(0, 2)+"  continuation of 2\n"+logLines(4))
	writeMainLog(t, extra, logLines(1, 3))
	h := newMergedLogsTestHandler(own, extra)

	resp := performGetLogs(t, h, "/v8/management/observability/logs?limit=10")
	want := []string{logLine(0), logLine(1), logLine(2), "  continuation of 2", logLine(3), logLine(4)}
	if !reflect.DeepEqual(resp.Lines, want) {
		t.Fatalf("lines = %#v, want %#v", resp.Lines, want)
	}
	if resp.LineCount != len(want) || resp.NextCursor == "" {
		t.Fatalf("line-count = %d, next-cursor = %q", resp.LineCount, resp.NextCursor)
	}
	if resp.LatestTimestamp != logTimestamp(4) {
		t.Fatalf("latest-timestamp = %d, want %d", resp.LatestTimestamp, logTimestamp(4))
	}

	tail := performGetLogs(t, h, "/v8/management/observability/logs?limit=2")
	if !reflect.DeepEqual(tail.Lines, []string{logLine(3), logLine(4)}) {
		t.Fatalf("tail lines = %#v, want the two newest lines", tail.Lines)
	}

	cutoff := strconv.FormatInt(logTimestamp(1), 10)
	scan := performGetLogs(t, h, "/v8/management/observability/logs?after="+cutoff)
	if !reflect.DeepEqual(scan.Lines, want[2:]) {
		t.Fatalf("after lines = %#v, want %#v", scan.Lines, want[2:])
	}
	if scan.LineCount != len(want) {
		t.Fatalf("after line-count = %d, want full scan count %d", scan.LineCount, len(want))
	}
	if scan.NextCursor == "" {
		t.Fatal("after next-cursor is empty")
	}
}

func TestGetLogsMergedCursorPagesWithoutSkipsOrRepeats(t *testing.T) {
	own, extra := t.TempDir(), t.TempDir()
	writeMainLog(t, own, logLines(0))
	writeMainLog(t, extra, logLines(1))
	h := newMergedLogsTestHandler(own, extra)
	initial := performGetLogs(t, h, "/v8/management/observability/logs?limit=10")

	appendMainLog(t, own, logLines(2, 5, 6, 9))
	appendMainLog(t, extra, logLines(3, 4, 7, 8))
	got, cursor := drainMergedLogs(t, h, initial.NextCursor, 3)
	if want := logLineRange(2, 9); !reflect.DeepEqual(got, want) {
		t.Fatalf("paged lines = %#v, want %#v", got, want)
	}

	// The extra directory rotates between polls; its unread line sits in the
	// rotated file and the rest in the new main.log.
	appendMainLog(t, extra, logLines(11))
	rotateMainLog(t, extra)
	writeMainLog(t, extra, logLines(13, 14))
	appendMainLog(t, own, logLines(10, 12, 15))
	got, cursor = drainMergedLogs(t, h, cursor, 2)
	if want := logLineRange(10, 15); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines after extra rotation = %#v, want %#v", got, want)
	}

	// The own directory rotates as well.
	appendMainLog(t, own, logLines(16))
	rotateMainLog(t, own)
	writeMainLog(t, own, logLines(18))
	appendMainLog(t, extra, logLines(17, 19))
	got, _ = drainMergedLogs(t, h, cursor, 1)
	if want := logLineRange(16, 19); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines after own rotation = %#v, want %#v", got, want)
	}
}

func TestGetLogsMergedCursorSurvivesSwappedOwnAndExtra(t *testing.T) {
	blue, green := t.TempDir(), t.TempDir()
	writeMainLog(t, blue, logLines(0))
	writeMainLog(t, green, logLines(1))
	initial := performGetLogs(t, newMergedLogsTestHandler(blue, green), "/v8/management/observability/logs?limit=10")

	appendMainLog(t, blue, logLines(2))
	appendMainLog(t, green, logLines(3))
	resp := performGetLogs(t, newMergedLogsTestHandler(green, blue), "/v8/management/observability/logs?limit=10&cursor="+url.QueryEscape(initial.NextCursor))
	if resp.CursorReset {
		t.Fatal("cursor-reset = true after the other instance took over")
	}
	if want := logLineRange(2, 3); !reflect.DeepEqual(resp.Lines, want) {
		t.Fatalf("lines = %#v, want %#v", resp.Lines, want)
	}
}

func TestGetLogsMergedIgnoresMissingExtraDirectoryUntilItAppears(t *testing.T) {
	own := t.TempDir()
	extra := filepath.Join(t.TempDir(), "green", "logs")
	writeMainLog(t, own, logLines(0))
	h := newMergedLogsTestHandler(own, extra)

	initial := performGetLogs(t, h, "/v8/management/observability/logs?limit=10")
	if !reflect.DeepEqual(initial.Lines, []string{logLine(0)}) {
		t.Fatalf("lines = %#v, want own line only", initial.Lines)
	}

	// The other instance starts and writes its first lines.
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatalf("create extra log dir: %v", err)
	}
	writeMainLog(t, extra, logLines(1, 3))
	appendMainLog(t, own, logLines(2))
	got, _ := drainMergedLogs(t, h, initial.NextCursor, 2)
	if want := logLineRange(1, 3); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines = %#v, want %#v", got, want)
	}
}

func TestGetLogsMergedIgnoresUnreadableExtraDirectory(t *testing.T) {
	own := t.TempDir()
	notDir := filepath.Join(t.TempDir(), "logs")
	if err := os.WriteFile(notDir, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	extras := []string{notDir}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locked := t.TempDir()
		writeMainLog(t, locked, logLines(9))
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		extras = append(extras, locked)
	}
	writeMainLog(t, own, logLines(0))
	h := newMergedLogsTestHandler(own, extras...)

	initial := performGetLogs(t, h, "/v8/management/observability/logs?limit=10")
	if !reflect.DeepEqual(initial.Lines, []string{logLine(0)}) {
		t.Fatalf("lines = %#v, want own line only", initial.Lines)
	}
	appendMainLog(t, own, logLines(1))
	resp := performGetLogs(t, h, "/v8/management/observability/logs?limit=10&cursor="+url.QueryEscape(initial.NextCursor))
	if resp.CursorReset || !reflect.DeepEqual(resp.Lines, []string{logLine(1)}) {
		t.Fatalf("lines = %#v, cursor-reset = %t, want the new own line", resp.Lines, resp.CursorReset)
	}
	scan := performGetLogs(t, h, "/v8/management/observability/logs")
	if !reflect.DeepEqual(scan.Lines, logLineRange(0, 1)) {
		t.Fatalf("full scan lines = %#v, want own lines", scan.Lines)
	}
}

func TestGetLogsMergedResetsSingleDirectoryCursor(t *testing.T) {
	own, extra := t.TempDir(), t.TempDir()
	writeMainLog(t, own, logLines(0, 2))
	writeMainLog(t, extra, logLines(1))
	single := performGetLogs(t, newLogsTestHandler(own, true), "/v8/management/observability/logs?limit=10")

	resp := performGetLogs(t, newMergedLogsTestHandler(own, extra), "/v8/management/observability/logs?limit=2&cursor="+url.QueryEscape(single.NextCursor))
	if !resp.CursorReset {
		t.Fatal("cursor-reset = false for a single-directory cursor")
	}
	if want := logLineRange(1, 2); !reflect.DeepEqual(resp.Lines, want) {
		t.Fatalf("lines = %#v, want merged tail %#v", resp.Lines, want)
	}
}

func TestDeleteLogsKeepsExtraLogDirectories(t *testing.T) {
	own, extra := t.TempDir(), t.TempDir()
	writeMainLog(t, own, logLines(0))
	writeMainLog(t, extra, logLines(1))
	rotated := filepath.Join(extra, defaultLogFileName+".1")
	if err := os.WriteFile(rotated, []byte(logLines(0)), 0o644); err != nil {
		t.Fatalf("write rotated log: %v", err)
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodDelete, "/v8/management/observability/logs", nil)
	newMergedLogsTestHandler(own, extra).DeleteLogs(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("DeleteLogs status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(filepath.Join(extra, defaultLogFileName)); err != nil || string(data) != logLines(1) {
		t.Fatalf("extra main.log changed: %q, %v", data, err)
	}
	if _, err := os.Stat(rotated); err != nil {
		t.Fatalf("extra rotated log removed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(own, defaultLogFileName)); err != nil || len(data) != 0 {
		t.Fatalf("own main.log not truncated: %q, %v", data, err)
	}
}

func TestConfigV8ExtraLogDirsRoundTripAndApplyToLogs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	own, extra := t.TempDir(), t.TempDir()
	writeMainLog(t, own, logLines(0))
	writeMainLog(t, extra, logLines(1))
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("config-version: 8\nobservability:\n  logs:\n    logging-to-file: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	h.SetLogDirectory(own)
	router := gin.New()
	router.GET("/v8/management/config/*path", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	request := func(method, body string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, "/v8/management/config/observability/logs/extra-log-dirs", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", method, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	body, errJSON := json.Marshal([]string{extra})
	if errJSON != nil {
		t.Fatal(errJSON)
	}
	request(http.MethodPut, string(body))
	var got []string
	if errDecode := json.Unmarshal([]byte(request(http.MethodGet, "")), &got); errDecode != nil {
		t.Fatal(errDecode)
	}
	if !reflect.DeepEqual(got, []string{extra}) {
		t.Fatalf("GET extra-log-dirs = %#v, want %#v", got, []string{extra})
	}
	saved, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if !strings.Contains(string(saved), "extra-log-dirs:") {
		t.Fatalf("saved config lacks extra-log-dirs:\n%s", saved)
	}

	resp := performGetLogs(t, h, "/v8/management/observability/logs?limit=10")
	if want := logLineRange(0, 1); !reflect.DeepEqual(resp.Lines, want) {
		t.Fatalf("lines = %#v, want %#v", resp.Lines, want)
	}
}

func TestExtraLogDirectoriesSkipsBlankDuplicateAndOwn(t *testing.T) {
	own, extra := t.TempDir(), t.TempDir()
	h := newMergedLogsTestHandler(own, " ", extra, own, extra+string(os.PathSeparator), "")
	if got := h.extraLogDirectories(own); !reflect.DeepEqual(got, []string{extra}) {
		t.Fatalf("extraLogDirectories() = %#v, want %#v", got, []string{extra})
	}
	if got := newLogsTestHandler(own, true).extraLogDirectories(own); len(got) != 0 {
		t.Fatalf("extraLogDirectories() without config = %#v, want none", got)
	}
}

// drainMergedLogs follows the cursor with the given page size until no new lines
// arrive, failing on a reset or on a page larger than the limit.
func drainMergedLogs(t *testing.T, h *Handler, cursor string, limit int) ([]string, string) {
	t.Helper()
	var lines []string
	for page := 0; page < 100; page++ {
		resp := performGetLogs(t, h, fmt.Sprintf("/v8/management/observability/logs?limit=%d&cursor=%s", limit, url.QueryEscape(cursor)))
		if resp.CursorReset {
			t.Fatalf("cursor-reset on page %d", page)
		}
		if len(resp.Lines) > limit {
			t.Fatalf("page %d has %d lines, limit %d", page, len(resp.Lines), limit)
		}
		if len(resp.Lines) == 0 {
			if resp.NextCursor != cursor {
				t.Fatal("next-cursor changed on an empty page")
			}
			return lines, cursor
		}
		lines = append(lines, resp.Lines...)
		cursor = resp.NextCursor
	}
	t.Fatal("cursor did not reach the end")
	return nil, ""
}

func newMergedLogsTestHandler(own string, extras ...string) *Handler {
	h := NewHandlerWithoutConfigFilePath(&config.Config{LoggingToFile: true, ExtraLogDirs: extras}, nil)
	h.SetLogDirectory(own)
	return h
}

func rotateMainLog(t *testing.T, dir string) {
	t.Helper()
	if err := os.Rename(filepath.Join(dir, defaultLogFileName), filepath.Join(dir, defaultLogFileName+".1")); err != nil {
		t.Fatalf("rotate main log: %v", err)
	}
}

func logTimestamp(second int) int64 {
	return time.Date(2026, 6, 15, 10, 0, 0, 0, time.Local).Add(time.Duration(second) * time.Second).Unix()
}

func logLine(second int) string {
	return time.Unix(logTimestamp(second), 0).In(time.Local).Format("[2006-01-02 15:04:05]") + " line " + strconv.Itoa(second)
}

func logLines(seconds ...int) string {
	var b strings.Builder
	for _, second := range seconds {
		b.WriteString(logLine(second))
		b.WriteByte('\n')
	}
	return b.String()
}

func logLineRange(from, to int) []string {
	lines := make([]string, 0, to-from+1)
	for second := from; second <= to; second++ {
		lines = append(lines, logLine(second))
	}
	return lines
}
