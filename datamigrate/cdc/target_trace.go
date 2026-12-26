package cdc

import (
	"context"
	"database/sql"
	"log/slog"
	"time"
)

// Tracing is local to one Apply attempt. No query, argument, or business
// value is retained. Counts include the guarded tables and cascade children.
type targetTraceKey struct{}
type targetTrace struct {
	reads, rows, lockCalls int
	lockElapsed            time.Duration
	firstLock              time.Time
}

func traceTargetApply(ctx context.Context, product string, changes int) (context.Context, func()) {
	if !slog.Default().Enabled(ctx, slog.LevelDebug) {
		return ctx, func() {}
	}
	trace := &targetTrace{}
	ctx = context.WithValue(ctx, targetTraceKey{}, trace)
	return ctx, func() {
		var held time.Duration
		if !trace.firstLock.IsZero() {
			held = time.Since(trace.firstLock)
		}
		slog.DebugContext(ctx, "CDC 目标事务保护", "target", product, "changes", changes,
			"catalog_queries", trace.reads, "catalog_rows", trace.rows,
			"lock_statements", trace.lockCalls, "lock_elapsed", trace.lockElapsed, "first_lock_held", held)
	}
}

func traceTargetQuery(ctx context.Context) {
	if trace, _ := ctx.Value(targetTraceKey{}).(*targetTrace); trace != nil {
		trace.reads++
	}
}

func nextTargetCatalogRow(ctx context.Context, rows *sql.Rows) bool {
	if !rows.Next() {
		return false
	}
	if trace, _ := ctx.Value(targetTraceKey{}).(*targetTrace); trace != nil {
		trace.rows++
	}
	return true
}

func lockTargetTables(ctx context.Context, exec checkpointExecutor, query string) error {
	trace, _ := ctx.Value(targetTraceKey{}).(*targetTrace)
	if trace == nil {
		_, err := exec.ExecContext(ctx, query)
		return err
	}
	start := time.Now()
	_, err := exec.ExecContext(ctx, query)
	ended := time.Now()
	trace.lockCalls++
	trace.lockElapsed += ended.Sub(start)
	if err == nil && trace.firstLock.IsZero() {
		trace.firstLock = ended
	}
	return err
}
