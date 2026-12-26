package cdc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestTargetScopedPreflightSkipsOnlyExistingConstraints(t *testing.T) {
	tables := []TableInfo{{Name: "Orders", Columns: []string{"ID"}, PrimaryKey: []int{0}}}
	meta := targetSchemaMetadata{Tables: map[string]*targetTableMetadata{"orders": {
		ColumnNames: map[string]bool{"id": true}, Columns: []targetColumnMetadata{{Name: "id"}, {Name: "other", Nullable: "NO"}},
	}}}
	cfg := Config{Mode: "include", LowerCaseNames: true}
	require.Empty(t, validatePreflightTargetTables(cfg, tables, meta))
	for _, mode := range []string{"exclude", "all"} {
		cfg.Mode = mode
		require.Contains(t, validatePreflightTargetTables(cfg, tables, meta)["Orders"], "额外必填列")
	}
	cfg.Mode = "include"
	planned := resolveLocatorStrategiesFromMetadata(cfg, tables, meta)
	require.ErrorContains(t, checkFrozenLocators(cfg, planned, meta), "唯一性")
	meta.Tables["orders"].UniqueSets = [][]string{{"id"}}
	require.NoError(t, checkFrozenLocators(cfg, planned, meta))
	meta.Tables["orders"].ColumnNames = nil
	require.Contains(t, validatePreflightTargetTables(cfg, tables, meta)["Orders"], "缺少列")
}

func TestTargetFoldedNamesAndLengths(t *testing.T) {
	for _, kind := range []string{"postgres", "gaussdb", "dameng"} {
		cfg := Config{TargetDBType: kind, LowerCaseNames: true}
		issues := validateTargetNames(cfg, []TableInfo{{Name: "Orders", Columns: []string{"Name", "name"}}, {Name: "orders"}, {Name: CheckpointTableName}}, 63)
		require.GreaterOrEqual(t, len(issues), 3, kind)
	}
	require.NotEmpty(t, validateTargetNames(Config{}, []TableInfo{{Name: strings.Repeat("字", 22)}}, 63))
	require.Empty(t, validateTargetNames(Config{}, []TableInfo{{Name: "Orders"}, {Name: "orders"}}, 63))
}

func TestScopedTargetQueriesOnlyTouchRequestedTables(t *testing.T) {
	for _, kind := range []string{"postgres", "gaussdb", "dameng"} {
		t.Run(kind, func(t *testing.T) {
			db, m := newSequenceMock(t)
			cfg := Config{TargetSchema: "APP", TargetDBType: kind, Mode: "include"}
			const name = `CLIENT_'?;DROP TABLE OTHER`
			queries := []string{loadTargetTablesSQL, loadTargetColumnsSQL}
			if kind == "dameng" {
				queries = []string{loadDamengTargetTablesSQL, loadDamengTargetColumnsSQL}
			}
			for _, base := range queries {
				var q string
				var err error
				if kind == "dameng" {
					q, err = scopeDamengMetadataQuery(base, []string{name})
				} else {
					q, err = scopedPostgresQuery(base, 1, kind)
				}
				require.NoError(t, err)
				require.NotContains(t, q, name)
				m.ExpectQuery(q).WithArgs("APP", name).WillReturnRows(sqlmock.NewRows([]string{"unused"}))
			}
			_, err := loadScopedTargetMetadata(t.Context(), db, cfg, []TableInfo{{Name: name}}, false)
			require.NoError(t, err)
			_, err = loadScopedTargetMetadata(t.Context(), db, cfg, nil, true)
			require.NoError(t, err)
		})
	}
	for _, n := range []int{0, 129} {
		_, err := scopedPostgresQuery(loadTargetTablesSQL, n, "postgres")
		require.Error(t, err)
	}
	q, err := scopedPostgresQuery(targetBusinessTriggersSQL, 128, "postgres")
	require.NoError(t, err)
	require.Contains(t, q, "$129)")
	require.Contains(t, q, "pg_inherits")
}

func TestFrozenLocatorExcludesIncludedColumns(t *testing.T) {
	for _, kind := range []string{"postgres", "gaussdb"} {
		q, err := scopedPostgresQuery(loadTargetUniqueIndexesSQL, 1, kind)
		require.NoError(t, err)
		require.Contains(t, q, "indnkeyatts")
		require.Contains(t, q, "target_table.relname IN ($2)")
	}
	order, err := parseIndexKeyOrder("2 1 3:2")
	require.NoError(t, err)
	require.Equal(t, []int{2, 1}, order)
	for _, bad := range []string{"2 1:0", "1:2", "1:x"} {
		_, err = parseIndexKeyOrder(bad)
		require.Error(t, err)
	}
}

func TestKeyedDeleteCanNeverAffectMultipleRows(t *testing.T) {
	for _, kind := range []string{"postgres", "dameng", "gaussdb"} {
		for _, n := range []int64{0, 1, 2, -1, -2} {
			t.Run(fmt.Sprintf("%s_%d", kind, n), func(t *testing.T) {
				db, m := newSequenceMock(t)
				m.ExpectBegin()
				tx, err := db.Begin()
				require.NoError(t, err)
				row := damengTestRow(t, db, false, false)
				query := `DELETE FROM "APP"."Items" WHERE "Id"=$1`
				if kind == "dameng" {
					query = `DELETE FROM "APP"."ITEMS" WHERE "ID"=?`
				}
				expect := m.ExpectExec(query).WithArgs(int64(42))
				if n == -2 {
					expect.WillReturnResult(sqlmock.NewErrorResult(errors.New("no rowcount")))
				} else {
					expect.WillReturnResult(sqlmock.NewResult(0, n))
				}
				before := []any{int64(42), "sensitive"}
				if kind == "dameng" {
					err = row.delete(t.Context(), tx, before, false, false)
				} else {
					a := PostgresApplier{schema: "APP", cfg: Config{TargetDBType: kind}}
					err = a.deleteByLocator(t.Context(), tx, row.table, before)
				}
				switch n {
				case 0:
					require.ErrorIs(t, err, errDeletedAlready)
				case 1:
					require.NoError(t, err)
				case -2:
					require.ErrorContains(t, err, "no rowcount")
				default:
					require.ErrorIs(t, err, ErrRowConflict)
					require.NotContains(t, err.Error(), "sensitive")
				}
				m.ExpectRollback()
				require.NoError(t, tx.Rollback())
			})
		}
	}
}

func TestPostgresApplyCountsMissingDeleteWarningOnlyAfterCommit(t *testing.T) {
	db, m := newSequenceMock(t)
	a := PostgresApplier{db: db, schema: "APP", jobID: "job"}
	table := &TableInfo{Name: "Items", Columns: []string{"Id"}, ColumnTypes: []string{"INT"}, LocatorStrategy: LocatorPrimaryKey, LocatorColumns: []string{"Id"}}
	m.ExpectBegin()
	m.ExpectExec(`LOCK TABLE "APP"."Items" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectQuery(singleTriggerQuery(t)).WithArgs("APP", "Items").WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
	m.ExpectExec(`DELETE FROM "APP"."Items" WHERE "Id"=$1`).WithArgs(int64(1)).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`INSERT INTO "APP"."__dbgold_cdc_checkpoint" AS cp(job_id,binlog_file,binlog_position,gtid,updated_at)
		VALUES($1,$2,$3,$4,now()) ON CONFLICT(job_id) DO UPDATE SET binlog_file=EXCLUDED.binlog_file,
		binlog_position=EXCLUDED.binlog_position,gtid=EXCLUDED.gtid,updated_at=now() WHERE cp.bootstrap_state='completed'`).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	stats, err := a.Apply(t.Context(), []Change{{Action: "delete", Table: table, Before: []any{int64(1)}}}, Position{File: "bin.1", Pos: 50})
	require.NoError(t, err)
	require.EqualValues(t, 1, stats.Deletes)
	require.EqualValues(t, 1, stats.Warnings)
}

func TestManagedCheckpointNeverRecreatesMissingRow(t *testing.T) {
	for _, kind := range []string{"postgres", "dameng", "gaussdb"} {
		db, m := newSequenceMock(t)
		m.ExpectBegin()
		tx, err := db.Begin()
		require.NoError(t, err)
		cfg := Config{TargetDBType: kind, ManagedCheckpoint: true}
		if kind == "dameng" {
			a := DamengApplier{schema: "APP", cfg: cfg}
			m.ExpectExec(`UPDATE "APP"."__DBGOLD_CDC_CHECKPOINT" SET BINLOG_FILE=?,BINLOG_POSITION=?,GTID=?,UPDATED_AT=CURRENT_TIMESTAMP WHERE JOB_ID=? AND BOOTSTRAP_STATE='completed'`).WillReturnResult(sqlmock.NewResult(0, 0))
			err = a.saveCheckpointTx(t.Context(), tx, Position{Pos: 60})
		} else {
			a := PostgresApplier{schema: "APP", cfg: cfg}
			m.ExpectExec(`UPDATE "APP"."__dbgold_cdc_checkpoint" SET binlog_file=$1,binlog_position=$2,gtid=$3,updated_at=now() WHERE job_id=$4 AND bootstrap_state='completed'`).WillReturnResult(sqlmock.NewResult(0, 0))
			err = a.saveCheckpointTx(t.Context(), tx, Position{Pos: 60})
		}
		require.Error(t, err)
		m.ExpectRollback()
		require.NoError(t, tx.Rollback())
	}
}

func TestManagedCommitUnknownPreventsBlindReplay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		actual      int
		retry, fail bool
	}{
		{"already committed", 80, false, false}, {"rolled back", 60, true, false}, {"other writer", 100, false, true}, {"missing", 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m := newSequenceMock(t)
			a := PostgresApplier{db: db, schema: "APP", jobID: "job", cfg: Config{ManagedCheckpoint: true}}
			expectGuard := func(pos int) {
				m.ExpectBegin()
				m.ExpectQuery(`SELECT binlog_file FROM "APP"."__dbgold_cdc_checkpoint" WHERE job_id=$1 AND bootstrap_state='schema_owner' FOR UPDATE`).WithArgs(schemaOwnerKey).WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow("job"))
				res := sqlmock.NewRows([]string{"file", "pos", "gtid", "state", "hash"})
				if pos > 0 {
					res.AddRow("bin.1", pos, "", "completed", "hash")
				}
				m.ExpectQuery(`SELECT binlog_file,binlog_position,gtid,bootstrap_state,source_schema_hash FROM "APP"."__dbgold_cdc_checkpoint" WHERE job_id=$1 FOR UPDATE`).WithArgs("job").WillReturnRows(res)
			}
			expectWrite := func() {
				expectGuard(60)
				m.ExpectExec(`UPDATE "APP"."__dbgold_cdc_checkpoint" SET binlog_file=$1,binlog_position=$2,gtid=$3,updated_at=now() WHERE job_id=$4 AND bootstrap_state='completed'`).WithArgs("bin.1", int64(80), "", "job").WillReturnResult(sqlmock.NewResult(0, 1))
			}
			expectWrite()
			m.ExpectCommit().WillReturnError(errors.New("network interrupted"))
			expectGuard(tc.actual)
			m.ExpectRollback()
			if tc.retry {
				expectWrite()
				m.ExpectCommit()
			}
			stats, err := applyExistingCheckpoint(t.Context(), &a, nil, Position{File: "bin.1", Pos: 60}, Position{File: "bin.1", Pos: 80}, "hash")
			if tc.fail {
				require.ErrorIs(t, err, ErrUnresolvedTargetCommit)
				require.Equal(t, Stats{}, stats)
			} else {
				require.NoError(t, err)
				require.Equal(t, uint32(80), stats.Position.Pos)
			}
		})
	}
}

func TestPostgresCleanupOnlyDropsVerifiedObjects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		actual  int64
		blocked bool
	}{{"same", 5, false}, {"different", 6, false}, {"view", 5, true}} {
		t.Run(tc.name, func(t *testing.T) {
			db, m := newSequenceMock(t)
			a := PostgresApplier{db: db, schema: "app"}
			m.ExpectBegin()
			tx, err := db.Begin()
			require.NoError(t, err)
			m.ExpectExec(`LOCK TABLE ONLY "app"."failed" IN ACCESS EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
			m.ExpectQuery(postgresObjectIDSQL).WithArgs("app", "failed").WillReturnRows(sqlmock.NewRows([]string{"oid"}).AddRow(tc.actual))
			if tc.actual == 5 {
				e := m.ExpectExec(`DROP TABLE "app"."failed"`)
				if tc.blocked {
					e.WillReturnError(errors.New("view depends on table"))
				} else {
					e.WillReturnResult(sqlmock.NewResult(0, 0))
				}
			}
			err = a.cleanupBootstrap(t.Context(), tx, BootstrapRecord{ExcludedTables: []BootstrapIssue{{Table: "failed", Stage: "data", ObjectID: 5}, {Table: "old", Stage: "schema"}, {Table: "unknown", Stage: "data"}}})
			if tc.actual != 5 {
				require.ErrorContains(t, err, "替换")
			} else if tc.blocked {
				require.ErrorContains(t, err, "view depends on table")
			} else {
				require.NoError(t, err)
			}
			m.ExpectRollback()
			require.NoError(t, tx.Rollback())
		})
	}
}

func TestDamengDeleteCascadeRejectsUnsafeChildren(t *testing.T) {
	for _, mode := range []string{"off_scope", "missing", "denied", "disabled", "trigger", "cascade", "set_null"} {
		t.Run(mode, func(t *testing.T) {
			db, m := newSequenceMock(t)
			cfg := Config{TargetDBType: "dameng", SourceDatabase: "src", TargetSchema: "APP", TableNames: []string{"p", "c"}}
			if mode == "off_scope" {
				cfg.TableNames = []string{"p"}
			}
			action := "CASCADE"
			if mode == "set_null" {
				action = "SET NULL"
			}
			rule := foreignKey{Schema: "src", Table: "c", Name: "sourceFK", Columns: []string{"parent"}, RefColumns: []string{"id"}, OnDelete: action}
			parent := TableInfo{Name: "p", ForeignKeysKnown: true, InboundForeignKeys: []foreignKey{rule}}
			child := TableInfo{Name: "c", ForeignKeysKnown: true}
			m.ExpectBegin()
			tx, err := db.Begin()
			require.NoError(t, err)
			g := damengCascadeGuard{tx: tx, applier: &DamengApplier{schema: "APP", cfg: cfg}, mode: "ROW EXCLUSIVE", visited: map[string]bool{}, tables: map[string]*TableInfo{"c": &child}}
			cols := []string{"owner", "table", "constraint", "action", "status", "name", "parent", "pos"}
			q := m.ExpectQuery(damengDeleteRulesSQL).WithArgs("APP", "P")
			switch mode {
			case "denied":
				q.WillReturnError(errors.New("denied"))
			case "missing":
				q.WillReturnRows(sqlmock.NewRows(cols))
			default:
				status := "ENABLED"
				if mode == "disabled" {
					status = "DISABLED"
				}
				q.WillReturnRows(sqlmock.NewRows(cols).AddRow("APP", "C", "C_FK", action, status, "PARENT", "ID", 1))
			}
			if mode == "trigger" || mode == "cascade" || mode == "set_null" {
				m.ExpectExec(`LOCK TABLE "APP"."C" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
				triggers := sqlmock.NewRows([]string{"table", "name", "status"})
				if mode == "trigger" {
					triggers.AddRow("C", "side_effect", "ENABLED")
				}
				m.ExpectQuery(scopedTestQuery(damengBusinessTriggersSQL)).WithArgs("APP", "C").WillReturnRows(triggers)
			}
			if mode == "cascade" {
				m.ExpectQuery(damengDeleteRulesSQL).WithArgs("APP", "C").WillReturnRows(sqlmock.NewRows(cols))
			}
			err = g.checkDelete(t.Context(), &parent)
			if mode == "cascade" || mode == "set_null" {
				require.NoError(t, err)
				require.NoError(t, g.checkDelete(t.Context(), &parent))
			} else {
				require.Error(t, err)
			}
			m.ExpectRollback()
			require.NoError(t, tx.Rollback())
		})
	}
}

func TestGaussDBCheckpointAndTargetedUpsert(t *testing.T) {
	db, m := newSequenceMock(t)
	a := PostgresApplier{db: db, schema: "app", cfg: Config{TargetDBType: "gaussdb"}}
	require.Equal(t, " ", a.checkpointText(""))
	p := Position{File: " ", GTID: " "}
	a.decodePosition(&p)
	require.Equal(t, Position{}, p)
	tbl := TableInfo{Name: "orders", Columns: []string{"id", "name"}, ColumnTypes: []string{"INT", "VARCHAR"}, LocatorStrategy: LocatorPrimaryKey, LocatorColumns: []string{"id"}}
	for _, n := range []int64{0, 1, 2} {
		m.ExpectExec(`UPDATE "app"."orders" SET "name"=$1 WHERE "id"=$2`).WithArgs("hello", int64(3)).WillReturnResult(sqlmock.NewResult(0, n))
		if n == 0 {
			m.ExpectExec(`INSERT INTO "app"."orders" ("id","name") VALUES ($1,$2)`).WithArgs(int64(3), "hello").WillReturnResult(sqlmock.NewResult(0, 1))
		}
		err := a.insert(t.Context(), db, &tbl, []any{int64(3), "hello"})
		if n == 2 {
			require.ErrorIs(t, err, ErrRowConflict)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestPGConversionsAgreeWithSnapshot(t *testing.T) {
	a := PostgresApplier{}
	tbl := TableInfo{Name: "events", Columns: []string{"txt", "bits", "json", "n"}, ColumnTypes: []string{"TEXT", "BIT", "JSON", "BIGINT"}, ColumnDefinitions: []string{"text", "bit(64)", "json", "bigint unsigned"}, ColumnCharsets: []string{"latin1"}}
	for i, tc := range []struct {
		value    any
		expected string
	}{
		{[]byte{0x63, 0x61, 0x66, 0xe9}, "café"}, {int64(-1), strings.Repeat("1", 64)}, {[]byte(`{"n":12345678901234567890.1234567890}`), `{"n":12345678901234567890.1234567890}`}, {int64(-1), fmt.Sprint(uint64(math.MaxUint64))},
	} {
		actual, err := a.convertValue(&tbl, i, tc.value)
		require.NoError(t, err)
		require.Equal(t, tc.expected, actual)
	}
	_, err := a.convertValue(&tbl, 2, damengJSONDocument{})
	require.ErrorContains(t, err, "精确解码")
}

func TestSequenceGuardRejectsSharedOrUnprovenBindings(t *testing.T) {
	db, m := newSequenceMock(t)
	a := PostgresApplier{db: db, schema: "app"}
	s := postgresSequence{reference: "seq", table: "orders", column: "id"}
	for _, tc := range []struct{ bound, shared bool }{{true, true}, {false, false}, {true, false}} {
		m.ExpectQuery(postgresSequenceBindingSQL).WithArgs("seq", "app", "orders", "id").WillReturnRows(sqlmock.NewRows([]string{"direct", "shared"}).AddRow(tc.bound, tc.shared))
		err := a.verifySequenceBinding(t.Context(), s)
		if tc.bound && !tc.shared {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
}

func TestCDCPrecisionGuards(t *testing.T) {
	number := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	for _, tc := range []struct {
		product, kind, definition, dest string
		precision, scale                int64
		block                           bool
	}{
		{"postgres", "DECIMAL", "decimal(20,4)", "numeric", 20, 4, false},
		{"postgres", "DECIMAL", "decimal(20,4)", "numeric", 22, 3, true},
		{"gaussdb", "DECIMAL", "decimal(20,4)", "numeric", 19, 4, true},
		{"gaussdb", "DECIMAL", "decimal(20,4)", "numeric", 21, 5, false},
		{"dameng", "DECIMAL", "decimal(39,4)", "NUMBER", 38, 4, true},
		{"dameng", "DECIMAL", "decimal(38,4)", "NUMBER", 38, 4, false},
		{"dameng", "DECIMAL", "decimal(20,4)", "DOUBLE", 38, 4, true},
		{"postgres", "TIMESTAMP", "timestamp(6)", "timestamp without time zone", 0, 3, true},
		{"postgres", "DATETIME", "datetime(3)", "timestamp without time zone", 0, 6, false},
		{"gaussdb", "TIME", "time(6)", "time without time zone", 0, 2, true},
		{"dameng", "TIME", "time(6)", "TIME", 0, 0, true},
		{"dameng", "DATETIME", "datetime(6)", "TIMESTAMP", 0, 6, false},
	} {
		cfg := Config{TargetDBType: tc.product, Mode: "include", TargetSchema: "APP"}
		source := TableInfo{Name: "Items", Columns: []string{"Amount"}, ColumnTypes: []string{tc.kind}, ColumnDefinitions: []string{tc.definition}, LocatorStrategy: LocatorFullRow, LocatorColumns: []string{"Amount"}}
		name := targetObjectName(cfg, "Amount")
		target := &targetTableMetadata{ColumnNames: map[string]bool{name: true}, Columns: []targetColumnMetadata{
			{Name: name, DataType: tc.dest, Precision: number(tc.precision), Scale: number(tc.scale), TemporalPrecision: number(tc.scale)},
		}}
		tables := []TableInfo{source}
		meta := targetSchemaMetadata{Tables: map[string]*targetTableMetadata{targetTableName(cfg, source.Name): target}}
		issues := validatePreflightTargetTables(cfg, tables, meta)
		err := checkFrozenLocators(cfg, tables, meta)
		if tc.block {
			require.Contains(t, issues["Items"], name, tc)
			require.ErrorContains(t, err, name, tc)
			require.ErrorContains(t, err, tc.definition, tc)
		} else {
			require.Empty(t, issues, tc)
			require.NoError(t, err, tc)
		}
	}
}

func TestScopedTargetReadAndLockDiagnostics(t *testing.T) {
	db, m := newSequenceMock(t)
	trace := &targetTrace{}
	ctx := context.WithValue(t.Context(), targetTraceKey{}, trace)
	cfg := Config{TargetSchema: "APP", TargetDBType: "postgres"}
	statement := `LOCK TABLE "APP"."Items" IN ROW EXCLUSIVE MODE`
	m.ExpectExec(statement).WillReturnResult(sqlmock.NewResult(0, 0))
	require.NoError(t, lockTargetTables(ctx, db, statement))
	q, err := scopedPostgresQuery(loadTargetTablesSQL, 1, cfg.TargetDBType)
	require.NoError(t, err)
	m.ExpectQuery(q).WithArgs("APP", "Items").WillReturnRows(sqlmock.NewRows([]string{"table"}).AddRow("Items"))
	q, err = scopedPostgresQuery(loadTargetColumnsSQL, 1, cfg.TargetDBType)
	require.NoError(t, err)
	m.ExpectQuery(q).WithArgs("APP", "Items").WillReturnRows(sqlmock.NewRows([]string{"table", "column", "nullable", "default", "identity", "type", "precision", "scale", "fsp"}).AddRow("Items", "Id", "YES", nil, "NO", "integer", 32, 0, nil))
	_, err = loadScopedTargetMetadata(ctx, db, cfg, []TableInfo{{Name: "Items"}}, false)
	require.NoError(t, err)
	require.Equal(t, 2, trace.reads)
	require.Equal(t, 2, trace.rows)
	require.Equal(t, 1, trace.lockCalls)
	require.False(t, trace.firstLock.IsZero())
}

func TestTargetMetadataBatchBounds(t *testing.T) {
	for _, n := range []int{1, 100, 128, 129, 1000, 3000} {
		tables := make([]TableInfo, n)
		for i := range tables {
			tables[i].Name = fmt.Sprintf("Table_%04d", i)
		}
		for _, product := range []string{"dameng", "postgres", "gaussdb"} {
			cfg := Config{TargetDBType: product}
			count, batches := 0, 0
			err := eachTargetBatch(cfg, tables, nil, func(scoped targetMetadataReader) error {
				var names []string
				switch reader := scoped.(type) {
				case scopedPostgresMetadata:
					names = reader.names
				case scopedDamengMetadata:
					names = reader.names
				}
				require.NotEmpty(t, names)
				require.LessOrEqual(t, len(names), 128)
				for _, name := range names {
					require.Equal(t, targetTableName(cfg, tables[count].Name), name)
					count++
				}
				batches++
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, n, count)
			require.Equal(t, (n+127)/128, batches)
		}
	}
}

func TestGaussEmptyTextRejectsBeforeCheckpoint(t *testing.T) {
	for _, action := range []string{"insert", "delete"} {
		db, m := newSequenceMock(t)
		a := PostgresApplier{db: db, schema: "APP", jobID: "job", cfg: Config{TargetDBType: "gaussdb"}}
		table := &TableInfo{Name: "Notes", Columns: []string{"Message"}, ColumnTypes: []string{"VARCHAR"}, LocatorStrategy: LocatorFullRow}
		m.ExpectBegin()
		m.ExpectExec(`LOCK TABLE "APP"."Notes" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
		q, err := scopedPostgresQuery(targetBusinessTriggersSQL, 1, "gaussdb")
		require.NoError(t, err)
		m.ExpectQuery(q).WithArgs("APP", "Notes").WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
		m.ExpectQuery("SELECT CAST('' AS VARCHAR(1)) IS NULL").WillReturnRows(sqlmock.NewRows([]string{"coerces"}).AddRow(true))
		m.ExpectRollback()
		ch := Change{Action: action, Table: table}
		if action == "insert" {
			ch.After = []any{""}
		} else {
			ch.Before = []any{[]byte{}}
		}
		stats, err := a.Apply(t.Context(), []Change{ch}, Position{File: "bin.1", Pos: 80})
		require.ErrorContains(t, err, "Notes 列 Message")
		require.ErrorContains(t, err, "NULL")
		require.Equal(t, Stats{}, stats)
		require.Nil(t, a.checkEmptyText)
	}
}

func TestDurableCheckpointRejectsLostCoordinate(t *testing.T) {
	const sid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	original := Position{File: "bin.1", Pos: 80, GTID: sid + ":1-3:5"}
	require.True(t, sameStoredPosition(original, Position{File: "bin.1", Pos: 80, GTID: sid + ":5:1-3"}))
	for _, bad := range []Position{
		{File: "bin.1", Pos: 80},
		{GTID: original.GTID},
		{File: "bin.1", Pos: 81, GTID: original.GTID},
		{File: "bin.1", Pos: 80, GTID: sid + ":1-3"},
	} {
		require.False(t, sameStoredPosition(original, bad), bad)
		require.False(t, sameStoredPosition(bad, original), bad)
	}
}

func TestManagedUpsertProbesOnlyImplicitForeignKeyUpdates(t *testing.T) {
	db, m := newSequenceMock(t)
	m.ExpectBegin()
	tx, err := db.Begin()
	require.NoError(t, err)
	a := PostgresApplier{db: db, jobID: "job", schema: "app", cfg: Config{TargetDBType: "postgres", TargetSchema: "app", ManagedCheckpoint: true}}
	table := &TableInfo{Name: "orders", Columns: []string{"id", "seq", "state"}, ColumnTypes: []string{"INT", "INT", "VARCHAR"}, LocatorStrategy: LocatorPrimaryKey, LocatorColumns: []string{"id"}, ForeignKeysKnown: true}
	checks := pgForeignKeyChecks{
		extraUnique: map[string]bool{"orders": true},
		rules: map[string][]postgresForeignKey{"orders": {
			{rule: foreignKey{Schema: "outside", Table: "child", Name: "fk", OnUpdate: "CASCADE", Columns: []string{"ref"}, RefColumns: []string{"seq"}}, enabled: true},
		}},
		visited: map[pgForeignKeyVisit]bool{},
	}
	m.ExpectExec(`LOCK TABLE "app"."orders" IN SHARE ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
	probe := `SELECT 1 FROM "app"."orders" WHERE "id"=$1 AND ("seq" IS DISTINCT FROM $2) LIMIT 1`
	for _, action := range []string{"insert", "update"} {
		ch := Change{Action: action, Table: table, After: []any{int64(1), int64(9), "new"}}
		if action == "update" {
			ch.Before = []any{int64(1), int64(9), "old"}
		}
		m.ExpectQuery(probe).WithArgs(int64(1), int64(9)).WillReturnRows(sqlmock.NewRows([]string{"hit"}).AddRow(1))
		err = a.checkForeignKeyActions(t.Context(), tx, ch, &checks)
		require.ErrorContains(t, err, `"outside"."child"`)
		m.ExpectQuery(probe).WithArgs(int64(1), int64(9)).WillReturnRows(sqlmock.NewRows([]string{"hit"}))
		require.NoError(t, a.checkForeignKeyActions(t.Context(), tx, ch, &checks))
	}
	// The source changed the alternate key itself. The existing cascade
	// checks must still reject a dependency not in the task's frozen scope.
	err = a.checkForeignKeyActions(t.Context(), tx, Change{Action: "update", Table: table, Before: []any{int64(1), int64(8), "old"}, After: []any{int64(1), int64(9), "new"}}, &checks)
	require.ErrorContains(t, err, "outside.child")
	m.ExpectRollback()
	require.NoError(t, tx.Rollback())
}
