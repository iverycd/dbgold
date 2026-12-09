package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type pgDictionaryTestWriter struct {
	*pgReplacementWriter
	read     func(context.Context, target.MySQLProfile, []string) ([]target.MySQLForeignKey, bool, error)
	requests [][]string
}

func (w *pgDictionaryTestWriter) PGMySQLInboundForeignKeys(ctx context.Context, profile target.MySQLProfile, replacing []string) ([]target.MySQLForeignKey, bool, error) {
	w.requests = append(w.requests, replacing)
	return w.read(ctx, profile, replacing)
}

func TestPGMySQLReplacementChoosesScopedForeignKeyInventory(t *testing.T) {
	for _, tc := range []struct {
		name, engine        string
		checked, cancelRead bool
		readErr             error
		rules               []target.MySQLForeignKey
		checks, legacy      int
	}{
		{name: "dictionary confirms no references", engine: "InnoDB", checked: true, checks: 1},
		{
			name: "external child protects parent", engine: "InnoDB", checked: true, checks: 1,
			rules: []target.MySQLForeignKey{{Schema: "another_db", Table: "Child", ConstraintName: "fk", RefSchema: "target", RefTable: "Parent"}},
		},
		{name: "dictionary unavailable", engine: "InnoDB", checks: 1, legacy: 1},
		{name: "non InnoDB", engine: "MyISAM", legacy: 1},
		{name: "incomplete inspected metadata", engine: "InnoDB", checks: 1, readErr: errors.New("missing FK action")},
		{name: "canceled instead of falling back", engine: "InnoDB", checks: 1, cancelRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			r := &pgPlanReader{snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{pgPartialTable("Parent", "int4")}}}
			w := &pgDictionaryTestWriter{
				pgReplacementWriter: &pgReplacementWriter{pgPartialWriter: &pgPartialWriter{pgPlanWriter: pgPlanWriter{db: db}}},
				read: func(_ context.Context, profile target.MySQLProfile, _ []string) ([]target.MySQLForeignKey, bool, error) {
					require.Equal(t, "target", profile.Database)
					if tc.cancelRead {
						cancel()
					}
					return tc.rules, tc.checked, tc.readErr
				},
			}
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
			mock.ExpectQuery(`SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,ENGINE`).WithArgs("target").WillReturnRows(
				sqlmock.NewRows([]string{"schema", "name", "kind", "engine"}).AddRow("target", "Other", "BASE TABLE", "InnoDB").AddRow("target", "Parent", "BASE TABLE", tc.engine),
			)
			willWrite := tc.readErr == nil && !tc.cancelRead && len(tc.rules) == 0
			if willWrite {
				mock.ExpectQuery(`SELECT TABLE_NAME,VIEW_DEFINITION`).WillReturnRows(sqlmock.NewRows([]string{"name", "def"}))
				mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT SELECT, CREATE, DROP ON *.* TO 'test'@'localhost'"))
				expectPGTextRecheck(mock)
			}
			job := &Job{LogCh: make(chan string, 128)}
			m := NewMigrator(r, w, job, Config{Content: "schema_only"})
			report := m.Run(ctx)
			require.NotNil(t, report.Preflight)
			require.Equal(t, willWrite, report.Preflight.CanStart)
			require.Len(t, w.requests, tc.checks)
			if tc.checks != 0 {
				require.Equal(t, []string{"Parent"}, w.requests[0])
			}
			require.Equal(t, tc.legacy, w.fkReads)
			if willWrite {
				require.Contains(t, strings.Join(w.calls, "\n"), "DROP TABLE IF EXISTS `target`.`Parent`")
			} else {
				require.Empty(t, w.calls)
				require.Empty(t, w.dependencies)
			}
			if len(tc.rules) != 0 {
				require.ErrorContains(t, report.Preflight.blocked[tableRef("Parent")], "another_db.Child")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
