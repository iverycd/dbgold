package source

import (
	"errors"
	"math"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestXuguSourceCheckedView(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	r := &MySQLReader{db: db, dbName: "Mixed", xuguTarget: true}
	mock.ExpectQuery("SELECT TABLE_NAME, VIEW_DEFINITION, CHECK_OPTION").WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"name", "select", "check"}).
			AddRow("Checked", "SELECT Id FROM T WHERE Id > 0", "CASCADED").
			AddRow("Ordinary", "SELECT Id FROM T", "NONE"))
	views, err := r.GetViewsForTarget(t.Context(), "xugu")
	require.NoError(t, err)
	require.Len(t, views, 2)
	require.Contains(t, views[0].Unsupported, "CASCADED")
	require.Contains(t, views[0].Definition, "WITH CASCADED CHECK OPTION")
	require.Empty(t, views[1].Unsupported)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguSourceLiveIdentitySeed(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	r := &MySQLReader{db: db, dbName: "Inventory", xuguTarget: true}
	for _, tc := range []struct {
		ddl, seed          string
		unique, primaryKey bool
	}{
		{"CREATE TABLE T (id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY) AUTO_INCREMENT=18446744073709551615", "18446744073709551615", true, true},
		{"CREATE TABLE T (id INT AUTO_INCREMENT, label VARCHAR(64) DEFAULT 'AUTO_INCREMENT=1001', UNIQUE KEY u (id), PRIMARY KEY (id))", "1", true, true},
		{"CREATE TABLE T (id INT AUTO_INCREMENT, UNIQUE KEY u (id)) ENGINE=MyISAM AUTO_INCREMENT=37", "37", true, false},
		{"CREATE TABLE T (id INT AUTO_INCREMENT, grp INT, PRIMARY KEY (grp,id), KEY i (id)) ENGINE=MyISAM AUTO_INCREMENT=91", "91", false, false},
		{"CREATE TABLE T (id INT AUTO_INCREMENT, grp INT, PRIMARY KEY (id,grp)) ENGINE=InnoDB", "1", false, false},
		{"CREATE TABLE T (id INT AUTO_INCREMENT, grp INT, UNIQUE KEY u (id,grp)) ENGINE=InnoDB", "1", false, false},
	} {
		mock.ExpectQuery("SELECT @@SESSION.auto_increment_increment").WillReturnRows(sqlmock.NewRows([]string{"step", "offset"}).AddRow(1, 1))
		mock.ExpectQuery("SHOW CREATE TABLE").WillReturnRows(sqlmock.NewRows([]string{"T", "DDL"}).AddRow("T", tc.ddl))
		identity, err := r.xuguIdentityMetadata(t.Context(), "T", "Id")
		require.NoError(t, err)
		require.Equal(t, mysqlXuguIdentity{next: tc.seed, unique: tc.unique, primaryKey: tc.primaryKey}, identity)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguSourceRejectsIncompatibleIdentityAllocators(t *testing.T) {
	for _, tc := range []struct {
		name, ddl, reason string
		step, offset      int
	}{
		{name: "step", step: 2, offset: 1, reason: "源自增步长 2、偏移 1"},
		{name: "offset", step: 1, offset: 3, reason: "源自增步长 1、偏移 3"},
		{name: "grouped MyISAM", step: 1, offset: 1, reason: "MyISAM 复合索引按键前缀分别自增",
			ddl: "CREATE TABLE T (id INT AUTO_INCREMENT, grp INT, PRIMARY KEY (grp,id)) ENGINE=MyISAM AUTO_INCREMENT=81"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &MySQLReader{db: db, dbName: "Inventory", xuguTarget: true}
			mock.ExpectQuery("SELECT @@SESSION.auto_increment_increment").WillReturnRows(sqlmock.NewRows([]string{"step", "offset"}).AddRow(tc.step, tc.offset))
			if tc.ddl != "" {
				mock.ExpectQuery("SHOW CREATE TABLE").WillReturnRows(sqlmock.NewRows([]string{"T", "DDL"}).AddRow("T", tc.ddl))
			}
			_, err := r.xuguIdentityMetadata(t.Context(), "T", "id")
			require.ErrorContains(t, err, tc.reason)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestXuguSourceValidatesHistoricalIdentityValues(t *testing.T) {
	const table = "`Inv``entory`.`Or``ders`"
	const column = "`Id``Value`"
	const duplicateQuery = "SELECT EXISTS(SELECT 1 FROM " + table + " GROUP BY " + column + " HAVING COUNT(*) > 1)"
	for _, tc := range []struct {
		name, formatted               string
		unique, primaryKey, duplicate bool
		readErr                       error
	}{
		{name: "single-column key skips duplicate probe", formatted: "bigint", unique: true},
		{name: "single-column primary key skips duplicate probe", formatted: "int", primaryKey: true},
		{name: "ordinary index without duplicates", formatted: "bigint"},
		{name: "duplicates", formatted: "bigint", duplicate: true},
		{name: "duplicate probe error", formatted: "bigint", readErr: errors.New("source read failed")},
		{name: "unsigned single-column key skips duplicate probe", formatted: "bigint(20) unsigned", unique: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &MySQLReader{db: db, dbName: "Inv`entory", xuguTarget: true}
			info := &TableDDLInfo{TableName: "Or`ders", Columns: []ColumnInfo{
				{Name: "ordinary", DataType: "bigint", FormattedType: "bigint unsigned"},
				{Name: "Id`Value", DataType: "bigint", FormattedType: tc.formatted, Extra: "auto_increment", XuguIdentityNext: "7", XuguIdentityUnique: tc.unique, XuguIdentityPrimaryKey: tc.primaryKey},
			}}
			if !tc.unique && !tc.primaryKey {
				query := mock.ExpectQuery(regexp.QuoteMeta(duplicateQuery))
				if tc.readErr != nil {
					query.WillReturnError(tc.readErr)
				} else {
					query.WillReturnRows(sqlmock.NewRows([]string{"duplicates"}).AddRow(tc.duplicate))
				}
			}
			columns, err := r.MySQLXuguDuplicateIdentityColumns(t.Context(), info)
			if tc.readErr != nil {
				require.ErrorIs(t, err, tc.readErr)
				require.ErrorContains(t, err, "Or`ders.Id`Value 自增列的历史重复值")
			} else {
				require.NoError(t, err)
			}
			if tc.duplicate {
				require.Equal(t, []string{"Id`Value"}, columns)
			} else {
				require.Empty(t, columns)
			}
			require.Equal(t, "7", info.Columns[1].XuguIdentityNext)
			require.Equal(t, "auto_increment", info.Columns[1].Extra)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMySQLXuguNumericDataChecksAllNarrowedColumnsTogether(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "Inv`entory", xuguTarget: true}
	limits := []MySQLXuguNumericLimit{
		{Column: "Row`ID", SourceType: "decimal(65,30)", TargetType: "NUMERIC(38,30)", IntegerDigits: 8},
		{Column: "Unsigned", SourceType: "bigint unsigned", TargetType: "BIGINT", UnsignedBigInt: true},
		{Column: "Whole", SourceType: "decimal(65,0)", TargetType: "NUMERIC(38,0)", IntegerDigits: 38},
	}
	const q = "SELECT COALESCE(MAX(`Row``ID` <= -100000000 OR `Row``ID` >= 100000000),0), " +
		"COALESCE(MAX(`Unsigned` > CAST(? AS UNSIGNED)),0), " +
		"COALESCE(MAX(`Whole` <= -100000000000000000000000000000000000000 OR `Whole` >= 100000000000000000000000000000000000000),0) " +
		"FROM `Inv``entory`.`Or``ders`"
	mock.ExpectQuery(regexp.QuoteMeta(q)).WithArgs(int64(math.MaxInt64)).
		WillReturnRows(sqlmock.NewRows([]string{"decimal", "uint", "whole"}).AddRow(true, true, false))
	err := r.ValidateMySQLXuguNumericData(t.Context(), "Or`ders", limits)
	require.ErrorContains(t, err, "表 Or`ders")
	require.ErrorContains(t, err, "列 Row`ID（decimal(65,30) → NUMERIC(38,30)，整数部分最多 8 位）")
	require.ErrorContains(t, err, "列 Unsigned（bigint unsigned → BIGINT，最大值 9223372036854775807）")
	require.NotContains(t, err.Error(), "Whole")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMySQLXuguCopyReadsEnumOrdinalsInTheSameQuery(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &MySQLReader{db: db, dbName: "App`Db", xuguTarget: true}
	r.PrepareMySQLXuguRead(&TableDDLInfo{TableName: "MiX", Columns: []ColumnInfo{
		{Name: "Id", DataType: "bigint"}, {Name: "Cho`ice", DataType: "enum"}, {Name: "Label", DataType: "varchar"},
	}})
	const projection = "SELECT `Id`, (`Cho``ice` + 0) AS `Cho``ice`, `Label` FROM `App``Db`.`MiX`"
	result := func() *sqlmock.Rows {
		return sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("Id").OfType("BIGINT", int64(0)),
			sqlmock.NewColumn("Cho`ice").OfType("BIGINT", int64(0)),
			sqlmock.NewColumn("Label").OfType("VARCHAR", []byte{}),
		).AddRow(1, int64(0), []byte("padded  ")).
			AddRow(2, []byte("1"), nil).
			AddRow(3, nil, []byte("  "))
	}
	assertBatch := func(cols, types []string, rows [][]interface{}) {
		t.Helper()
		require.Equal(t, []string{"Id", "Cho`ice", "Label"}, cols)
		require.Equal(t, []string{"BIGINT", "ENUM", "VARCHAR"}, types)
		require.Equal(t, [][]interface{}{
			{int64(1), MySQLXuguEnumOrdinal(0), []byte("padded  ")},
			{int64(2), MySQLXuguEnumOrdinal(1), nil},
			{int64(3), nil, []byte("  ")},
		}, rows)
	}
	consume := func(cols, types []string, rows [][]interface{}) error {
		assertBatch(cols, types, rows)
		return nil
	}
	ctx := t.Context()
	mock.ExpectQuery(regexp.QuoteMeta(projection+" ORDER BY `App``Db`.`MiX`.`Cho``ice` LIMIT ? OFFSET ?")).
		WithArgs(3, 0).WillReturnRows(result()).RowsWillBeClosed()
	cols, types, rows, err := r.ReadPage(ctx, "MiX", []string{"Cho`ice"}, 0, 3)
	require.NoError(t, err)
	assertBatch(cols, types, rows)

	mock.ExpectPrepare(regexp.QuoteMeta(projection)).WillBeClosed().ExpectQuery().WillReturnRows(result())
	require.NoError(t, r.StreamMySQLTable(ctx, "MiX", nil, 3, consume))
	span := &MySQLScanRange{Key: "Id", Lower: "1", Upper: "3"}
	mock.ExpectPrepare(regexp.QuoteMeta(projection + " WHERE `Id` BETWEEN 1 AND 3")).
		WillBeClosed().ExpectQuery().WillReturnRows(result())
	require.NoError(t, r.StreamMySQLTable(ctx, "MiX", span, 3, consume))

	mock.ExpectPrepare(regexp.QuoteMeta(projection)).WillBeClosed().ExpectQuery().WillReturnRows(result()).RowsWillBeClosed()
	require.NoError(t, r.StreamPartitionRows(ctx, "MiX", 3, consume))
}
