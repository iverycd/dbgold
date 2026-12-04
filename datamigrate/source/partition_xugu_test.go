package source

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestXuguReadAndCountNativeLeaves(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	mock.ExpectQuery("SELECT t.table_id,t.parti_type").WithArgs("Dst", "Events").WillReturnRows(
		sqlmock.NewRows([]string{"id", "kind", "n", "key", "auto", "childkind", "childn", "childkey"}).AddRow(13, 1, 2, `"At"`, 0, 3, 1, `"Id"`))
	mock.ExpectQuery("SELECT parti_no,parti_name,parti_val FROM all_partis").WithArgs(int64(13)).WillReturnRows(
		sqlmock.NewRows([]string{"no", "name", "value"}).AddRow(0, `T"1`, "'2024-02-29 00:00:00.000'").AddRow(1, "Future", "MAXVALUES"))
	mock.ExpectQuery("SELECT subparti_no,subparti_name,subparti_val FROM all_subpartis").WithArgs(int64(13)).WillReturnRows(
		sqlmock.NewRows([]string{"no", "name", "value"}).AddRow(0, "Shared", nil))
	spec, err := ReadPartitionMetadata(t.Context(), db, "xugu", "Dst", "Events")
	require.NoError(t, err)
	require.Equal(t, "At", spec.Keys[0].Column)
	require.Equal(t, "2024-02-29 00:00:00", spec.Partitions[0].Upper[0].Text)
	require.Equal(t, "maxvalue", spec.Partitions[1].Upper[0].Kind)
	require.Equal(t, "Shared", spec.Partitions[1].Subpartition.Partitions[0].XuguTemplateName)
	for i, p := range []string{`T""1`, "Future"} {
		query := `SELECT COUNT(*) FROM "Dst"."Events" PARTITION ("` + p + `")`
		mock.ExpectQuery(regexp.QuoteMeta(query)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(i))
	}
	counts, err := CountPartitionRows(t.Context(), db, "xugu", "Dst", "Events", spec)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{`Dst.T"1`: 0, "Dst.Future": 1}, counts)
	spec.Partitions[0].Subpartition.Partitions = append(spec.Partitions[0].Subpartition.Partitions, Partition{Name: "Unexpected"})
	_, err = CountPartitionRows(t.Context(), db, "xugu", "Dst", "Events", spec)
	require.ErrorContains(t, err, "单桶")
}

func TestXuguNativeListAndAutoDrift(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	query := func(auto int) {
		mock.ExpectQuery("SELECT t.table_id,t.parti_type").WithArgs("Dst", "L").WillReturnRows(sqlmock.NewRows([]string{"id", "kind", "n", "key", "auto", "sub", "subn", "subkey"}).AddRow(41, 2, 3, `"A","B"`, auto, nil, nil, nil))
	}
	query(0)
	mock.ExpectQuery("SELECT parti_no,parti_name,parti_val FROM all_partis").WithArgs(int64(41)).WillReturnRows(sqlmock.NewRows([]string{"no", "name", "value"}).
		AddRow(0, "Z", "(1,2)").AddRow(1, "A", "(9,8)").AddRow(2, "Default", "OTHERVALUES"))
	actual, err := ReadPartitionMetadata(t.Context(), db, "xugu", "Dst", "L")
	require.NoError(t, err)
	require.Equal(t, "A", actual.Partitions[0].Name)
	require.Equal(t, "9", actual.Partitions[0].Values[0][0].Text)
	require.True(t, actual.Partitions[2].Default)
	query(2)
	_, err = ReadPartitionMetadata(t.Context(), db, "xugu", "Dst", "L")
	require.ErrorContains(t, err, "自动拓展")
}
