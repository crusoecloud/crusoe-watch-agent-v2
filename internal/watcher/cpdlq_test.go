package watcher

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/vector"
)

// cpDLQDirs returns fresh pending and replay dirs under a test temp dir (not yet created, as on a
// fresh node, so the sweep must create them).
func cpDLQDirs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()

	return filepath.Join(root, "pending"), filepath.Join(root, "replay")
}

// writeCPDLQFile writes a DLQ file of size bytes with the given mtime.
func writeCPDLQFile(t *testing.T, dir, name string, size int, modTime time.Time) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o600))
	require.NoError(t, os.Chtimes(path, modTime, modTime))

	return path
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestSweepCPDLQ_MovesOnlySettledFiles: a pending file unmodified for the settle age moves to replay;
// a fresh one (Vector may still be writing it) and a non-DLQ file stay put.
func TestSweepCPDLQ_MovesOnlySettledFiles(t *testing.T) {
	pending, replay := cpDLQDirs(t)
	now := time.Now()
	writeCPDLQFile(t, pending, "20261130T0000.ndjson", 10, now.Add(-vector.CPDLQSettleAge-time.Second))
	writeCPDLQFile(t, pending, "20261130T0003.ndjson", 10, now.Add(-10*time.Second))
	writeCPDLQFile(t, pending, "stray.tmp", 10, now.Add(-time.Hour))

	result := sweepCPDLQ(pending, replay, now, 1<<20, discardLogger())

	assert.Equal(t, 1, result.moved)
	assert.FileExists(t, filepath.Join(replay, "20261130T0000.ndjson"))
	assert.NoFileExists(t, filepath.Join(pending, "20261130T0000.ndjson"))
	assert.FileExists(t, filepath.Join(pending, "20261130T0003.ndjson"), "a file still being written is not moved")
	assert.FileExists(t, filepath.Join(pending, "stray.tmp"), "only *.ndjson is DLQ data")
}

// TestSweepCPDLQ_CreatesDirsOwnerOnly: the sweep creates both dirs on a fresh node, readable only by
// their owner (they hold raw mixed-tenant records).
func TestSweepCPDLQ_CreatesDirsOwnerOnly(t *testing.T) {
	pending, replay := cpDLQDirs(t)

	sweepCPDLQ(pending, replay, time.Now(), 1<<20, discardLogger())

	for _, dir := range []string{pending, replay} {
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), dir)
	}
}

// TestSweepCPDLQ_EvictsOldestOverCap: over the size cap, the oldest files across both dirs are
// evicted first until the rest fit; under the cap nothing is evicted.
func TestSweepCPDLQ_EvictsOldestOverCap(t *testing.T) {
	pending, replay := cpDLQDirs(t)
	now := time.Now()
	oldest := writeCPDLQFile(t, replay, "a.ndjson", 400, now.Add(-3*time.Hour))
	older := writeCPDLQFile(t, pending, "b.ndjson", 400, now.Add(-2*time.Hour))
	newest := writeCPDLQFile(t, pending, "c.ndjson", 400, now.Add(-10*time.Second))

	result := sweepCPDLQ(pending, replay, now, 900, discardLogger())

	assert.Equal(t, 1, result.evicted)
	assert.Equal(t, int64(400), result.evictedBytes)
	assert.Equal(t, int64(800), result.totalBytes)
	assert.NoFileExists(t, oldest, "the oldest file goes first")
	assert.NoFileExists(t, older, "moved to replay by this sweep")
	assert.FileExists(t, filepath.Join(replay, "b.ndjson"), "the settled file was moved, then kept under the cap")
	assert.FileExists(t, newest)

	again := sweepCPDLQ(pending, replay, now, 900, discardLogger())
	assert.Zero(t, again.evicted, "under the cap nothing is evicted")
}
