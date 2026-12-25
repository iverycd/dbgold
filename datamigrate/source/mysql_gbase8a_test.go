package source

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func TestGBase8aForeignKeysAreTableScoped(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "Src"}
	_, err := r.GBase8aForeignKeys(t.Context(), "")
	require.Error(t, err)
	mock.ExpectQuery(`REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = \? AND TABLE_NAME = \?`).WithArgs("Src", "Order").
		WillReturnRows(mysqlFKTestRuleRows().AddRow("fk", "Order", "Parent", "RESTRICT", "CASCADE").AddRow("bad", "order", "Other", "RESTRICT", "RESTRICT"))
	mock.ExpectQuery(`KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = \? AND TABLE_NAME = \?`).WithArgs("Src", "Order").
		WillReturnRows(mysqlFKTestColumnRows().AddRow("Order", "fk", "A", "Src", "Parent", "id").AddRow("Order", "fk", "B", "Src", "Parent", "ref").
			AddRow("order", "bad", "B", "Src", "Other", "ref"))
	got, err := r.GBase8aForeignKeys(t.Context(), "Order")
	require.NoError(t, err)
	require.Equal(t, []FKInfo{{TableName: "Order", ConstraintName: "fk", RefTable: "Parent", RefSchema: "Src", Columns: []string{"A", "B"},
		RefColumns: []string{"id", "ref"}, OnDelete: "RESTRICT", OnUpdate: "CASCADE"}}, got)
}

func TestGBase8aReadProjectionAndCleanup(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "S`d"}
	cols := []ColumnInfo{{Name: "A", DataType: "timestamp"}, {Name: "G", DataType: "varchar", Generated: "A"}, {Name: "K", DataType: "blob", Extra: "INVISIBLE"}}
	mock.ExpectQuery("SELECT @@SESSION.time_zone").WillReturnRows(sqlmock.NewRows([]string{"zone"}).AddRow("+08:00"))
	mock.ExpectExec("SET SESSION time_zone=").WillReturnResult(sqlmock.NewResult(0, 0))
	query := "SELECT CAST(`A` AS CHAR) AS `A`,`G`,`K` FROM `S``d`.`Order` PARTITION (`P``0`)"
	mock.ExpectPrepare(regexp.QuoteMeta(query)).WillBeClosed().ExpectQuery().RowsWillBeClosed().
		WillReturnRows(sqlmock.NewRows([]string{"A", "G", "K"}).AddRow("2022-00-12 10:18:35.000012", []byte("a\x00b"), []byte(nil)).AddRow(nil, nil, nil))
	mock.ExpectExec(regexp.QuoteMeta("SET SESSION time_zone=?")).WithArgs("+08:00").WillReturnResult(sqlmock.NewResult(0, 0))
	sentinel := errors.New("stop copy")
	err := r.StreamGBase8aRows(t.Context(), "Order", "P`0", cols, 1, func(batch [][]any) error {
		require.Equal(t, [][]any{{"2022-00-12 10:18:35.000012", []byte("a\x00b"), []byte{}}}, batch)
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
}

func TestGBase8aLabels(t *testing.T) {
	cols := []ColumnInfo{{Name: "e", DataType: "enum"}, {Name: "s", DataType: "set"}}
	rows := [][]any{{"1\x00", "0\x00"}, {nil, []byte("18446744073709551615\x00a,b")}}
	require.NoError(t, gbase8aLabels(cols, []int{0, 1}, rows))
	require.Equal(t, [][]any{{[]byte{}, []byte{}}, {nil, []byte("a,b")}}, rows)
	for _, row := range [][]any{{"0\x00", nil}, {nil, "1\x00"}, {nil, "oops"}} {
		require.Error(t, gbase8aLabels(cols, []int{0, 1}, [][]any{row}))
	}
}

func TestGBase8aMySQLSourceIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_MYSQL_TEST_DSN to an isolated MySQL test database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	cfg.ParseTime = true
	r, err := NewMySQL(cfg.FormatDSN(), cfg.DBName, ConnPoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer r.Close()
	ctx := t.Context()
	name := fmt.Sprintf("dbg8a_source_%d", time.Now().UnixNano())
	_, err = r.db.ExecContext(ctx, "CREATE TABLE "+name+` (
		k INT NOT NULL COMMENT 'key col', u BIGINT UNSIGNED, d DECIMAL(40,10), ts TIMESTAMP(6) NULL, dt DATETIME(6),
		v VARBINARY(10), e ENUM('', 'A'), s SET('foo','bar'), b BIT(64), g INT AS (k+1), KEY ix(k)
	) COMMENT 'source table' PARTITION BY RANGE(k) (PARTITION p0 VALUES LESS THAN (10), PARTITION p1 VALUES LESS THAN MAXVALUE)`)
	require.NoError(t, err)
	defer func() { _, err := r.db.Exec("DROP TABLE " + name); require.NoError(t, err) }()
	_, err = r.db.ExecContext(ctx, "SET SESSION time_zone='+08:00'")
	require.NoError(t, err)
	_, err = r.db.ExecContext(ctx, "INSERT INTO "+name+`(k,u,d,ts,dt,v,e,s,b) VALUES
	(1,18446744073709551615,-123456789012345678901234567890.0123456789,'2024-01-01 01:02:03.000012','2024-01-01 01:02:03.000012',X'610062','','foo,bar',X'8000000000000001'),
	(11,0,NULL,NULL,NULL,X'',NULL,'',NULL)`)
	require.NoError(t, err)
	info, err := r.GBase8aTable(ctx, name)
	require.NoError(t, err)
	require.Equal(t, "source table", info.Comment)
	require.Equal(t, "key col", info.Columns[0].Comment)
	require.NotEmpty(t, info.Columns[9].Generated)
	require.Len(t, info.Partition.Partitions, 2)
	require.Equal(t, int64(6), info.Columns[3].DateTimePrecision)
	keys, err := r.GBase8aForeignKeys(ctx, name)
	require.NoError(t, err)
	require.Empty(t, keys)
	var got [][]any
	for _, p := range []string{"p0", "p1"} {
		err = r.StreamGBase8aRows(ctx, name, p, info.Columns, 4, func(rows [][]any) error { got = append(got, rows...); return nil })
		require.NoError(t, err)
	}
	require.Len(t, got, 2)
	require.Equal(t, [][]any{
		{int64(1), []byte("18446744073709551615"), []byte("-123456789012345678901234567890.0123456789"),
			[]byte("2023-12-31 17:02:03.000012"), []byte("2024-01-01 01:02:03.000012"), []byte("a\x00b"),
			[]byte{}, []byte("foo,bar"), []byte{128, 0, 0, 0, 0, 0, 0, 1}, int64(2)},
		{int64(11), []byte("0"), nil, nil, nil, []byte{}, nil, []byte{}, nil, int64(12)},
	}, got)
	var zone string
	require.NoError(t, r.db.QueryRowContext(ctx, "SELECT @@SESSION.time_zone").Scan(&zone))
	require.Equal(t, "+08:00", zone)
}

func TestGBase8aAutoRowExactIntegerProbe(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "shop"}
	query := "SELECT CAST(`n` AS CHAR),CAST(`k``y` AS CHAR) FROM `shop`.`orders` WHERE `id`=CAST(? AS DECIMAL(20,0))"
	mock.ExpectQuery(regexp.QuoteMeta(query)).WithArgs("9007199254740993").
		WillReturnRows(sqlmock.NewRows([]string{"n", "k`y"}).AddRow(nil, "18446744073709551615"))
	values, err := r.GBase8aAutoRow(t.Context(), "orders", "id", "9007199254740993", []ColumnInfo{{Name: "n"}, {Name: "k`y"}})
	require.NoError(t, err)
	require.Equal(t, []any{nil, "18446744073709551615"}, values)
}
