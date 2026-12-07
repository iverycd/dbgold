package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	xugu "gitee.com/XuguDB/go-xugu-driver"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// Opt in with disposable servers and a connection that can create a test
// database in MySQL and a test schema in XuGu. Full mode reads every source
// object, so the MySQL connection is scoped to a fresh fixture database.
func TestMySQLXuguRebuildIntegration(t *testing.T) {
	t.Run("repeat with foreign keys, indexes and nested views", func(t *testing.T) {
		f := newXuguLiveRebuildFixture(t)
		f.sourceExec(`CREATE TABLE a_parent (id INT PRIMARY KEY, label VARCHAR(32)) ENGINE=InnoDB`)
		f.sourceExec(`CREATE TABLE z_child (id INT PRIMARY KEY, pid INT NOT NULL, serial_no VARCHAR(32) NOT NULL,
			KEY by_parent (pid), UNIQUE KEY by_serial (serial_no),
			CONSTRAINT child_parent FOREIGN KEY (pid) REFERENCES a_parent(id)) ENGINE=InnoDB`)
		f.sourceExec(`CREATE VIEW v_base AS SELECT c.id AS id, p.label AS label FROM z_child c JOIN a_parent p ON p.id=c.pid`)
		f.sourceExec(`CREATE VIEW v_leaf AS SELECT id,label FROM v_base`)
		f.sourceExec(`INSERT INTO a_parent VALUES (1,'first')`)
		f.sourceExec(`INSERT INTO z_child VALUES (11,1,'serial-11')`)
		f.dropOnCleanup("TABLE", "a_parent")
		f.dropOnCleanup("TABLE", "z_child")
		f.dropOnCleanup("VIEW", "v_base")
		f.dropOnCleanup("VIEW", "v_leaf")

		first := f.run("all", "")
		require.False(t, first.HasFailures(), "%+v", first)
		require.Equal(t, 1, first.Constraints.Success)
		require.Equal(t, 2, first.Indexes.Success)
		require.Equal(t, 2, first.Views.Success)
		_, err := f.target.ExecContext(f.ctx, "DROP TABLE "+f.qualified("a_parent")+" RESTRICT")
		var blocker *xugu.ServerError
		require.ErrorAs(t, err, &blocker)
		require.Equal(t, "E5025", blocker.Code)

		f.sourceExec(`UPDATE a_parent SET label='second' WHERE id=1`)
		second := f.run("all", "")
		require.False(t, second.HasFailures(), "%+v", second)
		require.Equal(t, 2, second.Tables.Success)
		require.Equal(t, 2, second.Data.Success)
		require.Equal(t, 1, second.Constraints.Success)
		require.Equal(t, 2, second.Indexes.Success)
		require.Equal(t, 2, second.Views.Success)
		require.Len(t, second.RowCounts, 2)
		for _, count := range second.RowCounts {
			require.True(t, count.Match, "%+v", count)
		}
		var id int
		var label string
		require.NoError(t, f.target.QueryRowContext(f.ctx, `SELECT "id","label" FROM `+f.qualified("v_leaf")).Scan(&id, &label))
		require.Equal(t, 11, id)
		require.Equal(t, "second", label)
		_, err = f.target.ExecContext(f.ctx, `INSERT INTO `+f.qualified("z_child")+` VALUES (22,1,'serial-11')`)
		require.Error(t, err, "recreated unique index should reject duplicates")
		_, err = f.target.ExecContext(f.ctx, `INSERT INTO `+f.qualified("z_child")+` VALUES (22,2,'other')`)
		require.Error(t, err, "recreated foreign key should reject an orphan")
	})

	t.Run("retained cross-schema view and explicit view grants", func(t *testing.T) {
		f := newXuguLiveRebuildFixture(t)
		tables := []string{"a_cross", "b_granted", "c_column_granted", "z_independent"}
		for _, table := range tables {
			f.sourceExec("CREATE TABLE " + table + " (id INT PRIMARY KEY) ENGINE=InnoDB")
			f.sourceExec("INSERT INTO " + table + " VALUES (1)")
			f.dropOnCleanup("TABLE", table)
		}
		f.sourceExec(`CREATE VIEW v_granted AS SELECT id FROM b_granted`)
		f.dropOnCleanup("VIEW", "v_granted")
		f.sourceExec(`CREATE VIEW v_column_granted AS SELECT id FROM c_column_granted`)
		f.dropOnCleanup("VIEW", "v_column_granted")
		first := f.run("all", "")
		require.False(t, first.HasFailures(), "%+v", first)

		externalSchema := f.schema + "_ext"
		externalView := f.dialect.QualifyTable(externalSchema, "v_external")
		role := f.dialect.QuoteIdent(f.schema + "_reader")
		f.targetExec("CREATE SCHEMA " + f.dialect.QuoteIdent(externalSchema))
		f.cleanup(f.target, "DROP SCHEMA "+f.dialect.QuoteIdent(externalSchema)+" RESTRICT")
		f.targetExec(`CREATE VIEW ` + externalView + ` AS SELECT "id" FROM ` + f.qualified("a_cross"))
		f.cleanup(f.target, "DROP VIEW "+externalView+" RESTRICT")
		f.targetExec("CREATE ROLE " + role)
		f.cleanup(f.target, "DROP ROLE "+role)
		f.targetExec("GRANT SELECT ON VIEW " + f.qualified("v_granted") + " TO ROLE " + role)
		f.targetExec(`GRANT SELECT("id") ON ` + f.qualified("v_column_granted") + " TO ROLE " + role)

		for _, table := range tables {
			f.sourceExec("UPDATE " + table + " SET id=2")
		}
		second := f.run("all", "")
		require.True(t, second.HasFailures())
		require.Equal(t, 3, second.Tables.Failed, "%+v", second.Tables)
		require.Equal(t, 1, second.Tables.Success, "%+v", second.Tables)
		require.Equal(t, 1, second.Data.Success)
		issues := make(map[string]string)
		for _, issue := range second.Tables.Items {
			issues[issue.Name] = issue.Error
		}
		require.Contains(t, issues["a_cross"], "v_external")
		require.Contains(t, issues["b_granted"], "v_granted")
		require.Contains(t, issues["c_column_granted"], "v_column_granted")
		f.requireID(externalView, 1)
		f.requireID(f.qualified("v_granted"), 1)
		f.requireID(f.qualified("v_column_granted"), 1)
		f.requireID(f.qualified("z_independent"), 2)
	})

	t.Run("matching cyclic foreign keys remain intact", func(t *testing.T) {
		f := newXuguLiveRebuildFixture(t)
		for _, table := range []string{"a_cycle", "b_cycle", "z_independent"} {
			f.sourceExec("CREATE TABLE " + table + " (id INT PRIMARY KEY, other_id INT) ENGINE=InnoDB")
			f.sourceExec("INSERT INTO " + table + " VALUES (1,1)")
			f.dropOnCleanup("TABLE", table)
		}
		f.sourceExec(`ALTER TABLE a_cycle ADD CONSTRAINT a_to_b FOREIGN KEY (other_id) REFERENCES b_cycle(id)`)
		f.sourceExec(`ALTER TABLE b_cycle ADD CONSTRAINT b_to_a FOREIGN KEY (other_id) REFERENCES a_cycle(id)`)
		first := f.run("all", "")
		require.False(t, first.HasFailures(), "%+v", first)
		require.Equal(t, 2, first.Constraints.Success)
		f.cleanup(f.target, `ALTER TABLE `+f.qualified("a_cycle")+` DROP CONSTRAINT "a_to_b"`)
		f.sourceExec(`INSERT INTO z_independent VALUES (2,NULL)`)

		second := f.run("all", "")
		require.True(t, second.HasFailures())
		require.Equal(t, 2, second.Tables.Failed, "%+v", second.Tables)
		require.Equal(t, 1, second.Tables.Success, "%+v", second.Tables)
		require.Equal(t, 1, second.Data.Success)
		f.requireID(f.qualified("a_cycle"), 1)
		f.requireID(f.qualified("b_cycle"), 1)
		var count int
		require.NoError(t, f.target.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM `+f.qualified("z_independent")).Scan(&count))
		require.Equal(t, 2, count)
	})

	t.Run("failed table restores original view and comment", func(t *testing.T) {
		f := newXuguLiveRebuildFixture(t)
		for _, table := range []string{"a_failed", "z_independent"} {
			f.sourceExec("CREATE TABLE " + table + " (id INT PRIMARY KEY) ENGINE=InnoDB")
			f.sourceExec("INSERT INTO " + table + " VALUES (1)")
			f.dropOnCleanup("TABLE", table)
		}
		f.sourceExec(`CREATE VIEW v_restore AS SELECT id FROM a_failed`)
		f.dropOnCleanup("VIEW", "v_restore")
		first := f.run("all", "")
		require.False(t, first.HasFailures(), "%+v", first)
		// Preserve a native definition whose base-table reference is unqualified.
		f.targetExec(`CREATE OR REPLACE VIEW ` + f.qualified("v_restore") + ` AS SELECT "id" FROM "a_failed"`)
		f.targetExec("COMMENT ON VIEW " + f.qualified("v_restore") + " IS '迁移前的视图'")
		f.sourceExec(`CREATE OR REPLACE VIEW v_restore AS SELECT id+10 AS id FROM a_failed`)
		f.sourceExec(`UPDATE a_failed SET id=2`)
		f.sourceExec(`UPDATE z_independent SET id=2`)

		failedWriter := &xuguLiveDropFailure{XuguWriter: f.writer, table: f.qualified("a_failed")}
		second := f.runWithWriter("all", "", failedWriter)
		require.True(t, second.HasFailures())
		require.Equal(t, 1, second.Tables.Failed, "%+v", second.Tables)
		require.Equal(t, 1, second.Tables.Success, "%+v", second.Tables)
		require.Equal(t, 1, second.Data.Success)
		require.Contains(t, second.Tables.Items[0].Error, "test target table DROP refusal")
		require.Contains(t, second.Tables.Items[0].DDL, "DROP TABLE")
		require.Len(t, second.Views.Items, 1)
		require.Contains(t, second.Views.Items[0].Suggestion, "已恢复迁移前的目标视图")
		f.requireID(f.qualified("a_failed"), 1)
		f.requireID(f.qualified("v_restore"), 1)
		f.requireID(f.qualified("z_independent"), 2)
		var comment string
		err := f.target.QueryRowContext(f.ctx, `SELECT v.COMMENTS FROM DBA_VIEWS v
 JOIN DBA_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
 WHERE s.SCHEMA_NAME=? AND v.VIEW_NAME='v_restore'`, f.schema).Scan(&comment)
		require.NoError(t, err)
		require.Equal(t, "迁移前的视图", comment)

		backup := f.readViewBackup(2, "v_restore")
		require.True(t, backup.DiagnosticOnly)
		require.Contains(t, backup.SuggestedDDL, "CREATE VIEW")
		require.Contains(t, backup.SuggestedDDL, "COMMENT ON VIEW")
		require.Len(t, backup.Units, 3)
		for _, unit := range backup.Units {
			require.Equal(t, "succeeded", unit.Status)
		}
	})
}

func TestMySQLXuguForeignViewOwnerIntegration(t *testing.T) {
	t.Run("repeat retains schema owners and protects explicit grants", func(t *testing.T) {
		f := newXuguLiveRebuildFixtureWithOwner(t)
		f.sourceExec(`CREATE TABLE a_parent (id INT PRIMARY KEY, label VARCHAR(32)) ENGINE=InnoDB`)
		f.sourceExec(`CREATE TABLE b_child (id INT PRIMARY KEY, pid INT NOT NULL, CONSTRAINT child_parent FOREIGN KEY (pid) REFERENCES a_parent(id)) ENGINE=InnoDB`)
		for _, name := range []string{"c_granted", "d_column_granted", "e_outside"} {
			f.sourceExec("CREATE TABLE " + name + " (id INT PRIMARY KEY) ENGINE=InnoDB")
			f.sourceExec("INSERT INTO " + name + " VALUES (1)")
			f.dropOnCleanup("TABLE", name)
		}
		f.sourceExec(`CREATE VIEW v_base AS SELECT c.id AS id, p.label AS label FROM b_child c JOIN a_parent p ON p.id=c.pid`)
		f.sourceExec(`CREATE VIEW v_leaf AS SELECT id,label FROM v_base`)
		f.sourceExec(`CREATE VIEW v_granted AS SELECT id FROM c_granted`)
		f.sourceExec(`CREATE VIEW v_column_granted AS SELECT id FROM d_column_granted`)
		f.sourceExec(`INSERT INTO a_parent VALUES (1,'first')`)
		f.sourceExec(`INSERT INTO b_child VALUES (11,1)`)
		f.dropOnCleanup("TABLE", "a_parent")
		f.dropOnCleanup("TABLE", "b_child")
		f.dropOnCleanup("VIEW", "v_base")
		f.dropOnCleanup("VIEW", "v_leaf")
		f.dropOnCleanup("VIEW", "v_granted")
		f.dropOnCleanup("VIEW", "v_column_granted")

		first := f.run("all", "")
		require.False(t, first.HasFailures(), "%+v", first)
		oldBase := f.requireSchemaOwnedView("v_base")
		oldLeaf := f.requireSchemaOwnedView("v_leaf")
		oldGranted := f.requireSchemaOwnedView("v_granted")
		oldColumnGranted := f.requireSchemaOwnedView("v_column_granted")
		outsideSchema := f.schema + "_outside"
		outsideView := f.dialect.QualifyTable(outsideSchema, "v_outside")
		f.targetExec("CREATE SCHEMA " + f.dialect.QuoteIdent(outsideSchema) + " AUTHORIZATION " + f.dialect.QuoteIdent(f.schema+"_owner"))
		f.cleanup(f.target, "DROP SCHEMA "+f.dialect.QuoteIdent(outsideSchema)+" RESTRICT")
		f.targetExec(`CREATE VIEW ` + outsideView + ` AS SELECT "id" FROM ` + f.qualified("e_outside"))
		f.cleanup(f.target, "DROP VIEW "+outsideView+" RESTRICT")
		roleName := f.schema + "_reader"
		role := f.dialect.QuoteIdent(roleName)
		f.targetExec("CREATE ROLE " + role)
		f.cleanup(f.target, "DROP ROLE "+role)
		f.targetExec("GRANT SELECT ON VIEW " + f.qualified("v_granted") + " TO ROLE " + role)
		f.targetExec(`GRANT SELECT("id") ON ` + f.qualified("v_column_granted") + " TO ROLE " + role)
		f.targetExec("COMMENT ON VIEW " + f.qualified("v_base") + " IS '跨账号保留视图注释'")
		f.sourceExec(`UPDATE a_parent SET label='second' WHERE id=1`)
		for _, name := range []string{"c_granted", "d_column_granted", "e_outside"} {
			f.sourceExec("UPDATE " + name + " SET id=2")
		}

		second := f.run("all", "")
		require.Equal(t, 3, second.Tables.Failed, "%+v", second.Tables)
		require.Equal(t, 2, second.Tables.Success, "%+v", second.Tables)
		require.Equal(t, 2, second.Data.Success)
		require.Equal(t, 1, second.Constraints.Success)
		require.Equal(t, 2, second.Views.Success, "%+v", second.Views)
		issues := make(map[string]string)
		for _, issue := range second.Tables.Items {
			issues[issue.Name] = issue.Error
		}
		require.Contains(t, issues["c_granted"], "显式授权")
		require.Contains(t, issues["d_column_granted"], "显式授权")
		require.Contains(t, issues["e_outside"], outsideSchema+".v_outside")
		require.NotEqual(t, oldBase, f.requireSchemaOwnedView("v_base"))
		require.NotEqual(t, oldLeaf, f.requireSchemaOwnedView("v_leaf"))
		require.Equal(t, oldGranted, f.requireSchemaOwnedView("v_granted"))
		require.Equal(t, oldColumnGranted, f.requireSchemaOwnedView("v_column_granted"))
		f.requireID(f.qualified("v_granted"), 1)
		f.requireID(f.qualified("v_column_granted"), 1)
		f.requireID(outsideView, 1)
		f.requireViewComment("v_base", "跨账号保留视图注释")
		var label string
		require.NoError(t, f.target.QueryRowContext(f.ctx, `SELECT "label" FROM `+f.qualified("v_leaf")).Scan(&label))
		require.Equal(t, "second", label)
		var retainedGrants int
		err := f.target.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM DBA_ACLS a
 JOIN DBA_ROLES r ON r.DB_ID=a.DB_ID AND r.USER_ID=a.GRANTEE_ID
 WHERE a.DB_ID=CURRENT_DB_ID AND r.USER_NAME=?`, roleName).Scan(&retainedGrants)
		require.NoError(t, err)
		require.Equal(t, 2, retainedGrants)
		f.requireWriterSessionUnchanged()
	})

	t.Run("failed table restores original view under schema owner", func(t *testing.T) {
		f := newXuguLiveRebuildFixtureWithOwner(t)
		for _, table := range []string{"a_failed", "z_independent"} {
			f.sourceExec("CREATE TABLE " + table + " (id INT PRIMARY KEY) ENGINE=InnoDB")
			f.sourceExec("INSERT INTO " + table + " VALUES (1)")
			f.dropOnCleanup("TABLE", table)
		}
		f.sourceExec(`CREATE VIEW v_restore AS SELECT id FROM a_failed`)
		f.dropOnCleanup("VIEW", "v_restore")
		first := f.run("all", "")
		require.False(t, first.HasFailures(), "%+v", first)
		f.targetExec(`CREATE OR REPLACE VIEW ` + f.qualified("v_restore") + ` AS SELECT "id" FROM "a_failed"`)
		f.targetExec("COMMENT ON VIEW " + f.qualified("v_restore") + " IS '原属主及注释'")
		oldView := f.requireSchemaOwnedView("v_restore")
		f.sourceExec(`CREATE OR REPLACE VIEW v_restore AS SELECT id+10 AS id FROM a_failed`)
		f.sourceExec(`UPDATE a_failed SET id=2`)
		f.sourceExec(`UPDATE z_independent SET id=2`)

		second := f.runWithWriter("all", "", &xuguLiveDropFailure{XuguWriter: f.writer, table: f.qualified("a_failed")})
		require.Equal(t, 1, second.Tables.Failed, "%+v", second.Tables)
		require.Equal(t, 1, second.Data.Success)
		require.Contains(t, second.Tables.Items[0].Error, "test target table DROP refusal")
		require.Len(t, second.Views.Items, 1)
		require.Contains(t, second.Views.Items[0].Suggestion, "已恢复迁移前的目标视图")
		require.NotEqual(t, oldView, f.requireSchemaOwnedView("v_restore"))
		backup := f.readViewBackup(2, "v_restore")
		require.Equal(t, f.ownerID, backup.TargetOwnerID)
		require.Equal(t, f.schema+"_owner", backup.TargetOwner)
		require.Equal(t, "succeeded", backup.Status)
		f.requireViewComment("v_restore", "原属主及注释")
		f.requireID(f.qualified("a_failed"), 1)
		f.requireID(f.qualified("v_restore"), 1)
		f.requireID(f.qualified("z_independent"), 2)
		f.requireWriterSessionUnchanged()
	})
}

func TestMySQLXuguNumericRangeIntegration(t *testing.T) {
	f := newXuguLiveRebuildFixture(t)
	f.sourceExec(`CREATE TABLE a_parent (id DECIMAL(65,30) PRIMARY KEY) ENGINE=InnoDB`)
	f.sourceExec(`CREATE TABLE z_child (id INT PRIMARY KEY, pid DECIMAL(65,30) NOT NULL,
		CONSTRAINT numeric_parent FOREIGN KEY (pid) REFERENCES a_parent(id)) ENGINE=InnoDB`)
	f.dropOnCleanup("TABLE", "a_parent")
	f.dropOnCleanup("TABLE", "z_child")

	const first = "99999999.012345678901234567890123456788"
	const second = "99999999.012345678901234567890123456789"
	f.sourceExec(`INSERT INTO a_parent VALUES (` + first + `),(` + second + `),(-` + second + `)`)
	f.sourceExec(`INSERT INTO z_child VALUES (1,` + first + `),(2,` + second + `),(3,-` + second + `)`)

	report := f.run("all", "")
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, 2, report.Tables.Success)
	require.Equal(t, 2, report.Data.Success)
	require.Equal(t, 1, report.Constraints.Success)
	require.Len(t, report.Warnings, 2)
	for _, warning := range report.Warnings {
		require.Contains(t, strings.ToUpper(warning.Reason), "DECIMAL(65,30)")
		require.Contains(t, warning.Reason, "NUMERIC(38,30)")
	}
	for i, want := range []string{first, second, "-" + second} {
		var actual string
		err := f.target.QueryRowContext(f.ctx, `SELECT p."id" FROM `+f.qualified("a_parent")+` p JOIN `+
			f.qualified("z_child")+` c ON p."id"=c."pid" WHERE c."id"=?`, i+1).Scan(&actual)
		require.NoError(t, err)
		numeric, err := decimal.NewFromString(actual)
		require.NoError(t, err)
		require.True(t, decimal.RequireFromString(want).Equal(numeric), "wanted %s, got %s", want, actual)
	}
	_, err := f.target.ExecContext(f.ctx, `INSERT INTO `+f.qualified("z_child")+` VALUES (4, CAST(? AS NUMERIC(38,30)))`, "0.000000000000000000000000000001")
	require.Error(t, err, "recreated numeric foreign key should reject an orphan")

	f.sourceExec(`CREATE TABLE b_overflow (amount DECIMAL(65,30)) ENGINE=InnoDB`)
	f.sourceExec(`INSERT INTO b_overflow VALUES (100000000.1)`)
	f.dropOnCleanup("TABLE", "b_overflow")
	schemaOnly := f.migrator("include", "b_overflow", f.writer)
	schemaOnly.cfg.Content = "schema_only"
	report = schemaOnly.Run(f.ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, 1, report.Tables.Success)
	require.Zero(t, report.Data.Success)
	f.targetExec(`INSERT INTO ` + f.qualified("b_overflow") + ` VALUES (1)`)

	dataOnly := f.migrator("include", "b_overflow", f.writer)
	dataOnly.cfg.Content = "data_only"
	report = dataOnly.Run(f.ctx)
	require.Len(t, report.Tables.Items, 1)
	require.Equal(t, "preflight", report.Tables.Items[0].Stage)
	require.Contains(t, report.Tables.Items[0].Error, "NUMERIC(38,30)")
	require.Zero(t, report.Data.Success)
	var rows int
	require.NoError(t, f.target.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM `+f.qualified("b_overflow")).Scan(&rows))
	require.Equal(t, 1, rows)
}

func TestMySQLXuguTransactionLimitIntegration(t *testing.T) {
	f := newXuguLiveRebuildFixture(t)
	var limit int
	require.NoError(t, f.target.QueryRowContext(f.ctx, "SHOW max_trans_modify").Scan(&limit))
	const requested = 20000
	if limit <= 0 || limit >= requested {
		t.Skipf("requires a positive XuGu max_trans_modify below %d, got %d", requested, limit)
	}
	t.Logf("XuGu max_trans_modify=%d with migration page size=%d", limit, requested)
	f.sourceExec(`CREATE TABLE batch_rows (id INT PRIMARY KEY) ENGINE=InnoDB`)
	f.dropOnCleanup("TABLE", "batch_rows")
	total := limit + 1
	f.sourceIDs("batch_rows", total)
	report := f.run("include", "batch_rows")
	require.False(t, report.HasFailures(), "%+v", report)
	require.Len(t, report.RowCounts, 1)
	require.True(t, report.RowCounts[0].Match)
	require.EqualValues(t, total, report.RowCounts[0].Dst)
	require.Equal(t, requested, report.RepairManifest.Config.PageSize)

	const validRows = 256
	if limit <= validRows {
		return
	}
	f.sourceExec(`CREATE TABLE rollback_rows (id BIGINT UNSIGNED PRIMARY KEY) ENGINE=InnoDB`)
	f.dropOnCleanup("TABLE", "rollback_rows")
	f.sourceIDs("rollback_rows", validRows)
	m := f.migrator("include", "rollback_rows", f.writer)
	m.observeDataCopy = func(table string, start bool) {
		if table == "" && start {
			f.sourceExec(`INSERT INTO rollback_rows VALUES (9223372036854775808)`)
		}
	}
	failed := m.Run(f.ctx)
	require.Equal(t, 1, failed.Tables.Success)
	require.Equal(t, 1, failed.Data.Failed, "%+v", failed.Data)
	require.Contains(t, failed.Data.Items[0].Error, "超出 BIGINT 范围")
	var actual int
	require.NoError(t, f.target.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM `+f.qualified("rollback_rows")).Scan(&actual))
	require.Zero(t, actual, "the rejected row follows successful INSERT statements in the same transaction")
}

type xuguLiveRebuildFixture struct {
	t         *testing.T
	ctx       context.Context
	src       *sql.DB
	target    *sql.DB
	reader    *source.MySQLReader
	writer    *target.XuguWriter
	dialect   dialect.Dialect
	schema    string
	ownerID   int64
	journal   string
	runNumber int
}

type xuguLiveDropFailure struct {
	*target.XuguWriter
	table string
}

func (w *xuguLiveDropFailure) CreateTable(ctx context.Context, statements []dialect.Statement) error {
	if len(statements) > 0 && strings.Contains(statements[0].SQL, w.table) {
		return errors.New("test target table DROP refusal")
	}
	return w.XuguWriter.CreateTable(ctx, statements)
}

func newXuguLiveRebuildFixture(t *testing.T) *xuguLiveRebuildFixture {
	t.Helper()
	return makeXuguLiveRebuildFixture(t, false)
}

func newXuguLiveRebuildFixtureWithOwner(t *testing.T) *xuguLiveRebuildFixture {
	t.Helper()
	return makeXuguLiveRebuildFixture(t, true)
}

func makeXuguLiveRebuildFixture(t *testing.T, separateOwner bool) *xuguLiveRebuildFixture {
	t.Helper()
	srcDSN, dstDSN := os.Getenv("MYSQL_XUGU_TEST_SOURCE_DSN"), os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("requires MYSQL_XUGU_TEST_SOURCE_DSN and MYSQL_XUGU_TEST_TARGET_DSN for disposable servers")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	name := "xgr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	f := &xuguLiveRebuildFixture{t: t, ctx: ctx, dialect: dialect.NewXugu(), schema: name, journal: t.TempDir()}
	base, err := sql.Open("mysql", srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	_, err = base.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4")
	require.NoError(t, err)
	f.cleanup(base, "DROP DATABASE `"+name+"`")
	mysqlConfig, err := mysql.ParseDSN(srcDSN)
	require.NoError(t, err)
	mysqlConfig.DBName = name
	f.src, err = sql.Open("mysql", mysqlConfig.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.src.Close()) })
	f.reader, err = source.NewMySQLForXugu(mysqlConfig.FormatDSN(), name, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.reader.Close()) })

	f.target, err = sql.Open("xugu", dstDSN+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.target.Close()) })
	// The target schema intentionally differs from the login's default schema.
	create := "CREATE SCHEMA " + f.dialect.QuoteIdent(f.schema)
	pool := target.ConnPoolConfig{}
	if separateOwner {
		owner := f.dialect.QuoteIdent(f.schema + "_owner")
		// The owner has neither DBA nor CREATE VIEW grants. XuGu assigns it
		// ownership when SYSDBA creates objects in the authorized namespace.
		f.targetExec("CREATE USER " + owner + " IDENTIFIED BY 'Fixture!" + uuid.NewString() + "'")
		f.cleanup(f.target, "DROP USER "+owner)
		create += " AUTHORIZATION " + owner
		pool = target.ConnPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}
	}
	f.targetExec(create)
	f.cleanup(f.target, "DROP SCHEMA "+f.dialect.QuoteIdent(f.schema)+" RESTRICT")
	if separateOwner {
		var principal int64
		var username string
		require.NoError(t, f.target.QueryRowContext(ctx, `SELECT CURRENT_USERID,CURRENT_USER,s.USER_ID FROM DBA_SCHEMAS s WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=?`, f.schema).Scan(&principal, &username, &f.ownerID))
		require.Equal(t, "SYSDBA", username)
		require.NotEqual(t, principal, f.ownerID)
		var grants int
		require.NoError(t, f.target.QueryRowContext(ctx, `SELECT COUNT(*) FROM DBA_ACLS WHERE DB_ID=CURRENT_DB_ID AND GRANTEE_ID=?`, f.ownerID).Scan(&grants))
		require.Zero(t, grants)
	}
	f.writer, err = target.NewXuguWriter(dstDSN, f.schema, pool)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.writer.Close()) })
	return f
}

func (f *xuguLiveRebuildFixture) run(mode, filter string) MigrationReport {
	return f.runWithWriter(mode, filter, f.writer)
}

func (f *xuguLiveRebuildFixture) runWithWriter(mode, filter string, writer target.Writer) MigrationReport {
	f.t.Helper()
	return f.migrator(mode, filter, writer).Run(f.ctx)
}

func (f *xuguLiveRebuildFixture) migrator(mode, filter string, writer target.Writer) *Migrator {
	f.t.Helper()
	f.runNumber++
	journal := filepath.Join(f.journal, fmt.Sprint(f.runNumber))
	require.NoError(f.t, os.Mkdir(journal, 0700))
	write := func(name string, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(journal, name+".json"), payload, 0600)
	}
	cfg := Config{TargetDBType: "xugu", TargetSchema: f.schema, Content: "both", Mode: mode, Filter: filter,
		PageSize: 20000, MaxParallel: 1, IntraTableParallel: 1, CaptureRepair: true,
		RepairSink:       func(m RepairManifest) error { return write("manifest", m) },
		RepairObjectSink: func(o repair.Object) error { return write(o.ID, o) }}
	return NewMigrator(f.reader, writer, &Job{LogCh: make(chan string, 4096)}, cfg)
}

func (f *xuguLiveRebuildFixture) sourceExec(statement string) {
	f.t.Helper()
	_, err := f.src.ExecContext(f.ctx, statement)
	require.NoError(f.t, err, "%s", statement)
}

func (f *xuguLiveRebuildFixture) sourceIDs(table string, total int) {
	f.t.Helper()
	const loadBatch = 256
	for first := 1; first <= total; first += loadBatch {
		last := min(total+1, first+loadBatch)
		rows := make([]string, 0, last-first)
		for id := first; id < last; id++ {
			rows = append(rows, fmt.Sprintf("(%d)", id))
		}
		f.sourceExec("INSERT INTO " + table + " VALUES " + strings.Join(rows, ","))
	}
}

func (f *xuguLiveRebuildFixture) targetExec(statement string) {
	f.t.Helper()
	_, err := f.target.ExecContext(f.ctx, statement)
	require.NoError(f.t, err, "%s", statement)
}

func (f *xuguLiveRebuildFixture) qualified(name string) string {
	return f.dialect.QualifyTable(f.schema, name)
}

func (f *xuguLiveRebuildFixture) requireID(table string, want int) {
	f.t.Helper()
	var id int
	require.NoError(f.t, f.target.QueryRowContext(f.ctx, `SELECT "id" FROM `+table).Scan(&id))
	require.Equal(f.t, want, id)
}

func (f *xuguLiveRebuildFixture) requireSchemaOwnedView(name string) int64 {
	f.t.Helper()
	var id, owner int64
	err := f.target.QueryRowContext(f.ctx, `SELECT v.VIEW_ID,v.USER_ID FROM DBA_VIEWS v
 JOIN DBA_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
 WHERE v.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND v.VIEW_NAME=? AND v.VALID=TRUE`, f.schema, name).Scan(&id, &owner)
	require.NoError(f.t, err)
	require.Equal(f.t, f.ownerID, owner)
	return id
}

func (f *xuguLiveRebuildFixture) requireViewComment(name, want string) {
	f.t.Helper()
	var got string
	err := f.target.QueryRowContext(f.ctx, `SELECT v.COMMENTS FROM DBA_VIEWS v
 JOIN DBA_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
 WHERE v.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND v.VIEW_NAME=?`, f.schema, name).Scan(&got)
	require.NoError(f.t, err)
	require.Equal(f.t, want, got)
}

func (f *xuguLiveRebuildFixture) readViewBackup(run int, name string) repair.Object {
	f.t.Helper()
	id := repairID("xugu_view_backup", "", name)
	payload, err := os.ReadFile(filepath.Join(f.journal, fmt.Sprint(run), id+".json"))
	require.NoError(f.t, err)
	var backup repair.Object
	require.NoError(f.t, json.Unmarshal(payload, &backup))
	return backup
}

func (f *xuguLiveRebuildFixture) requireWriterSessionUnchanged() {
	f.t.Helper()
	var defaultSchema, login string
	require.NoError(f.t, f.target.QueryRowContext(f.ctx, "SHOW CURRENT SCHEMA").Scan(&defaultSchema))
	require.NoError(f.t, f.target.QueryRowContext(f.ctx, "SELECT CURRENT_USER FROM DUAL").Scan(&login))
	probe := f.qualified("writer_session")
	f.targetExec(`CREATE TABLE ` + probe + ` ("login" VARCHAR(127),"effective_login" VARCHAR(127),"session_schema" VARCHAR(127))`)
	f.dropOnCleanup("TABLE", "writer_session")
	// The fixture's writer pool has a single physical session. Read back
	// its active principal and schema through the same pool used by Run.
	err := f.writer.CreateTable(f.ctx, []dialect.Statement{{SQL: `INSERT INTO ` + probe + ` SELECT USER_NAME,CURR_USER_NAME,CURRENT_SCHEMA
 FROM DBA_SESSIONS WHERE DB_ID=CURRENT_DB_ID AND SESSION_ID=CAST(USERENV('SESSIONID') AS INTEGER)`}})
	require.NoError(f.t, err)
	var actualLogin, effectiveLogin, actualSchema string
	require.NoError(f.t, f.target.QueryRowContext(f.ctx, `SELECT "login","effective_login","session_schema" FROM `+probe).Scan(&actualLogin, &effectiveLogin, &actualSchema))
	require.Equal(f.t, login, actualLogin)
	require.Equal(f.t, login, effectiveLogin)
	require.Equal(f.t, defaultSchema, actualSchema)
}

func (f *xuguLiveRebuildFixture) dropOnCleanup(kind, name string) {
	f.t.Helper()
	f.cleanup(f.target, "DROP "+kind+" IF EXISTS "+f.qualified(name)+" RESTRICT")
}

func (f *xuguLiveRebuildFixture) cleanup(db *sql.DB, statement string) {
	f.t.Helper()
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx, statement)
		if err != nil {
			f.t.Errorf("clean up %s: %v", statement, err)
		}
	})
}
