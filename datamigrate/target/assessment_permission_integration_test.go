package target

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The optional DSNs point to pre-provisioned, non-owner test accounts. The
// tests themselves perform only the assessment's read-only catalog queries.
// See docs/analysis-monitoring.md for the fixture's grants and columns.
func TestAssessmentPermissionIntegration(t *testing.T) {
	const schema = "acl_check"
	for _, engine := range []string{"PG", "MYSQL"} {
		t.Run(engine, func(t *testing.T) {
			dsn := os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_" + engine + "_DSN")
			if dsn == "" {
				t.Skip("需要隔离权限测试账号")
			}
			var w Writer
			var err error
			if engine == "PG" {
				w, err = NewPostgres(dsn, schema, ConnPoolConfig{})
			} else {
				w, err = NewMySQL(dsn, schema, ConnPoolConfig{})
			}
			require.NoError(t, err)
			defer w.Close()
			p := NewAssessmentPermissions(w, schema)
			ctx := t.Context()
			r := p.CanCreate(ctx)
			require.Equal(t, "passed", r.Status, r.Reason)
			for _, c := range []struct {
				table   string
				columns []string
				status  string
			}{
				{"allowed", []string{"id", "note"}, "passed"},
				{"denied", []string{"id"}, "blocked"},
				{"col_only", []string{"id"}, "passed"},
				{"col_only", []string{"id", "note"}, "blocked"},
			} {
				r = p.CanWrite(ctx, AssessmentWrite{Table: c.table, Columns: c.columns})
				require.Equal(t, c.status, r.Status, "%s %v %s", c.table, c.columns, r.Reason)
			}
			r = p.CanWrite(ctx, AssessmentWrite{Table: "denied", Columns: []string{"id"}, NewTable: true})
			if engine == "PG" && os.Getenv("DBGOLD_ASSESSMENT_PERMISSION_PG_DEFAULT_REVOKED") != "1" {
				require.Equal(t, "passed", r.Status, r.Reason)
			} else {
				require.Equal(t, "blocked", r.Status, r.Reason)
			}
		})
	}
}
