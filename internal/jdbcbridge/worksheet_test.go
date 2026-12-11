package jdbcbridge

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorksheetBridgeExecution(t *testing.T) {
	javac, err := exec.LookPath("javac")
	if err != nil {
		t.Skip("javac unavailable")
	}
	root := t.TempDir()
	main := filepath.Join("..", "..", "jdbcbridge", "java", "src", "com", "dbgold", "oscar", "BridgeMain.java")
	b, err := exec.Command(javac, "--release", "8", "-encoding", "UTF-8", "-d", root, main, filepath.Join("testdata", "worksheet", "Driver.java")).CombinedOutput()
	require.NoError(t, err, "%s", b)
	m := NewManager(Config{BridgeJar: root, JDBCJar: root})
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	w, err := m.OpenWorksheet(ctx, SessionOptions{URL: "jdbc:worksheet:test"})
	require.NoError(t, err)
	defer w.Close(context.Background())
	var labels []string
	var updates []int64
	var n int
	execute := func(ctx context.Context, sql string, args ...any) error {
		return w.Execute(ctx, sql, args, func(names, types []string) error { labels = append(labels, names...); return nil }, func(v []any) error { n++; return nil }, func(count int64) error { updates = append(updates, count); return nil })
	}
	require.NoError(t, execute(ctx, "multi"))
	require.Equal(t, []string{"paged", "empty"}, labels)
	require.Equal(t, []int64{3000000000}, updates)
	require.Equal(t, 261, n)
	require.NoError(t, w.Begin(ctx))
	require.NoError(t, execute(ctx, "add ?", 2))
	n = 0
	require.NoError(t, execute(ctx, "value"))
	require.Equal(t, 2, n)
	require.NoError(t, w.Rollback(ctx))
	n = 0
	require.NoError(t, execute(ctx, "value"))
	require.Zero(t, n)
	require.NoError(t, w.Begin(ctx))
	require.NoError(t, execute(ctx, "add ?", 1))
	require.NoError(t, w.Commit(ctx))
	n = 0
	require.NoError(t, execute(ctx, "value"))
	require.Equal(t, 1, n)
	short, stop := context.WithTimeout(ctx, 60*time.Millisecond)
	err = execute(short, "sleep")
	stop()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	n = 0
	require.NoError(t, execute(ctx, "value"))
	require.Equal(t, 1, n)
	sinkFailure := errors.New("out of disk")
	err = w.Execute(ctx, "multi", nil, func([]string, []string) error { return nil }, func([]any) error { return sinkFailure }, func(int64) error { return nil })
	require.ErrorIs(t, err, sinkFailure)
	require.NoError(t, execute(ctx, "value"))
	require.NoError(t, w.Close(ctx))
	require.True(t, WorksheetLost(execute(ctx, "value")))
}

func TestWorksheetOlderJarCompatibility(t *testing.T) {
	m, pipe := newRecordingBatchManager(t)
	pipe.handle = func(op byte, _ *decoder) error {
		require.Equal(t, opWorksheetOpen, op)
		return &BridgeError{Message: "unsupported operation 25"}
	}
	_, err := m.OpenWorksheet(context.Background(), SessionOptions{})
	require.ErrorContains(t, err, "dbgold-oscar-bridge.jar")
	require.False(t, WorksheetLost(err))
}
