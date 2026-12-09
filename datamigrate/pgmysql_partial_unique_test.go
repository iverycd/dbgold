package datamigrate

import (
	"context"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLPartialUniqueAcceptsOnlyEquivalentPredicate(t *testing.T) {
	for _, tc := range []struct {
		where, unsupported string
		unique, expected   bool
	}{
		{"((batchguid IS NOT NULL))", "部分索引", true, true},
		{`"batchguid" IS NOT NULL`, "部分索引", true, true},
		{"provincecode IS NOT NULL", "部分索引", true, false},
		{"batchguid IS NULL", "部分索引", true, false},
		{"batchguid IS NOT NULL AND provincecode <> 'X'", "部分索引", true, false},
		{"batchguid IS NOT NULL", "部分索引", false, false},
		{"batchguid IS NOT NULL", "部分索引、NULLS NOT DISTINCT", true, false},
	} {
		idx := source.IndexInfo{
			TableName: "T", IndexName: "I", Method: "btree", Columns: []string{"batchguid", "provincecode"},
			Definition:  "CREATE UNIQUE INDEX I ON T USING btree(batchguid, provincecode) WHERE " + tc.where,
			Unsupported: tc.unsupported, IsUnique: tc.unique,
		}
		require.Equal(t, tc.expected, equivalentPGMySQLPartialUnique(idx, true), tc.where)
		m := &Migrator{reader: &pgPlanReader{}, writer: &pgPlanWriter{}}
		if tc.expected {
			idx.Unsupported = ""
		}
		obj := m.planPGMySQLIndex(idx, "dst", dialect.NewMySQL())
		if tc.expected {
			require.Equal(t, "ALTER TABLE `dst`.`T` ADD UNIQUE INDEX `I` (`batchguid`, `provincecode`)", obj.Statements[0].SQL)
		} else {
			require.Empty(t, obj.Statements)
		}
	}
}

func TestPGMySQLPartialUniqueUsesTargetWeights(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	table := source.PGTable{Info: source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "batchguid", DataType: "varchar", Length: 100, IsNullable: true},
		{Name: "provincecode", DataType: "int4", IsNullable: true},
	}}}
	idx := source.IndexInfo{IndexName: "I", Columns: []string{"batchguid", "provincecode"}}
	profile := target.MySQLProfile{TargetCharset: "utf8mb4", TargetCollation: "utf8mb4_general_ci", CharsetMaxBytes: 4, CollationPadSpace: true}
	p := &PGMySQLPreflight{Target: profile, textRules: map[string]map[string]target.MySQLTextRules{
		"T": {"batchguid": profile.TextRules()},
	}}
	reader := &pgPartialUniqueReader{pgPlanReader: pgPlanReader{rows: [][]any{
		{nil, int64(1)}, {nil, int64(1)}, {"A", int64(1)}, {"a", int64(1)},
	}}}
	m := &Migrator{reader: reader}
	mock.ExpectQuery(`SELECT 0,CAST.*SELECT 1,CAST`).WithArgs([]byte("A"), []byte("a")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "back", "size", "weight"}).
			AddRow(0, []byte("A"), 1, []byte{7}).AddRow(1, []byte("a"), 1, []byte{7}))
	err = m.checkPGMySQLPartialUniqueRows(context.Background(), p, db, table, idx)
	require.ErrorContains(t, err, "重复唯一键")
	require.ErrorContains(t, err, strings.Join(idx.Columns, ", "))

	reader.rows = [][]any{{nil, int64(1)}, {nil, int64(1)}, {"A", int64(1)}, {"A", int64(2)}}
	mock.ExpectQuery(`SELECT 0,CAST.*SELECT 1,CAST`).WithArgs([]byte("A"), []byte("A")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "back", "size", "weight"}).
			AddRow(0, []byte("A"), 1, []byte{7}).AddRow(1, []byte("A"), 1, []byte{7}))
	require.NoError(t, m.checkPGMySQLPartialUniqueRows(context.Background(), p, db, table, idx))
	require.NoError(t, mock.ExpectationsWereMet())
}

type pgPartialUniqueReader struct{ pgPlanReader }

func (r *pgPartialUniqueReader) ReadPage(_ context.Context, _ string, _ []string, _, _ int64) ([]string, []string, [][]any, error) {
	return []string{"batchguid", "provincecode"}, nil, r.rows, nil
}
