package source

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

const dmPhysicalFilter = `owner.NAME=\? AND physical.NAME IN \(\?(,\?)*\) ORDER BY physical.ID`

func dmParentRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"child", "parent"})
}

func TestDamengScopedPartitionAncestors(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := &DaMengReader{db: db, schema: "Owner"}
	roots, err := reader.PartitionRootsForTables(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, roots)

	mock.ExpectQuery(dmPhysicalFilter).WithArgs("Owner", "Leaf's", "普通表", "Leaf.B").
		WillReturnRows(dmParentRows().AddRow("Leaf's", "Parent").AddRow("Leaf.B", "Parent")).RowsWillBeClosed()
	mock.ExpectQuery(dmPhysicalFilter).WithArgs("Owner", "Parent").
		WillReturnRows(dmParentRows().AddRow("Parent", "Root")).RowsWillBeClosed()
	mock.ExpectQuery(dmPhysicalFilter).WithArgs("Owner", "Root").WillReturnRows(dmParentRows()).RowsWillBeClosed()
	roots, err = reader.PartitionRootsForTables(t.Context(), []string{"Leaf's", "普通表", "Leaf.B", "Leaf's"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"Leaf's": "Root", "Owner.Leaf's": "Root", "Leaf.B": "Root", "Owner.Leaf.B": "Root"}, roots)
}

func TestDamengScopedPartitionBatches(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	names := make([]string, 501)
	args := []driver.Value{"Owner"}
	for i := range names {
		names[i] = fmt.Sprintf("T%d", i)
		args = append(args, names[i])
	}
	mock.ExpectQuery(dmPhysicalFilter).WithArgs(args[:501]...).WillReturnRows(dmParentRows().AddRow("T1", "T500")).RowsWillBeClosed()
	mock.ExpectQuery(dmPhysicalFilter).WithArgs("Owner", "T500").WillReturnRows(dmParentRows()).RowsWillBeClosed()
	roots, err := (&DaMengReader{db: db, schema: "Owner"}).PartitionRootsForTables(t.Context(), names)
	require.NoError(t, err)
	require.Equal(t, "T500", roots["T1"])
}

func TestDamengScopedPartitionFailuresReturnNoPartialMap(t *testing.T) {
	for _, tc := range []struct {
		message string
		rows    *sqlmock.Rows
	}{
		{"循环", dmParentRows().AddRow("Parent", "Leaf")},
		{"自环", dmParentRows().AddRow("Parent", "Parent")},
		{"不唯一", dmParentRows().AddRow("Parent", "Root1").AddRow("Parent", "Root2")},
		{"中断", dmParentRows().AddRow("Parent", "Root").RowError(0, errors.New("中断"))},
	} {
		t.Run(tc.message, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			mock.ExpectQuery(dmPhysicalFilter).WithArgs("Owner", "Leaf").WillReturnRows(dmParentRows().AddRow("Leaf", "Parent")).RowsWillBeClosed()
			mock.ExpectQuery(dmPhysicalFilter).WithArgs("Owner", "Parent").WillReturnRows(tc.rows).RowsWillBeClosed()
			roots, err := (&DaMengReader{db: db, schema: "Owner"}).PartitionRootsForTables(t.Context(), []string{"Leaf"})
			require.ErrorContains(t, err, tc.message)
			require.Nil(t, roots)
		})
	}
}

type oscarRootFixture struct {
	oscarReaderFixture
	queriesBound []string
	argsBound    [][]string
	responses    [][][]any
}

func (f *oscarRootFixture) OpenBoundCursor(ctx context.Context, id uint64, query string, args ...string) (uint64, error) {
	if len(f.responses) == 0 {
		return 0, errors.New("unexpected partition query")
	}
	f.queriesBound = append(f.queriesBound, query)
	f.argsBound = append(f.argsBound, args)
	f.queries[query] = f.responses[0]
	f.responses = f.responses[1:]
	return f.oscarReaderFixture.OpenBoundCursor(ctx, id, query, args...)
}

func newOscarRootFixture(replies ...[][]any) *oscarRootFixture {
	return &oscarRootFixture{
		oscarReaderFixture: oscarReaderFixture{queries: map[string][][]any{"SELECT VERSION()": {{"Oscar 7.0"}}}},
		responses:          replies,
	}
}

func TestOscarScopedPartitionBoundBatches(t *testing.T) {
	f := newOscarRootFixture([][]any{{"Leaf's", "Root"}}, [][]any{{"Leaf.B", "Root"}})
	reader := &OscarReader{bridge: f, session: 1, schema: "Owner"}
	roots, err := reader.PartitionRootsForTables(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, roots)
	require.Zero(t, f.opened)

	names := []string{"Leaf's"}
	for i := range 126 {
		names = append(names, fmt.Sprintf("普通表%d", i))
	}
	names = append(names, "Leaf.B")
	roots, err = reader.PartitionRootsForTables(t.Context(), names)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"Leaf's": "Root", "Owner.Leaf's": "Root", "Leaf.B": "Root", "Owner.Leaf.B": "Root"}, roots)
	require.Equal(t, 3, f.opened)
	require.Equal(t, f.opened, f.closed)
	require.Len(t, f.argsBound, 2)
	for i, batch := range [][]string{names[:127], names[127:]} {
		args := append([]string{"Owner"}, batch...)
		require.Equal(t, append(args, args...), f.argsBound[i])
		query := f.queriesBound[i]
		require.NotContains(t, query, batch[0])
		require.Equal(t, len(f.argsBound[i]), strings.Count(query, "?"))
		require.LessOrEqual(t, len(f.argsBound[i]), 256)
		require.Equal(t, 2, strings.Count(query, "physical.RELNAME IN ("))
		require.Contains(t, query, "JOIN V_SYS_TAB_PARTITIONS p ON p.OID=s.BO")
	}
}

func TestOscarPartitionScopeAndIdentity(t *testing.T) {
	f := newOscarRootFixture([][]any{{"Leaf", "Root"}})
	reader := &OscarReader{bridge: f, session: 1, schema: "Owner"}
	roots, err := reader.PartitionRoots(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Root", roots["Leaf"])
	require.NotContains(t, f.query, "physical.RELNAME IN")
	require.Equal(t, []string{"Owner", "Owner"}, f.args)

	f.responses = [][][]any{{{"Leaf", "First"}, {"Leaf", "Other"}}}
	roots, err = reader.PartitionRootsForTables(t.Context(), []string{"Leaf"})
	require.ErrorContains(t, err, "不唯一")
	require.Nil(t, roots)
	f.queries["SELECT VERSION()"] = [][]any{{"Other 4.0"}}
	roots, err = reader.PartitionRootsForTables(t.Context(), []string{"Leaf"})
	require.ErrorContains(t, err, "尚未适配")
	require.Nil(t, roots)
	require.Equal(t, f.opened, f.closed)
}
