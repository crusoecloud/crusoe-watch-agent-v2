package watcher

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/vector"
)

// CMKv2 CP local DLQ upkeep. Vector writes unattributable CP records to the pending dir and reads
// the replay dir back, re-attributing each entry against the current uid_map (see
// vector.applyCMKv2DLQ). cwa-manager is the clock between the two: it moves settled pending files
// to replay, so an entry is retried every few minutes until its tenant shows up or its TTL (in
// Vector) runs out, and it caps the DLQ's total size on disk.
const (
	cpDLQSweepInterval = time.Minute
	// cpDLQMaxBytes caps pending + replay together. The oldest files go first.
	cpDLQMaxBytes = 256 << 20
	// cpDLQDirMode keeps the DLQ, raw mixed-tenant CP records, readable only by its owner.
	cpDLQDirMode = 0o700
)

// cpDLQSweepResult is what one sweep did, for its log line.
type cpDLQSweepResult struct {
	moved        int
	evicted      int
	evictedBytes int64
	totalBytes   int64
}

// runCPDLQ sweeps the CP DLQ every cpDLQSweepInterval until ctx is cancelled.
func (w *Watcher) runCPDLQ(ctx context.Context) {
	ticker := time.NewTicker(cpDLQSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepCPDLQ(vector.CPDLQPendingDir, vector.CPDLQReplayDir, time.Now(), cpDLQMaxBytes, w.logger)
		}
	}
}

// sweepCPDLQ moves every pending file unmodified for vector.CPDLQSettleAge to replayDir, then
// evicts the oldest files across both dirs until they fit in maxBytes. Settle age keeps an
// open file in place: Vector closes a DLQ file well before (see cmkv2DLQFileIdleSecs). Errors are
// logged, not returned: a failed sweep is retried on the next tick.
func sweepCPDLQ(pendingDir, replayDir string, now time.Time, maxBytes int64, logger *slog.Logger) cpDLQSweepResult {
	var result cpDLQSweepResult

	for _, dir := range []string{pendingDir, replayDir} {
		if err := os.MkdirAll(dir, cpDLQDirMode); err != nil {
			logger.Error("cmkv2 cp dlq: creating dir failed", "dir", dir, "error", err)

			return result
		}
		if err := os.Chmod(dir, cpDLQDirMode); err != nil {
			logger.Warn("cmkv2 cp dlq: tightening dir mode failed", "dir", dir, "error", err)
		}
	}

	pending, err := listCPDLQFiles(pendingDir)
	if err != nil {
		logger.Error("cmkv2 cp dlq: listing pending failed", "dir", pendingDir, "error", err)

		return result
	}

	for _, file := range pending {
		if now.Sub(file.modTime) < vector.CPDLQSettleAge {
			continue
		}

		dest := filepath.Join(replayDir, filepath.Base(file.path))
		if err := os.Rename(file.path, dest); err != nil {
			logger.Error("cmkv2 cp dlq: moving file to replay failed", "file", file.path, "error", err)

			continue
		}
		result.moved++
	}

	result.evicted, result.evictedBytes, result.totalBytes = evictCPDLQ(pendingDir, replayDir, maxBytes, logger)

	if result.evicted > 0 {
		logger.Warn("cmkv2 cp dlq: over size cap, evicted oldest files (their records are lost)",
			"files", result.evicted, "bytes", result.evictedBytes, "cap_bytes", maxBytes)
	}
	if result.moved > 0 {
		logger.Info("cmkv2 cp dlq: queued files for replay", "files", result.moved, "dlq_bytes", result.totalBytes)
	}

	return result
}

// evictCPDLQ deletes the oldest DLQ files, by mtime across both dirs, until the total size fits in
// maxBytes, and returns the files and bytes evicted and the total left.
func evictCPDLQ(pendingDir, replayDir string, maxBytes int64, logger *slog.Logger) (int, int64, int64) {
	var files []cpDLQFile
	for _, dir := range []string{pendingDir, replayDir} {
		listed, err := listCPDLQFiles(dir)
		if err != nil {
			logger.Error("cmkv2 cp dlq: listing failed", "dir", dir, "error", err)

			return 0, 0, 0
		}
		files = append(files, listed...)
	}

	var total int64
	for _, file := range files {
		total += file.size
	}

	sort.Slice(files, func(i, j int) bool { return files[i].modTime.Before(files[j].modTime) })

	evicted, evictedBytes := 0, int64(0)
	for _, file := range files {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(file.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.Error("cmkv2 cp dlq: evicting file failed", "file", file.path, "error", err)

			continue
		}
		total -= file.size
		evicted++
		evictedBytes += file.size
	}

	return evicted, evictedBytes, total
}

// cpDLQFile is one DLQ file's path, size and mtime.
type cpDLQFile struct {
	path    string
	size    int64
	modTime time.Time
}

// listCPDLQFiles lists the DLQ files (vector.CPDLQFileGlob) in dir. A file that vanishes between
// the glob and its stat (Vector deleted a replayed file) is skipped.
func listCPDLQFiles(dir string) ([]cpDLQFile, error) {
	paths, err := filepath.Glob(filepath.Join(dir, vector.CPDLQFileGlob))
	if err != nil {
		return nil, fmt.Errorf("glob %s: %w", dir, err)
	}

	files := make([]cpDLQFile, 0, len(paths))
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		files = append(files, cpDLQFile{path: path, size: info.Size(), modTime: info.ModTime()})
	}

	return files, nil
}
