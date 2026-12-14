package management

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// logMergedCursorVersion marks a cursor that holds one position per log directory.
// Single-directory cursors carry no "merged" field, so neither decoder accepts the
// other's cursor and switching modes resets the reader to the tail.
const logMergedCursorVersion = 1

// mergedLogCursor stores the position in every directory independently, so a
// rotation or truncation in one directory never moves the position in another.
// Directories are keyed by a hash of their absolute path rather than by their
// order, which keeps a cursor valid when the two instances of a blue/green pair
// list each other's folder as own and extra the other way round.
type mergedLogCursor struct {
	Merged          int                  `json:"merged"`
	Dirs            []mergedLogDirCursor `json:"dirs"`
	LatestTimestamp int64                `json:"latestTimestamp"`
}

// mergedLogDirCursor holds a single-directory cursor. An empty Cursor means the
// directory had no complete line when the cursor was issued, so every line it
// holds now is new and is read from the oldest file.
type mergedLogDirCursor struct {
	Key    string `json:"key"`
	Cursor string `json:"cursor,omitempty"`
}

type mergedLogSource struct {
	dir   string
	key   string
	files []string
	// skip marks an extra directory that is missing or unreadable. It contributes
	// no lines and keeps its previous position.
	skip bool
}

// extraLogDirectories returns the configured read-only log directories as
// absolute paths, without blanks, duplicates, or the own directory.
func (h *Handler) extraLogDirectories(own string) []string {
	if h == nil || h.cfg == nil || len(h.cfg.ExtraLogDirs) == 0 {
		return nil
	}
	seen := map[string]bool{absLogDir(own): true}
	dirs := make([]string, 0, len(h.cfg.ExtraLogDirs))
	for _, raw := range h.cfg.ExtraLogDirs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		dir := absLogDir(trimmed)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	return dirs
}

func absLogDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return filepath.Clean(dir)
}

func logDirKey(dir string) string {
	sum := sha256.Sum256([]byte(absLogDir(dir)))
	return base64.RawURLEncoding.EncodeToString(sum[:9])
}

// getMergedLogs serves GetLogs when extra log directories are configured. It keeps
// the single-directory contract (tail, cursor, and legacy after/full-scan reads)
// and returns the lines of all directories merged in timestamp order.
func (h *Handler) getMergedLogs(c *gin.Context, dirs []string) {
	limit, errLimit := parseLimit(c.Query("limit"))
	if errLimit != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid limit: %v", errLimit)})
		return
	}
	sources := make([]mergedLogSource, len(dirs))
	for i, dir := range dirs {
		sources[i] = mergedLogSource{dir: dir, key: logDirKey(dir)}
		files, errFiles := h.collectLogFiles(dir)
		if errFiles == nil {
			sources[i].files = files
			continue
		}
		if i > 0 {
			log.WithError(errFiles).WithField("dir", dir).Debug("skipping unreadable extra log directory")
			sources[i].skip = true
			continue
		}
		if !os.IsNotExist(errFiles) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to list log files: %v", errFiles)})
			return
		}
	}

	if rawCursor := strings.TrimSpace(c.Query("cursor")); rawCursor != "" {
		result, reset, errCursor := readMergedLogsFromCursor(sources, rawCursor, limit)
		if errCursor == nil && reset {
			result, errCursor = tailMergedLogs(sources, limit, result.latest)
		}
		if errCursor != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read log files: %v", errCursor)})
			return
		}
		writeLogsResponse(c, result.lines, len(result.lines), result.latest, result.nextCursor, reset)
		return
	}

	cutoff := parseCutoff(c.Query("after"))
	if cutoff == 0 && limit > 0 {
		result, errTail := tailMergedLogs(sources, limit, 0)
		if errTail != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read log files: %v", errTail)})
			return
		}
		writeLogsResponse(c, result.lines, len(result.lines), result.latest, result.nextCursor, false)
		return
	}

	// Each directory keeps its own last limit lines: a line among the merged last
	// limit lines is also among the last limit lines of its own directory.
	streams := make([][]string, len(sources))
	subs := make([]string, len(sources))
	total := 0
	latest := int64(0)
	for i, src := range sources {
		if src.skip {
			continue
		}
		acc := newLogAccumulator(cutoff, limit)
		var errProcess error
		for _, file := range src.files {
			if errProcess = acc.consumeFile(file); errProcess != nil {
				break
			}
		}
		if errProcess != nil {
			if i == 0 {
				c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read log file: %v", errProcess)})
				return
			}
			log.WithError(errProcess).WithField("dir", src.dir).Debug("skipping unreadable extra log directory")
			continue
		}
		lines, count, dirLatest := acc.result()
		sub, errSub := cursorForLatestLogFile(src.files, dirLatest)
		if errSub != nil {
			if i == 0 {
				c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to prepare log cursor: %v", errSub)})
				return
			}
			continue
		}
		streams[i], subs[i] = lines, sub
		total += count
		if dirLatest > latest {
			latest = dirLatest
		}
	}
	lines, _ := mergeLogStreams(streams)
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	if latest == 0 || latest < cutoff {
		latest = cutoff
	}
	nextCursor, errCursor := encodeMergedLogCursor(sources, subs, latest)
	if errCursor != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to prepare log cursor: %v", errCursor)})
		return
	}
	writeLogsResponse(c, lines, total, latest, nextCursor, false)
}

// tailMergedLogs returns the newest limit lines across all directories and a
// cursor at the end of every directory.
func tailMergedLogs(sources []mergedLogSource, limit int, fallbackLatest int64) (logReadResult, error) {
	streams := make([][]string, len(sources))
	subs := make([]string, len(sources))
	latest := fallbackLatest
	for i, src := range sources {
		if src.skip {
			continue
		}
		read, errRead := tailLogFiles(src.files, limit, 0)
		if errRead != nil {
			if i == 0 {
				return logReadResult{}, errRead
			}
			log.WithError(errRead).WithField("dir", src.dir).Debug("skipping unreadable extra log directory")
			continue
		}
		streams[i], subs[i] = read.lines, read.nextCursor
		if read.latest > latest {
			latest = read.latest
		}
	}
	lines, _ := mergeLogStreams(streams)
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	nextCursor, errCursor := encodeMergedLogCursor(sources, subs, latest)
	if errCursor != nil {
		return logReadResult{}, errCursor
	}
	return logReadResult{lines: lines, latest: latest, nextCursor: nextCursor}, nil
}

// readMergedLogsFromCursor returns up to limit new lines across all directories.
// Each directory is read past its own position; when the merged page is cut at
// limit, a directory whose lines were only partly taken is read again with
// exactly the number taken, so its next position follows the last line returned
// and the next page neither skips nor repeats a line.
func readMergedLogsFromCursor(sources []mergedLogSource, raw string, limit int) (logReadResult, bool, error) {
	cursor, errDecode := decodeMergedLogCursor(raw)
	if errDecode != nil {
		return logReadResult{lines: []string{}}, true, nil
	}
	result := logReadResult{lines: []string{}, latest: cursor.LatestTimestamp, nextCursor: raw}
	subs := make([]string, len(sources))
	for i, src := range sources {
		sub, found := cursor.position(src.key)
		if !found {
			// The configured directories changed since the cursor was issued.
			return result, true, nil
		}
		subs[i] = sub
	}

	reads := make([]logReadResult, len(sources))
	readSource := func(i, sourceLimit int) (bool, error) {
		reads[i] = logReadResult{lines: []string{}, nextCursor: subs[i]}
		if sources[i].skip {
			return false, nil
		}
		read, reset, errRead := readLogSourceFrom(sources[i], subs[i], sourceLimit)
		if errRead != nil {
			if i == 0 {
				return false, errRead
			}
			log.WithError(errRead).WithField("dir", sources[i].dir).Debug("skipping unreadable extra log directory")
			return false, nil
		}
		if reset {
			return true, nil
		}
		reads[i] = read
		return false, nil
	}
	for i := range sources {
		if reset, errRead := readSource(i, limit); errRead != nil || reset {
			return result, reset, errRead
		}
	}
	merged, origins := mergeLogStreams(logReadLines(reads))
	if limit > 0 && len(merged) > limit {
		taken := make([]int, len(sources))
		for _, origin := range origins[:limit] {
			taken[origin]++
		}
		for i := range sources {
			if taken[i] == len(reads[i].lines) {
				continue
			}
			if taken[i] == 0 {
				reads[i] = logReadResult{lines: []string{}, nextCursor: subs[i]}
				continue
			}
			if reset, errRead := readSource(i, taken[i]); errRead != nil || reset {
				return result, reset, errRead
			}
		}
		merged, _ = mergeLogStreams(logReadLines(reads))
	}
	if len(merged) == 0 {
		return result, false, nil
	}

	next := make([]string, len(sources))
	for i := range sources {
		next[i] = reads[i].nextCursor
		if reads[i].latest > result.latest {
			result.latest = reads[i].latest
		}
	}
	nextCursor, errCursor := encodeMergedLogCursor(sources, next, result.latest)
	if errCursor != nil {
		return result, false, errCursor
	}
	result.lines = merged
	result.nextCursor = nextCursor
	return result, false, nil
}

func logReadLines(reads []logReadResult) [][]string {
	streams := make([][]string, len(reads))
	for i := range reads {
		streams[i] = reads[i].lines
	}
	return streams
}

// readLogSourceFrom continues one directory from its position, or from its oldest
// file when it had no complete line at the time the cursor was issued.
func readLogSourceFrom(src mergedLogSource, sub string, limit int) (logReadResult, bool, error) {
	if sub != "" {
		return readLogFilesFromCursor(src.dir, src.files, sub, limit)
	}
	result := logReadResult{lines: []string{}}
	path, offset := "", int64(0)
	for _, file := range src.files {
		remaining := 0
		if limit > 0 {
			remaining = limit - len(result.lines)
			if remaining <= 0 {
				break
			}
		}
		read, errRead := readCompleteLogLines(file, 0, -1, remaining)
		if errRead != nil {
			if errors.Is(errRead, os.ErrNotExist) {
				continue
			}
			return result, false, errRead
		}
		if len(read.lines) > 0 {
			result.lines = append(result.lines, read.lines...)
			if read.latest > result.latest {
				result.latest = read.latest
			}
			path, offset = file, read.endOffset
		}
		if read.hitLimit {
			break
		}
	}
	if path == "" {
		return result, false, nil
	}
	nextCursor, errCursor := newLogCursor(path, offset, result.latest)
	if errCursor != nil {
		if errors.Is(errCursor, os.ErrNotExist) {
			return result, true, nil
		}
		return result, false, errCursor
	}
	result.nextCursor = nextCursor
	return result, false, nil
}

// mergeLogStreams merges per-directory lines, each already in log order, by their
// timestamp. A line without a timestamp (a continuation of a multi-line entry)
// takes the timestamp of the line before it, so it stays with its entry. Ties
// keep the earlier stream first. It also returns each merged line's stream index.
func mergeLogStreams(streams [][]string) ([]string, []int) {
	total := 0
	stamps := make([][]int64, len(streams))
	for i, lines := range streams {
		total += len(lines)
		stamps[i] = make([]int64, len(lines))
		carry := int64(0)
		for j, line := range lines {
			if ts := parseTimestamp(line); ts > 0 {
				carry = ts
			}
			stamps[i][j] = carry
		}
	}
	merged := make([]string, 0, total)
	origins := make([]int, 0, total)
	pos := make([]int, len(streams))
	for len(merged) < total {
		best := -1
		for i := range streams {
			if pos[i] < len(streams[i]) && (best < 0 || stamps[i][pos[i]] < stamps[best][pos[best]]) {
				best = i
			}
		}
		merged = append(merged, streams[best][pos[best]])
		origins = append(origins, best)
		pos[best]++
	}
	return merged, origins
}

func (cursor mergedLogCursor) position(key string) (string, bool) {
	for _, dir := range cursor.Dirs {
		if dir.Key == key {
			return dir.Cursor, true
		}
	}
	return "", false
}

func encodeMergedLogCursor(sources []mergedLogSource, subs []string, latest int64) (string, error) {
	cursor := mergedLogCursor{
		Merged:          logMergedCursorVersion,
		Dirs:            make([]mergedLogDirCursor, len(sources)),
		LatestTimestamp: latest,
	}
	for i, src := range sources {
		cursor.Dirs[i] = mergedLogDirCursor{Key: src.key, Cursor: subs[i]}
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeMergedLogCursor(raw string) (mergedLogCursor, error) {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return mergedLogCursor{}, fmt.Errorf("invalid cursor encoding")
	}
	var cursor mergedLogCursor
	if errUnmarshal := json.Unmarshal(data, &cursor); errUnmarshal != nil {
		return mergedLogCursor{}, fmt.Errorf("invalid cursor payload")
	}
	if cursor.Merged != logMergedCursorVersion || len(cursor.Dirs) == 0 || cursor.LatestTimestamp < 0 {
		return mergedLogCursor{}, fmt.Errorf("unsupported cursor version")
	}
	return cursor, nil
}
