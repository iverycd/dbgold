package target

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

// Only create and drop uniquely named fixtures in an explicitly provided
// test database. Never change a global cluster setting.
func gbase8aTestWriter(t *testing.T) (*GBase8aWriter, string) {
	t.Helper()
	dsn := os.Getenv("DBGOLD_GBASE8A_TEST_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_GBASE8A_TEST_DSN to an isolated GCluster test database")
	}
	w, err := NewGBase8a(t.Context(), dsn, "", ConnPoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	t.Logf("GCluster %s", w.Version())
	return w, fmt.Sprintf("dbgold_g8a_%d", time.Now().UnixNano())
}

func gbase8aTestCreate(t *testing.T, w *GBase8aWriter, name string, p GBase8aTablePlan) {
	t.Helper()
	require.NoError(t, w.CreateTable(t.Context(), p.Statements))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, w.DropTable(ctx, name))
	})
	require.NoError(t, w.VerifyGBase8aTable(t.Context(), name, p))
}

func TestGBase8aIdentityIntegration(t *testing.T) {
	w, name := gbase8aTestWriter(t)
	ctx := t.Context()
	info := &source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{
		{Name: "id", DataType: "bigint", Extra: "auto_increment"}, {Name: "label", DataType: "varchar", Length: 50, IsNullable: true},
	}}
	cols, types := []string{"id", "label"}, []string{"bigint", "varchar"}
	p, err := w.PlanTable(ctx, info, GBase8aDistribution{}, false, true, GBase8aAutoRange{Min: "1001", Max: "9007199254740993", Next: "9007199254740994"})
	require.NoError(t, err)
	require.Equal(t, "id", p.NativeAuto)
	gbase8aTestCreate(t, w, name, p)
	initial := 0
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT @@SESSION._gbase_auto_increment_allow_insert").Scan(&initial))
	n, err := w.CopyGBase8aBatch(ctx, name, cols, types, [][]any{{"1050", "second"}, {"1001", "first"}, {"9007199254740993", "large"}})
	require.NoError(t, err)
	require.EqualValues(t, 3, n)
	after := 0
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT @@SESSION._gbase_auto_increment_allow_insert").Scan(&after))
	require.Equal(t, initial, after)
	_, err = w.db.ExecContext(ctx, "INSERT INTO "+w.qualified(name)+" (label) VALUES ('next')")
	require.NoError(t, err)
	var id int64
	for k, v := range map[string]int64{"first": 1001, "second": 1050, "large": 9007199254740993, "next": 9007199254740994} {
		require.NoError(t, w.db.QueryRowContext(ctx, "SELECT id FROM "+w.qualified(name)+" WHERE label=?", k).Scan(&id))
		require.Equal(t, v, id)
	}
	existing, err := w.PlanTable(ctx, info, GBase8aDistribution{}, true, true)
	require.NoError(t, err)
	require.Equal(t, "id", existing.NativeAuto)
	require.Error(t, w.ValidateGBase8aBatch(name, cols, types, [][]any{{0, "zero"}}))
	n, err = w.CopyGBase8aBatch(ctx, name, cols, types, [][]any{{0, "zero"}})
	require.Error(t, err)
	require.Zero(t, n)
}

func TestGBase8aTinyIntIdentityIntegration(t *testing.T) {
	w, name := gbase8aTestWriter(t)
	ctx := t.Context()
	info := &source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{
		{Name: "id", DataType: "tinyint", Extra: "auto_increment"}, {Name: "label", DataType: "varchar", Length: 10},
	}}
	p, err := w.PlanTable(ctx, info, GBase8aDistribution{}, false, false, GBase8aAutoRange{Min: "126", Max: "126", Next: "127"})
	require.NoError(t, err)
	require.Equal(t, "id", p.NativeAuto)
	gbase8aTestCreate(t, w, name, p)
	n, err := w.CopyGBase8aBatch(ctx, name, []string{"id", "label"}, []string{"tinyint", "varchar"}, [][]any{{126, "first"}})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = w.db.ExecContext(ctx, "INSERT INTO "+w.qualified(name)+" (label) VALUES ('next')")
	require.NoError(t, err)
	var id int64
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT id FROM "+w.qualified(name)+" WHERE label='next'").Scan(&id))
	require.EqualValues(t, 127, id)
}

func TestGBase8aDataRoundTripIntegration(t *testing.T) {
	w, name := gbase8aTestWriter(t)
	ctx := t.Context()
	info := &source.TableDDLInfo{TableName: name, Comment: "用户'表", Columns: []source.ColumnInfo{
		{Name: "id", DataType: "int", Extra: "auto_increment"},
		{Name: "big", DataType: "bigint", FormattedType: "bigint unsigned"},
		{Name: "str", DataType: "varchar", Length: 100, Comment: "首列"},
		{Name: "doc", DataType: "json", IsNullable: true},
		{Name: "bin", DataType: "blob"},
		{Name: "dt", DataType: "timestamp", DateTimePrecision: 6},
		{Name: "dur", DataType: "time", DateTimePrecision: 6},
		{Name: "amount", DataType: "decimal", Precision: 28, Scale: 8},
	}}
	var cols, types []string
	for _, c := range info.Columns {
		cols = append(cols, c.Name)
		types = append(types, c.DataType)
	}
	p, err := w.PlanTable(ctx, info, GBase8aDistribution{Mode: "hash", Columns: []string{"id"}}, false, false, GBase8aAutoRange{Min: "0", Max: "1050", Next: "1051"})
	require.NoError(t, err)
	require.Empty(t, p.NativeAuto)
	gbase8aTestCreate(t, w, name, p)
	exists, err := w.TableExists(ctx, name)
	require.NoError(t, err)
	require.True(t, exists)
	require.NoError(t, w.CreateIndex(ctx, source.IndexInfo{TableName: name, IndexName: "ix_str", Columns: []string{"str"}, Method: "BTREE"}))
	require.NoError(t, w.CreateComment(ctx, source.CommentInfo{TableName: name, ColumnName: "str", Comment: "注'释\\a"}))
	require.NoError(t, w.CreateComment(ctx, source.CommentInfo{TableName: name, Comment: "表'注"}))
	var comment string
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME='str'", w.Schema(), name).Scan(&comment))
	require.Equal(t, "注'释\\a", comment)
	raw := []byte{0, 0xff, 39, 92, 34, 10}
	word := "中文😀\\a'\x00  "
	rows := [][]any{
		{0, "9223372036854775806", word, `{"x":1}`, raw, "2024-02-29 01:02:03.123456", "25:01:02.345678", "12345678901234567890.87654321"},
		{1050, "0", "", nil, []byte{}, "2024-02-29 01:02:03", "00:00:00", "0"},
	}
	require.NoError(t, w.ValidateGBase8aBatch(name, cols, types, rows))
	n, err := w.CopyGBase8aBatch(ctx, name, cols, types, rows)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	var big, str, doc, dt, dur, amount string
	var bin []byte
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT big,str,doc,bin,dt,dur,amount FROM "+w.qualified(name)+" WHERE id=0").Scan(&big, &str, &doc, &bin, &dt, &dur, &amount))
	require.Equal(t, []any{0, big, str, doc, bin, dt, dur, amount}, rows[0])
	var nullDoc any
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT str,doc,bin FROM "+w.qualified(name)+" WHERE id=1050").Scan(&str, &nullDoc, &bin))
	require.Equal(t, "", str)
	require.Nil(t, nullDoc)
	require.Empty(t, bin)
}

func TestGBase8aPartialFailureIntegration(t *testing.T) {
	w, name := gbase8aTestWriter(t)
	ctx := t.Context()
	info := &source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{{Name: "id", DataType: "int"}}}
	p, err := w.PlanTable(ctx, info, GBase8aDistribution{Mode: "replicated"}, false, false)
	require.NoError(t, err)
	gbase8aTestCreate(t, w, name, p)
	info.Columns[0].IsNullable = true
	_, err = w.PlanTable(ctx, info, GBase8aDistribution{}, true, false)
	require.ErrorContains(t, err, "NOT NULL")
	_, err = w.PlanTable(ctx, info, GBase8aDistribution{}, true, true)
	require.NoError(t, err)
	rows := make([][]any, mysqlInsertMaxRows+1)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	rows[len(rows)-1][0] = nil
	n, err := w.CopyGBase8aBatch(ctx, name, []string{"id"}, []string{"int"}, rows)
	require.Error(t, err)
	t.Log(err)
	require.EqualValues(t, mysqlInsertMaxRows, n)
	got, err := w.CountRows(ctx, name)
	require.NoError(t, err)
	require.Equal(t, n, got)
}

func TestGBase8aTimestampAppendIntegration(t *testing.T) {
	w, name := gbase8aTestWriter(t)
	ctx := t.Context()
	_, err := w.db.ExecContext(ctx, "CREATE TABLE "+w.qualified(name)+" (dt TIMESTAMP NOT NULL)")
	require.NoError(t, err)
	defer func() { require.NoError(t, w.DropTable(ctx, name)) }()
	info := &source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{{Name: "dt", DataType: "timestamp", IsNullable: true}}}
	_, err = w.PlanTable(ctx, info, GBase8aDistribution{}, true, true)
	require.NoError(t, err)
	cols, types := []string{"dt"}, []string{"timestamp"}
	rows := [][]any{{nil}}
	require.NoError(t, w.ValidateGBase8aBatch(name, cols, types, rows))
	n, err := w.CopyGBase8aBatch(ctx, name, cols, types, rows)
	require.ErrorContains(t, err, "改写为当前时间")
	require.Zero(t, n)
	n, err = w.CopyGBase8aBatch(ctx, name, cols, types, [][]any{{"2020-01-02 03:04:05"}})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	// GCluster returns the same wall clock in any session. UNIX_TIMESTAMP
	// interprets that value in the caller's time zone, so check it in UTC.
	var stamp string
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT dt FROM "+w.qualified(name)).Scan(&stamp))
	require.Equal(t, "2020-01-02 03:04:05", stamp)
	conn, release, err := w.gbase8aSession(ctx, false, true)
	require.NoError(t, err)
	defer release()
	var epoch int64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP(dt) FROM "+w.qualified(name)).Scan(&epoch))
	require.Equal(t, time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC).Unix(), epoch)
}
