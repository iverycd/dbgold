package target

import (
	"math"
	"math/big"
	"regexp"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestPGFamilyWritersQuoteAndRollback(t *testing.T) {
	for _, product := range pgSequenceProducts {
		t.Run(product, func(t *testing.T) {
			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			w := pgSequenceWriter(db, `S"1`, product)
			m.ExpectBegin()
			prep := m.ExpectPrepare(regexp.QuoteMeta(`COPY "S""1"."a""b" ("I""D", "payload") FROM STDIN`))
			prep.ExpectExec().WithArgs(int64(5), []byte{1, 0, 255}).WillReturnResult(sqlmock.NewResult(0, 1))
			prep.ExpectExec().WithoutArgs().WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
			require.NoError(t, w.CopyData(t.Context(), `a"b`, []string{`I"D`, "payload"}, nil, [][]any{{int64(5), []byte{1, 0, 255}}}))
			drop := `DROP TABLE "S""1"."a""b"`
			create := `CREATE TABLE "S""1"."a""b" (id bigint)`
			for _, failedDrop := range []bool{true, false} {
				m.ExpectBegin()
				m.ExpectExec(regexp.QuoteMeta(`SET LOCAL search_path TO "S""1"`)).WillReturnResult(sqlmock.NewResult(0, 0))
				stmt := m.ExpectExec(regexp.QuoteMeta(drop))
				if !failedDrop {
					stmt.WillReturnResult(sqlmock.NewResult(0, 0))
					stmt = m.ExpectExec(regexp.QuoteMeta(create))
				}
				raw := &pq.Error{Code: "2BP01", Message: "old relation still in use"}
				stmt.WillReturnError(raw)
				m.ExpectRollback()
				var events []repair.Event
				ctx := repair.WithObserver(t.Context(), func(e repair.Event) error { events = append(events, e); return nil })
				err = ExecPGFamily(ctx, w, []dialect.Statement{{SQL: drop}, {SQL: create}})
				require.ErrorIs(t, err, raw)
				require.NotEmpty(t, failure.DriverDiagnostic(err))
				if failedDrop {
					require.Len(t, events, 2)
					require.Equal(t, "failed", events[1].Status)
				} else {
					require.Len(t, events, 4)
					require.Equal(t, "rolled_back", events[3].Status)
				}
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestPGFamilyRelationRejectsChildrenEvenInInclude(t *testing.T) {
	w, m := repairPGMock(t)
	w.pgCatalog().profile = source.PGProfile{Catalog: "pg_catalog", Schema: "app"}
	for _, tc := range []struct {
		name, kind string
		child      bool
	}{
		{"leaf", "r", true}, {"intermediate", "p", true}, {"regular", "r", false}, {"root", "p", false},
	} {
		m.ExpectQuery(`SELECT c.relkind, EXISTS .*"pg_catalog".pg_inherits i WHERE i.inhrelid=c.oid`).
			WithArgs("app", tc.name).WillReturnRows(sqlmock.NewRows([]string{"kind", "child"}).AddRow(tc.kind, tc.child))
		kind, err := PGFamilyRelation(WithDeferredConstraintChecks(t.Context()), w, tc.name)
		if tc.child {
			require.ErrorContains(t, err, "不能单独迁移")
			require.Empty(t, kind)
		} else {
			require.NoError(t, err)
			require.Equal(t, tc.kind, kind)
		}
	}
	require.NoError(t, m.ExpectationsWereMet())
}

func TestPGFamilyAppendScopeAndDeferredChecks(t *testing.T) {
	for _, tc := range []struct {
		label              string
		deferred           bool
		typ, trigger, want string
	}{
		{"matching include", true, "integer", "", ""},
		{"bad type even in include", true, "text", "", "不兼容"},
		{"include business trigger", true, "integer", "audit", "audit"},
		{"all extra NOT NULL", false, "integer", "", "NOT NULL"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			w := pgSequenceWriter(db, "App", "kingbase")
			w.(interface{ pgCatalog() *pgFamilyCatalog }).pgCatalog().profile = source.PGProfile{Catalog: "sys_catalog", Schema: "App"}
			m.ExpectQuery(`SELECT has_table_privilege.*"sys_catalog".pg_class`).WithArgs("App", "a").WillReturnRows(sqlmock.NewRows([]string{"insert", "read", "security"}).AddRow(true, true, false))
			required := "a.attnotnull"
			if tc.deferred {
				required = "FALSE"
			}
			m.ExpectQuery(`SELECT a.attname,format_type.*,''.*,`+required+`,.*"sys_catalog".pg_attribute`).WithArgs("App", "a").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "ns", "gen", "id", "required", "default"}).AddRow("id", tc.typ, "sys_catalog", "", "", true, ""))
			ctx := t.Context()
			if tc.deferred {
				ctx = WithDeferredConstraintChecks(ctx)
				require.NoError(t, PGFamilyRebuildIndex(ctx, w, "a", "a_pk"))
				incoming, err := PGFamilyIncoming(ctx, w, "a")
				require.NoError(t, err)
				require.Empty(t, incoming)
				if tc.typ == "integer" {
					rows := sqlmock.NewRows([]string{"table", "trigger"})
					if tc.trigger != "" {
						rows.AddRow("a", tc.trigger)
					}
					m.ExpectQuery(`WITH RECURSIVE scope.*"sys_catalog".pg_trigger`).WithArgs("App", "a").WillReturnRows(rows)
				}
			}
			err = CheckPGFamilyAppend(ctx, w, "a", &source.TableDDLInfo{Columns: []source.ColumnInfo{{Name: "id", DataType: "int4", TypeSchema: "pg_catalog", IsNullable: true}}})
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestPGFamilyAdvanceKeepsOffsetAndNeverRewinds(t *testing.T) {
	for _, tc := range []struct {
		last, step, extreme int64
		called              bool
		want                string
	}{
		{5, 7, 22, false, "26"}, {5, 7, 5, false, "12"}, {5, 7, 5, true, ""}, {5, 7, 11, true, ""},
		{-2, -4, -11, false, "-14"}, {-2, -4, -10, true, "-14"}, {-2, -4, -4, true, ""},
		{math.MaxInt64 - 2, 2, math.MaxInt64 - 2, false, "9223372036854775807"},
		{math.MinInt64 + 2, -2, math.MinInt64 + 2, false, "-9223372036854775808"},
		{math.MaxInt64, 1, 1, true, "error"}, {math.MinInt64, -1, 0, true, "error"}, {2, 0, 10, false, "error"},
	} {
		s := pgFamilySequenceState{last: tc.last, step: tc.step, min: math.MinInt64, max: math.MaxInt64, called: tc.called}
		got, err := s.advance(big.NewInt(tc.extreme))
		if tc.want == "error" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		if tc.want == "" {
			require.Nil(t, got)
		} else {
			require.Equal(t, tc.want, got.String())
		}
	}
}

func TestPGFamilyColumnTypes(t *testing.T) {
	for _, tc := range []struct {
		src, dst string
		fits     bool
	}{
		{"bigint", "integer", false}, {"integer", "bigint", true}, {"character varying(8)", "text", true},
		{"varchar(8)", "varchar(7)", false}, {"varchar(8)", "varchar(12)", true},
		{"numeric(12,3)", "numeric(14,4)", true}, {"numeric(12,3)", "numeric(12,4)", false},
		{"numeric(12,3)", "numeric(19,2)", false}, {"numeric", "numeric(25,4)", false},
		{"timestamp(6) without time zone", "timestamp(6) with time zone", false},
		{"numeric(12,3)[]", "numeric", false}, {"integer[]", "integer[]", true},
	} {
		c := source.ColumnInfo{TypeSchema: "pg_catalog", FormattedType: tc.src, Length: 8, Precision: 12, Scale: 3}
		require.Equal(t, tc.fits, pgFamilyColumnFits(c, "pg_catalog", tc.dst), tc.src+" to "+tc.dst)
	}
	require.False(t, pgFamilyColumnFits(source.ColumnInfo{TypeSchema: "pg_catalog", FormattedType: "integer"}, "custom", "integer"))
}

func TestPGFamilySequenceLockRechecksAllocation(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := pgSequenceWriter(db, "app", "postgres")
	w.(interface{ pgCatalog() *pgFamilyCatalog }).pgCatalog().profile = source.PGProfile{Catalog: "pg_catalog", Schema: "app"}
	bindings := func() {
		m.ExpectQuery("WITH cols AS .*").WithArgs("app", "t").WillReturnRows(sqlmock.NewRows([]string{"column", "ns", "name", "id", "direct", "shared"}).AddRow("id", "app", "seq", 123, true, false))
	}
	state := func(last int64) {
		m.ExpectQuery("SELECT last_value,is_called,increment_by.*").WillReturnRows(sqlmock.NewRows([]string{"last", "called", "step", "min", "max", "cycle"}).AddRow(last, true, 3, 1, 1000, false))
	}
	bindings()
	m.ExpectBegin()
	m.ExpectExec(`LOCK TABLE "app"."t"`).WillReturnResult(sqlmock.NewResult(0, 0))
	bindings()
	state(1)
	m.ExpectQuery(regexp.QuoteMeta(`SELECT MAX("id") FROM "app"."t"`)).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(16))
	m.ExpectExec(`ALTER SEQUENCE "app"."seq" NO CYCLE`).WillReturnResult(sqlmock.NewResult(0, 0))
	// A concurrent nextval already crossed the high-water mark before the lock.
	state(22)
	m.ExpectCommit()
	warnings, err := AdvancePGFamilySequences(t.Context(), w, "t")
	require.NoError(t, err)
	require.Empty(t, warnings)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestPGFamilyObjectReuseRequiresMatchingDefinition(t *testing.T) {
	for _, tc := range []struct {
		kind, want, got string
		ok              bool
	}{
		{"index", `ALTER TABLE "app"."a" ADD CONSTRAINT "u" UNIQUE ("id")`, "UNIQUE (id)", true},
		{"primary_key", `ALTER TABLE "app"."a" ADD CONSTRAINT "u" PRIMARY KEY ("id")`, "PRIMARY KEY (other)", false},
		{"check", `ALTER TABLE "app"."a" ADD CONSTRAINT "u" CHECK (name='Foo')`, "CHECK (name='foo')", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			w := pgSequenceWriter(db, "app", "postgres")
			w.(interface{ pgCatalog() *pgFamilyCatalog }).pgCatalog().profile = source.PGProfile{Catalog: "pg_catalog", Schema: "app"}
			m.ExpectBegin()
			for i := 0; i < 2; i++ {
				m.ExpectExec("SET LOCAL search_path").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectQuery("SELECT pg_get_constraintdef").WithArgs("app", "a", "u").WillReturnRows(sqlmock.NewRows([]string{"def"}).AddRow(tc.got))
				if tc.ok {
					break
				}
			}
			m.ExpectRollback()
			ok, err := PGFamilyReuse(t.Context(), w, tc.kind, "a", "u", tc.want)
			require.Equal(t, tc.ok, ok)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "不一致")
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestPGFamilyCommentReuse(t *testing.T) {
	const (
		table    = `T."x`
		col      = `Field."1`
		name     = table + "." + col
		tableDDL = `COMMENT ON TABLE "app"."T.""x" IS 'Bob''s  table'`
		colDDL   = `COMMENT ON COLUMN "app"."T.""x"."Field.""1" IS 'a.b''s; 记录'`
	)
	for _, tc := range []struct {
		label, object, ddl string
		value              any
		reuse              bool
		want               string
	}{
		{"table", table, tableDDL, "Bob's  table", true, ""},
		{"column", name, colDDL, "a.b's; 记录", true, ""},
		{"different whitespace", table, tableDDL, "Bob's table", false, "未覆盖"},
		{"different case", name, colDDL, "A.b's; 记录", false, "未覆盖"},
		{"wrong owner", name, tableDDL, "Bob's  table", false, "未覆盖"},
		{"unset", name, colDDL, nil, false, ""},
		{"missing column", name, colDDL, nil, false, "不存在"},
		{"bad prefix", "T.some_column", colDDL, nil, false, "不匹配"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			w, m := repairPGMock(t)
			w.pgCatalog().profile = source.PGProfile{Catalog: "pg_catalog", Schema: "app"}
			rows := sqlmock.NewRows([]string{"description"})
			if tc.label != "missing column" {
				rows.AddRow(tc.value)
			}
			switch tc.object {
			case table:
				m.ExpectQuery(`SELECT "pg_catalog".obj_description`).WithArgs("app", table).WillReturnRows(rows)
			case name:
				m.ExpectQuery(`SELECT "pg_catalog".col_description.*NOT a.attisdropped`).WithArgs("app", table, col).WillReturnRows(rows)
			}
			ok, err := PGFamilyReuse(WithDeferredConstraintChecks(t.Context()), w, "comment", table, tc.object, tc.ddl)
			require.Equal(t, tc.reuse, ok)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}
