package target

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Use an isolated fixture. The test user has USAGE and CREATE in ap_granted,
// USAGE only in ap_locked, and no ownership of the existing tables. All
// fixture tables have columns id and payload. Grants are prepared separately
// so the checks below use only the same read-only path as the assessment.
func TestGaussAssessmentPermissionIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_GAUSS_PERMISSION_DSN")
	anyDSN := os.Getenv("DBGOLD_GAUSS_PERMISSION_ANY_DSN")
	if dsn == "" && anyDSN == "" {
		t.Skip("需要隔离 GaussDB 权限测试库")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func(dsn, schema string) AssessmentPermissions {
		w, err := NewGaussDB(dsn, schema, ConnPoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		return NewAssessmentPermissions(w, schema)
	}
	if dsn != "" {
		p := open(dsn, "ap_granted")
		require.Equal(t, "passed", p.CanCreate(ctx).Status)
		want := "passed"
		if os.Getenv("DBGOLD_GAUSS_PERMISSION_DEFAULT_REVOKED") == "1" {
			want = "blocked"
		}
		result := p.CanWrite(ctx, AssessmentWrite{Table: "new_table", NewTable: true})
		require.Equal(t, want, result.Status, result.Reason)
		both := []string{"id", "payload"}
		for _, tc := range []struct {
			table   string
			columns []string
			want    string
		}{
			{"writable", both, "passed"},          // table INSERT
			{"via_role", both, "passed"},          // role INSERT
			{`Order"s`, both, "passed"},           // column INSERT on both
			{"partial", []string{"id"}, "passed"}, // column INSERT on id only
			{"partial", both, "blocked"},
			{"readable", both, "blocked"},  // SELECT only
			{"secured", both, "unchecked"}, // INSERT with row security enabled
			{"missing", both, "unchecked"},
		} {
			got := p.CanWrite(ctx, AssessmentWrite{Table: tc.table, Columns: tc.columns})
			require.Equal(t, tc.want, got.Status, "%s: %s", tc.table, got.Reason)
		}
		require.Equal(t, "blocked", open(dsn, "ap_locked").CanCreate(ctx).Status)
	}
	if anyDSN != "" {
		// Same fixture, now with CREATE ANY TABLE and INSERT ANY TABLE.
		p := open(anyDSN, "ap_locked")
		require.Equal(t, "passed", p.CanCreate(ctx).Status)
		for _, newTable := range []bool{false, true} {
			require.Equal(t, "passed", p.CanWrite(ctx, AssessmentWrite{Table: "retained", NewTable: newTable, Columns: []string{"id", "payload"}}).Status)
		}
	}
}
