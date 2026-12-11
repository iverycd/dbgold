package handler

import (
	"context"
	"errors"
	"net/http"
	"time"

	"dbgold/internal/jdbcbridge"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

// The compatibility endpoint exposes one result and its configured row limit.
// Oscar uses the same JDBC connection and streaming protocol as the workbench.
func executeLegacyOscar(c *gin.Context, ctx context.Context, conn *store.Connection, req executeQueryRequest, analysis queryAnalysis, audit *store.QueryAudit, started time.Time) {
	sheet, err := jdbcbridge.Default().OpenWorksheet(ctx, jdbcbridge.SessionOptions{URL: buildDSN(conn), Username: conn.Username, Password: conn.Password, Schema: req.Namespace})
	if err != nil {
		finishQueryError(c, audit, started, err)
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sheet.Close(ctx)
	}()
	var cols []queryResultColumn
	rows := make([][]any, 0)
	stop := errors.New("legacy result complete")
	err = sheet.Execute(ctx, req.SQL, nil, func(names, types []string) error {
		if cols != nil || !analysis.ReturnsRows {
			return stop
		}
		cols = make([]queryResultColumn, len(names))
		for i, name := range names {
			cols[i] = queryResultColumn{Name: name, Type: types[i]}
		}
		return nil
	}, func(v []any) error {
		if len(rows) >= queryMaxRows {
			audit.Truncated = true
			return stop
		}
		row := make([]any, len(v))
		for i, val := range v {
			row[i] = normalizeQueryValue(val, cols[i].Type)
		}
		rows = append(rows, row)
		return nil
	}, func(affected int64) error {
		if affected >= 0 {
			audit.AffectedRows += affected
		}
		return nil
	})
	if err != nil && !errors.Is(err, stop) {
		finishQueryError(c, audit, started, err)
		return
	}
	audit.RowCount = int64(len(rows))
	audit.Status = "success"
	audit.DurationMS = time.Since(started).Milliseconds()
	persistQueryAudit(audit)
	if analysis.ReturnsRows {
		c.JSON(http.StatusOK, gin.H{"kind": "rows", "columns": cols, "rows": rows, "row_count": len(rows), "truncated": audit.Truncated, "duration_ms": audit.DurationMS, "audit_id": audit.ID})
	} else {
		c.JSON(http.StatusOK, gin.H{"kind": "command", "affected_rows": audit.AffectedRows, "duration_ms": audit.DurationMS, "audit_id": audit.ID})
	}
}
