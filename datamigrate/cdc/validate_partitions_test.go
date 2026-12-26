package cdc

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func partitionCountMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock
}

func expectOrdinaryTarget(mock sqlmock.Sqlmock, product string) {
	if product == "dameng" {
		mock.ExpectQuery("SELECT t.TABLE_NAME FROM ALL_TABLES").WithArgs("TARGET", "EVENTS").
			WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("EVENTS"))
		return
	}
	catalog := sqlmock.NewRows([]string{"table", "column"}).AddRow("pg_class", "relkind")
	if product == "gaussdb" {
		catalog.AddRow("pg_class", "parttype").AddRow("pg_partition", "parentid")
	}
	mock.ExpectQuery("SELECT c.relname,a.attname FROM .*pg_attribute").WithArgs("pg_catalog").WillReturnRows(catalog)
	q := "SELECT c.relname FROM .*pg_class"
	if product == "gaussdb" {
		q += ".*pg_partition"
	}
	mock.ExpectQuery(q).WithArgs("target", sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("events"))
}

func TestCutoverCountsPlainTargetAndSourceLeaves(t *testing.T) {
	for _, product := range []string{"postgres", "dameng", "gaussdb"} {
		for _, partitioned := range []bool{true, false} {
			suffix := "/plain"
			if partitioned {
				suffix = "/partitioned"
			}
			t.Run(product+suffix, func(t *testing.T) {
				src, left := partitionCountMock(t)
				dst, right := partitionCountMock(t)
				cfg := Config{SourceDatabase: "shop", TargetSchema: "target", TargetDBType: product, LowerCaseNames: true}
				inventory := sqlmock.NewRows([]string{"schema", "table"})
				if !partitioned {
					inventory.AddRow("shop", "Events")
				}
				left.ExpectQuery("SELECT BINARY TABLE_SCHEMA, BINARY TABLE_NAME FROM information_schema.PARTITIONS").
					WithArgs("shop", "Events").WillReturnRows(inventory)
				expectOrdinaryTarget(right, product)
				if partitioned {
					left.ExpectQuery("SELECT PARTITION_NAME,SUBPARTITION_NAME").WithArgs("shop", "Events", "shop", "Events").WillReturnRows(
						sqlmock.NewRows([]string{"name", "subname"}).AddRow("parent", "p0").AddRow("parent", "p1"))
					left.ExpectQuery("SELECT 0,COUNT.*FROM `shop`.`Events` PARTITION .*`p0`.* UNION ALL SELECT 1,COUNT.*PARTITION .*`p1`").
						WillReturnRows(sqlmock.NewRows([]string{"idx", "count"}).AddRow(1, 5).AddRow(0, 2))
				} else {
					left.ExpectQuery("SELECT COUNT.*FROM `shop`.`Events`").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(7))
				}
				right.ExpectQuery("SELECT COUNT.*FROM " + quoteIdent(targetSchemaName(cfg)) + "." + quoteIdent(targetObjectName(cfg, "Events"))).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(7))
				rows, matched, err := validateCutoverCounts(t.Context(), src, dst, cfg, []string{"Events"})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.True(t, matched, "%+v", rows)
				require.EqualValues(t, 7, rows[0].Source)
				require.EqualValues(t, 7, rows[0].Target)
				if partitioned {
					require.Contains(t, rows[0].PartitionCheck, "汇总")
				} else {
					require.Empty(t, rows[0].PartitionCheck)
				}
			})
		}
	}
}

func TestCutoverPartitionMismatchEvenWithEqualTotals(t *testing.T) {
	cfg := Config{SourceDatabase: "shop", TargetSchema: "target", TargetDBType: "postgres", LowerCaseNames: true}
	spec := &source.PartitionSpec{Method: "RANGE COLUMNS", Keys: []source.PartitionKey{{Column: "ID"}}, Partitions: []source.Partition{
		{Name: "source_0", Ordinal: 1, LowerInclusive: true, Lower: []source.PartitionValue{{Kind: "minvalue"}}, Upper: []source.PartitionValue{{Kind: "number", Text: "10"}}},
		{Name: "source_1", Ordinal: 2, LowerInclusive: true, Lower: []source.PartitionValue{{Kind: "number", Text: "10"}}, Upper: []source.PartitionValue{{Kind: "maxvalue"}}},
	}}
	target := source.ClonePartitionSpec(spec)
	target.Method = "RANGE"
	target.Keys[0].Column = "id"
	target.Partitions[0].Name = "low"
	target.Partitions[1].Name = "high"
	left := cutoverCount{total: 7, spec: spec, leaves: map[string]int64{"shop.source_0": 2, "shop.source_1": 5}}
	right := cutoverCount{total: 7, spec: target, leaves: map[string]int64{"target.low": 5, "target.high": 2}}
	result := compareCutoverCounts(cfg, "Events", left, right)
	require.False(t, result.Match)
	require.Contains(t, result.Error, "shop.source_0=2")
	require.Contains(t, result.Error, "target.low=5")
	right.leaves["target.low"], right.leaves["target.high"] = 2, 5
	result = compareCutoverCounts(cfg, "Events", left, right)
	require.True(t, result.Match)
	require.Contains(t, result.PartitionCheck, "2 个叶分区")
	delete(right.leaves, "target.high")
	result = compareCutoverCounts(cfg, "Events", left, right)
	require.False(t, result.Match)
	require.Contains(t, result.Error, "缺少计数")
	right.leaves["target.high"] = 5
	// Same names or number of leaves do not prove compatible routing.
	target.Partitions[0].Upper[0].Text = "20"
	result = compareCutoverCounts(cfg, "Events", left, right)
	require.True(t, result.Match)
	require.Contains(t, result.PartitionCheck, "汇总")
	target.Method = "HASH"
	result = compareCutoverCounts(cfg, "Events", left, right)
	require.Contains(t, result.PartitionCheck, "汇总")
	require.Equal(t, "source_0", spec.Partitions[0].Name)
}

func TestCutoverPartitionCountsRejectIncompleteOrOverflowingBatches(t *testing.T) {
	spec := &source.PartitionSpec{Partitions: []source.Partition{{Name: "P", Subpartition: &source.PartitionSpec{
		Partitions: []source.Partition{{Name: "S1"}, {Name: "S2"}},
	}}}}
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		want string
	}{
		{"missing", sqlmock.NewRows([]string{"index", "count"}).AddRow(1, 9), "缺少结果"},
		{"overflow", sqlmock.NewRows([]string{"index", "count"}).AddRow(1, math.MaxInt64).AddRow(0, 2), "溢出"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCountMock(t)
			mock.ExpectQuery("SELECT 0,COUNT.*SUBPARTITION .*S1.* UNION ALL SELECT 1,COUNT.*SUBPARTITION .*S2").WillReturnRows(tc.rows)
			_, err := countCutoverLayout(t.Context(), db, "dameng", "TGT", "EVENTS", spec)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCutoverCountCancellationAndTableErrors(t *testing.T) {
	src, left := partitionCountMock(t)
	dst, right := partitionCountMock(t)
	cfg := Config{SourceDatabase: "shop", TargetSchema: "target", TargetDBType: "dameng"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, matched, err := validateCutoverCounts(ctx, src, dst, cfg, []string{"Events"})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, matched)
	left.ExpectQuery("SELECT BINARY TABLE_SCHEMA, BINARY TABLE_NAME FROM information_schema.PARTITIONS").
		WithArgs("shop", "Events").WillReturnRows(sqlmock.NewRows([]string{"schema", "table"}).AddRow("shop", "Events"))
	expectOrdinaryTarget(right, "dameng")
	left.ExpectQuery("SELECT COUNT.*FROM `shop`.`Events`").WillReturnError(errors.New("count denied"))
	rows, matched, err := validateCutoverCounts(t.Context(), src, dst, cfg, []string{"Events"})
	require.NoError(t, err)
	require.False(t, matched)
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Error, "count denied")
}
