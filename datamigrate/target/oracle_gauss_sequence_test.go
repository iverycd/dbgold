package target

import (
	"errors"
	"math"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func gaussSequenceFixture(t *testing.T) (*GaussDBWriter, sqlmock.Sqlmock, source.SequenceInfo) {
	t.Helper()
	db, m, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		require.NoError(t, m.ExpectationsWereMet())
		_ = db.Close()
	})
	w := pgSequenceWriter(db, "App", "gaussdb").(*GaussDBWriter)
	return w, m, source.SequenceInfo{TableName: "Orders", ColumnName: "ID", StartValue: 101, OracleGauss: &source.OracleGaussSequence{Name: "APP.S"}}
}

func expectGaussColumn(m sqlmock.Sqlmock, s source.SequenceInfo) *sqlmock.ExpectedQuery {
	d := dialect.NewPostgres("gaussdb")
	return m.ExpectQuery(oracleGaussColumnSQL).WithArgs("App", s.TableName, s.ColumnName, dialect.SequenceName(d, s), d.QualifyTable("App", s.TableName))
}

func gaussSequenceColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"type", "kind", "owned", "def", "expected", "reusable"})
}

func expectGaussMax(m sqlmock.Sqlmock, seq source.SequenceInfo) *sqlmock.ExpectedQuery {
	d := dialect.NewPostgres("gaussdb")
	return m.ExpectQuery("SELECT MAX(" + d.QuoteIdent(seq.ColumnName) + ") FROM " + d.QualifyTable("App", seq.TableName))
}

func expectGaussFloor(m sqlmock.Sqlmock, s source.SequenceInfo, typ string, exists bool, extreme any) {
	rows := gaussSequenceColumnRows()
	if exists {
		rows.AddRow(typ, "S", true, "nextval('s'::regclass)", "nextval('s'::regclass)", true)
	} else {
		rows.AddRow(typ, nil, nil, nil, nil, true)
	}
	expectGaussColumn(m, s).WillReturnRows(rows)
	expectGaussMax(m, s).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(extreme))
}

func expectGaussLocal(m sqlmock.Sqlmock, s pgFamilySequenceState) {
	m.ExpectQuery(`SELECT last_value,is_called,increment_by,min_value,max_value,is_cycled FROM "App"."seq_Orders_ID"`).
		WillReturnRows(sqlmock.NewRows([]string{"last", "called", "step", "min", "max", "cycle"}).AddRow(s.last, s.called, s.step, s.min, s.max, s.cycle))
}

func TestOracleGaussSequenceCreateFloor(t *testing.T) {
	for _, tc := range []struct {
		name, typ string
		source    int64
		extreme   any
		want      int64
	}{
		{"empty with source", "bigint", 81, nil, 81},
		{"empty without source", "numeric", 1, nil, 1},
		{"negative rows", "smallint", 0, -100, 1},
		{"keep source", "integer", 101, 80, 101},
		{"copied high ID", "integer", 12, 800, 801},
		{"numeric decimal zeros", "numeric(9, 2)", 1, "123.00", 124},
		{"wide numeric", "decimal(38,0)", 1, "9007199254740993", 9007199254740994},
		{"upper boundary", "bigint", 1, math.MaxInt64 - 1, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m, seq := gaussSequenceFixture(t)
			seq.StartValue = tc.source
			expectGaussFloor(m, seq, tc.typ, false, tc.extreme)
			ss, next, err := w.PrepareOracleGaussSequence(t.Context(), seq, "App")
			require.NoError(t, err)
			require.Equal(t, tc.want, next)
			seq.StartValue = tc.want
			require.Equal(t, w.dia.SequenceStatements("App", seq, "App"), ss)
		})
	}
}

func TestOracleGaussSequenceColumnRangeFailures(t *testing.T) {
	for _, tc := range []struct {
		typ, extreme string
		start        int64
	}{
		{"smallint", "32767", 1},
		{"int4", "2147483647", 1},
		{"bigint", "9223372036854775807", 1},
		{"numeric(38,0)", "123456789123456789123456789", 1},
		{"decimal(5,2)", "999.00", 1},
		{"decimal(5,2)", "1.00", 1000},
		{"numeric", "1.50", 1},
		{"numeric", "NaN", 1},
	} {
		t.Run(tc.typ+tc.extreme, func(t *testing.T) {
			w, m, seq := gaussSequenceFixture(t)
			seq.StartValue = tc.start
			expectGaussFloor(m, seq, tc.typ, false, tc.extreme)
			ss, _, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
			require.Error(t, err)
			require.Empty(t, ss)
		})
	}
}

func TestOracleGaussSequenceRejectsAmbiguousMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, typ, kind string
		owner, def      any
		safe            bool
	}{
		{"same name table", "bigint", "r", nil, nil, true},
		{"other ownership", "bigint", "S", false, nil, true},
		{"another default", "bigint", "S", nil, "nextval('other'::regclass)", true},
		{"changed default", "bigint", "S", true, "42", true},
		{"dependent table", "bigint", "S", nil, nil, false},
		{"noninteger type", "real", "S", nil, nil, true},
		{"no integer digits", "numeric(2,2)", "S", nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m, seq := gaussSequenceFixture(t)
			expectGaussColumn(m, seq).WillReturnRows(gaussSequenceColumnRows().AddRow(tc.typ, tc.kind, tc.owner, tc.def, "nextval('s'::regclass)", tc.safe))
			ss, _, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
			require.Error(t, err)
			require.Empty(t, ss)
		})
	}
}

func TestOracleGaussSequenceReuse(t *testing.T) {
	for _, tc := range []struct {
		name            string
		last, step      int64
		called, advance bool
		want            int64
	}{
		{"keep uncalled ahead", 400, 1, false, false, 400},
		{"keep called ahead", 400, 1, true, false, 401},
		{"called exactly at floor", 100, 1, true, false, 101},
		{"advance to source", 50, 1, true, true, 101},
		{"preserve step offset", 3, 5, false, true, 103},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m, seq := gaussSequenceFixture(t)
			expectGaussFloor(m, seq, "bigint", true, 80)
			expectGaussLocal(m, pgFamilySequenceState{last: tc.last, called: tc.called, step: tc.step, min: 1, max: math.MaxInt64})
			ss, next, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
			require.NoError(t, err)
			require.Equal(t, tc.want, next)
			want := w.dia.SequenceStatements("App", seq, "")[1:]
			if tc.advance {
				want = append(want, dialect.Statement{SQL: oracleGaussSetval("App", "seq_Orders_ID", tc.want)})
			}
			require.Equal(t, want, ss)
		})
	}
}

func TestOracleGaussSequenceUnsafeState(t *testing.T) {
	for _, s := range []pgFamilySequenceState{
		{last: 100, min: 1, max: 200, step: 1, cycle: true},
		{last: 100, min: 1, max: 200, step: -1},
		{last: 10, min: 1, max: 100, step: 1},
		{last: 99, min: 1, max: 102, step: 5},
		{last: math.MaxInt64, min: 1, max: math.MaxInt64, step: 1, called: true},
		{last: 32767, min: 1, max: math.MaxInt64, step: 1, called: true},
	} {
		w, m, seq := gaussSequenceFixture(t)
		expectGaussFloor(m, seq, "smallint", true, 1)
		expectGaussLocal(m, s)
		ss, _, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
		require.Error(t, err)
		require.Empty(t, ss)
	}
}

func TestOracleGaussSequenceDistributedState(t *testing.T) {
	for _, mode := range []string{"ahead", "behind", "unavailable", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			w, m, seq := gaussSequenceFixture(t)
			seq.OracleGauss.Distributed = true
			expectGaussFloor(m, seq, "bigint", true, 150)
			m.ExpectQuery(`SELECT increment_by,min_value,max_value,is_cycled FROM "App"."seq_Orders_ID"`).
				WillReturnRows(sqlmock.NewRows([]string{"step", "min", "max", "cycle"}).AddRow(1, 1, 10000, false))
			q := m.ExpectQuery(oracleGaussGlobalSQL).WithArgs(`"App"."seq_Orders_ID"`)
			switch mode {
			case "ahead":
				q.WillReturnRows(sqlmock.NewRows([]string{"last", "called"}).AddRow("250", true))
			case "behind":
				q.WillReturnRows(sqlmock.NewRows([]string{"last", "called"}).AddRow("80", true))
			case "unknown":
				q.WillReturnRows(sqlmock.NewRows([]string{"last", "called"}).AddRow(nil, false))
			default:
				q.WillReturnError(errors.New("GTM not available"))
			}
			ss, next, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
			switch mode {
			case "ahead":
				require.NoError(t, err)
				require.EqualValues(t, 251, next)
				require.NotContains(t, dialect.JoinSQL(ss), "setval(")
			case "behind":
				require.NoError(t, err)
				require.EqualValues(t, 151, next)
				require.Equal(t, `SELECT setval('"App"."seq_Orders_ID"'::regclass, 151, false)`, ss[len(ss)-1].SQL)
			default:
				require.ErrorContains(t, err, "GTM")
				require.Empty(t, ss)
			}
		})
	}
}

func TestOracleGaussSequenceQuotingAndCurrentSchema(t *testing.T) {
	w, m, seq := gaussSequenceFixture(t)
	w.schema = ""
	seq.TableName, seq.ColumnName = `O'rders`, `I"D`
	m.ExpectQuery("SELECT current_schema()").WillReturnRows(sqlmock.NewRows([]string{"schema"}).AddRow("App"))
	expectGaussFloor(m, seq, "numeric", false, "200")
	ss, _, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
	require.NoError(t, err)
	require.Empty(t, w.schema)
	require.Equal(t, `ALTER TABLE "App"."O'rders" ALTER COLUMN "I""D" SET DEFAULT nextval('"App"."seq_O''rders_I""D"')`, ss[1].SQL)
	require.Equal(t, `ALTER SEQUENCE "App"."seq_O'rders_I""D" OWNED BY "App"."O'rders"."I""D"`, ss[2].SQL)
	require.Equal(t, `SELECT setval('"App"."seq_O''rders_I""D"'::regclass, 201, false)`, oracleGaussSetval("App", dialect.SequenceName(w.dia, seq), 201))
}

func TestOracleGaussSequenceExecuteAdvance(t *testing.T) {
	for _, mode := range []string{"advance", "stale", "write error", "mismatch"} {
		t.Run(mode, func(t *testing.T) {
			w, m, seq := gaussSequenceFixture(t)
			state := pgFamilySequenceState{last: 35, min: 1, max: 1000, step: 1, called: true}
			expectGaussFloor(m, seq, "bigint", true, 150)
			expectGaussLocal(m, state)
			ss, _, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
			require.NoError(t, err)
			require.Len(t, ss, 3)
			for _, st := range ss[:2] {
				m.ExpectExec(st.SQL).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			if mode == "stale" {
				state.last = 400
			}
			expectGaussFloor(m, seq, "bigint", true, 150)
			expectGaussLocal(m, state)
			fail := errors.New("permission denied")
			if mode != "stale" {
				e := m.ExpectExec(ss[2].SQL)
				if mode == "write error" {
					e.WillReturnError(fail)
				} else {
					e.WillReturnResult(sqlmock.NewResult(0, 0))
					state.last, state.called = 151, mode == "mismatch"
					expectGaussLocal(m, state)
				}
			}
			var events []repair.Event
			ctx := repair.WithObserver(t.Context(), func(e repair.Event) error { events = append(events, e); return nil })
			err = w.ExecuteOracleGaussSequence(ctx, seq, ss)
			switch mode {
			case "stale":
				require.ErrorContains(t, err, "过期")
				require.Len(t, events, 4)
			case "write error":
				require.ErrorIs(t, err, fail)
				require.Equal(t, "failed", events[5].Status)
			case "mismatch":
				require.ErrorContains(t, err, "核验失败")
			default:
				require.NoError(t, err)
				for i, st := range ss {
					require.Equal(t, repair.Event{SQL: st.SQL, Status: "running"}, events[2*i])
					require.Equal(t, repair.Event{SQL: st.SQL, Status: "succeeded"}, events[2*i+1])
				}
			}
		})
	}
}

func TestOracleGaussSequenceTargetReadError(t *testing.T) {
	w, m, seq := gaussSequenceFixture(t)
	dbErr := errors.New("target unavailable")
	expectGaussColumn(m, seq).WillReturnRows(gaussSequenceColumnRows().AddRow("bigint", nil, nil, nil, nil, true))
	expectGaussMax(m, seq).WillReturnError(dbErr)
	ss, _, err := w.PrepareOracleGaussSequence(t.Context(), seq, "")
	require.ErrorIs(t, err, dbErr)
	require.Empty(t, ss)
}
