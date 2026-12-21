package source

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func oracleGaussTriggerRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_NAME", "TRIGGER_BODY"})
}

func oracleGaussPositionRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"LAST_NUMBER", "INCREMENT_BY", "CYCLE_FLAG"})
}

func TestOracleGaussSequencesScopeAndBindings(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	db.SetMaxOpenConns(1)
	r := &OracleReader{db: db, owner: "APP"}
	for _, tables := range [][]string{nil, {}} {
		seqs, err := r.GetOracleGaussSequences(t.Context(), tables)
		require.NoError(t, err)
		require.Empty(t, seqs)
	}
	query := `FROM ALL_TRIGGERS WHERE OWNER = :1 AND TABLE_OWNER = OWNER AND STATUS = 'ENABLED' ` +
		`AND TRIGGER_TYPE = 'BEFORE EACH ROW' AND TRIGGERING_EVENT LIKE '%INSERT%' AND TABLE_NAME IN \(:2,:3\)$`
	mock.ExpectQuery(query).WithArgs("APP", "O'Brien", "订单").WillReturnRows(oracleGaussTriggerRows().
		AddRow("O'BRIEN", `SELECT wrong.NEXTVAL INTO :NEW.ID FROM DUAL;`).
		AddRow("订单", `begin
			-- SELECT ignored.NEXTVAL INTO :NEW.Wrong FROM DUAL;
			/* SELECT another.NEXTVAL INTO :NEW.Wrong FROM DUAL; */
			log('SELECT wrong.NEXTVAL INTO :NEW.Bad FROM DUAL;');
			log(q'[don't SELECT ignored.NEXTVAL INTO :NEW.Bad FROM DUAL;]');
			:NEW.OTHER := assign_only.NEXTVAL;
			IF :NEW.FLAG IS NULL THEN
				select "OtherOwner"."MiXeDSeq".nextval into:new."Id" from dual;
			END IF;
			SELECT app.seq$2.nextval INTO :New.编号 FROM DUAL;
		end;`).
		AddRow("O'Brien", `BEGIN SELECT seq$2.NEXTVAL INTO :NEW.Id FROM DUAL; END;`).
		AddRow("O'Brien", `BEGIN SELECT APP."SEQ$2".NEXTVAL INTO :NEW.ID FROM DUAL; END;`).
		AddRow("订单", nil)).RowsWillBeClosed()
	mock.ExpectQuery("FROM ALL_SEQUENCES").WithArgs("APP", "SEQ$2").
		WillReturnRows(oracleGaussPositionRows().AddRow("1", "1", "N"))
	mock.ExpectQuery("FROM ALL_SEQUENCES").WithArgs("OtherOwner", "MiXeDSeq").
		WillReturnRows(oracleGaussPositionRows().AddRow("1201", "10", "N"))
	tables := []string{"订单", "O'Brien", "订单"}
	seqs, err := r.GetOracleGaussSequences(t.Context(), tables)
	require.NoError(t, err)
	require.Equal(t, []string{"订单", "O'Brien", "订单"}, tables)
	require.Equal(t, []SequenceInfo{
		{TableName: "O'Brien", ColumnName: "ID", StartValue: 1, OracleGauss: &OracleGaussSequence{Name: "APP.SEQ$2"}},
		{TableName: "订单", ColumnName: "Id", StartValue: 1201, OracleGauss: &OracleGaussSequence{Name: "OtherOwner.MiXeDSeq"}},
		{TableName: "订单", ColumnName: "编号", StartValue: 1, OracleGauss: &OracleGaussSequence{Name: "APP.SEQ$2"}},
	}, seqs)
	require.NotSame(t, seqs[0].OracleGauss, seqs[2].OracleGauss)
}

func TestOracleGaussSequencesConflictingReferences(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &OracleReader{db: db, owner: "APP"}
	mock.ExpectQuery("FROM ALL_TRIGGERS").WithArgs("APP", "T").WillReturnRows(oracleGaussTriggerRows().
		AddRow("T", `SELECT S.NEXTVAL INTO :NEW.id FROM dual;`).
		AddRow("T", `SELECT Other.S.NEXTVAL INTO :NEW.id FROM dual;`).
		AddRow("T", `SELECT S.NEXTVAL INTO :NEW.id FROM dual;`).
		AddRow("T", `SELECT Good.NEXTVAL INTO :NEW.OK FROM dual;`))
	mock.ExpectQuery("FROM ALL_SEQUENCES").WithArgs("APP", "GOOD").
		WillReturnRows(oracleGaussPositionRows().AddRow("21", "1", "N"))
	seqs, err := r.GetOracleGaussSequences(t.Context(), []string{"T"})
	require.NoError(t, err)
	require.Len(t, seqs, 2)
	require.Equal(t, "ID", seqs[0].ColumnName)
	require.Contains(t, seqs[0].Unsupported, "多个源序列")
	require.Equal(t, "metadata", seqs[0].FailureStage)
	require.Equal(t, "OK", seqs[1].ColumnName)
	require.Empty(t, seqs[1].Unsupported)
	require.EqualValues(t, 21, seqs[1].StartValue)
}

func TestOracleGaussSequencePositions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rows        *sqlmock.Rows
		err         error
		start       int64
		warn        string
		unsupported string
	}{
		{name: "first", rows: oracleGaussPositionRows().AddRow("1", "1", "N"), start: 1},
		{name: "largest", rows: oracleGaussPositionRows().AddRow("9223372036854775807", "1", "N"), start: math.MaxInt64},
		{name: "permission", err: errors.New("ORA-01031: insufficient privileges"), start: 1, warn: "ORA-01031"},
		{name: "missing", rows: oracleGaussPositionRows(), start: 1, warn: "no rows"},
		{name: "null", rows: oracleGaussPositionRows().AddRow(nil, "1", "N"), start: 1, warn: "为空"},
		{name: "overflow", rows: oracleGaussPositionRows().AddRow("9223372036854775808", "1", "N"), unsupported: "超出范围"},
		{name: "invalid", rows: oracleGaussPositionRows().AddRow("2.5", "1", "N"), unsupported: "整数"},
		{name: "cycle", rows: oracleGaussPositionRows().AddRow("1", "1", "Y"), unsupported: "非循环"},
		{name: "descending", rows: oracleGaussPositionRows().AddRow("10", "-1", "N"), unsupported: "递增"},
		{name: "cancelled", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &OracleReader{db: db, owner: "APP"}
			mock.ExpectQuery("FROM ALL_TRIGGERS").WithArgs("APP", "T").WillReturnRows(oracleGaussTriggerRows().
				AddRow("T", `BEGIN SELECT seq.NEXTVAL INTO :NEW.id FROM dual; END;`))
			expect := mock.ExpectQuery(`SELECT TO_CHAR\(LAST_NUMBER.*FROM ALL_SEQUENCES WHERE SEQUENCE_OWNER = :1 AND SEQUENCE_NAME = :2`).WithArgs("APP", "SEQ")
			if tc.err != nil {
				expect.WillReturnError(tc.err)
			} else {
				expect.WillReturnRows(tc.rows)
			}
			seqs, err := r.GetOracleGaussSequences(t.Context(), []string{"T"})
			if tc.err == context.Canceled {
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, seqs)
				return
			}
			require.NoError(t, err)
			require.Len(t, seqs, 1)
			s := seqs[0]
			require.Equal(t, tc.start, s.StartValue)
			require.Equal(t, "APP.SEQ", s.OracleGauss.Name)
			if tc.warn == "" {
				require.Empty(t, s.OracleGauss.ReadError)
			} else {
				require.Contains(t, s.OracleGauss.ReadError, tc.warn)
			}
			if tc.unsupported == "" {
				require.Empty(t, s.Unsupported)
			} else {
				require.Contains(t, s.Unsupported, tc.unsupported)
				require.Equal(t, "metadata", s.FailureStage)
			}
		})
	}
}

func TestOracleGaussSequencesRejectIncompleteScope(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &OracleReader{db: db, owner: "APP"}
	tables := make([]string, 501)
	args := []driver.Value{"APP"}
	for i := range tables {
		tables[i] = fmt.Sprintf("T%03d", i)
		args = append(args, tables[i])
	}
	mock.ExpectQuery("FROM ALL_TRIGGERS").WithArgs(args[:501]...).WillReturnRows(oracleGaussTriggerRows().
		AddRow("T000", `SELECT S.NEXTVAL INTO :NEW.ID FROM dual;`)).RowsWillBeClosed()
	failure := errors.New("trigger catalog inaccessible")
	mock.ExpectQuery("FROM ALL_TRIGGERS").WithArgs("APP", "T500").WillReturnRows(oracleGaussTriggerRows().
		AddRow("T500", "").RowError(0, failure)).RowsWillBeClosed()
	seqs, err := r.GetOracleGaussSequences(t.Context(), tables)
	require.ErrorIs(t, err, failure)
	require.Nil(t, seqs)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	seqs, err = r.GetOracleGaussSequences(ctx, tables)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, seqs)
}
