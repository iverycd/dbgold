package target

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	xg "gitee.com/XuguDB/go-xugu-driver"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestXuguIndexDuplicateRequiresVerifiedCoverage(t *testing.T) {
	catalogRow := func(name, keys string, unique bool) []driver.Value {
		return []driver.Value{"Dst", "Orders", 1, 0, 0, name, keys, 2, 0, unique, false, 0, 0, 1}
	}
	invalid := catalogRow("Existing", `"Order,Date" DESC,"Id"`, true)
	invalid[13] = 0
	partitioned := catalogRow("Existing", `"Order,Date" DESC,"Id"`, true)
	partitioned[3] = 1
	otherTable := catalogRow("Existing", `"Order,Date" DESC,"Id"`, true)
	otherTable[1] = "Other"
	for _, tc := range []struct {
		name         string
		rows         [][]driver.Value
		sensitive    bool
		ordinary     bool
		catalogErr   error
		verification string
	}{
		{name: "existing unique or primary index covers UNIQUE", rows: [][]driver.Value{
			catalogRow("PK_IDX", `"Order,Date" DESC,"Id"`, true),
		}},
		{name: "existing unique index covers an ordinary index under a different name", ordinary: true, rows: [][]driver.Value{
			catalogRow("Existing", `"Order,Date" DESC,"Id"`, true),
		}},
		{name: "same name and exact definition", rows: [][]driver.Value{
			catalogRow("Orders_Requested", `"Order,Date" DESC,"Id" ASC`, true),
		}},
		{name: "logical case-insensitive match", rows: [][]driver.Value{
			catalogRow("PK_IDX", `"ORDER,DATE" DESC,"ID"`, true),
		}},
		{name: "case-sensitive comparison", sensitive: true, verification: "未找到", rows: [][]driver.Value{
			catalogRow("PK_IDX", `"ORDER,DATE" DESC,"ID"`, true),
		}},
		{name: "same name mismatch still fails when an alias matches", verification: "已有同名索引", rows: [][]driver.Value{
			catalogRow("Equivalent", `"Order,Date" DESC,"Id"`, true),
			catalogRow("ORDERS_REQUESTED", `"Other" DESC,"Id"`, true),
		}},
		{name: "same name stronger uniqueness is a distinct definition", ordinary: true, verification: "已有同名索引", rows: [][]driver.Value{
			catalogRow("Orders_Requested", `"Order,Date" DESC,"Id"`, true),
		}},
		{name: "ordinary index cannot cover UNIQUE", verification: "未找到", rows: [][]driver.Value{
			catalogRow("Existing", `"Order,Date" DESC,"Id"`, false),
		}},
		{name: "wrong column order", verification: "未找到", rows: [][]driver.Value{
			catalogRow("Existing", `"Id","Order,Date" DESC`, true),
		}},
		{name: "wrong direction", verification: "未找到", rows: [][]driver.Value{
			catalogRow("Existing", `"Order,Date","Id"`, true),
		}},
		{name: "expression key", verification: "未找到", rows: [][]driver.Value{
			catalogRow("Existing", `ABS("Order,Date") DESC,"Id"`, true),
		}},
		{name: "invalid state", verification: "未找到", rows: [][]driver.Value{invalid}},
		{name: "outside target table", verification: "未找到", rows: [][]driver.Value{otherTable}},
		{name: "partition scope unavailable for equivalence", verification: "分区表", rows: [][]driver.Value{partitioned}},
		{name: "catalog not visible", verification: "catalog denied", catalogErr: errors.New("catalog denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			w := &XuguWriter{db: db, schema: "Dst"}
			index := source.IndexInfo{TableName: "Orders", IndexName: "Requested", Columns: []string{"Order,Date", "Id"},
				Descending: []bool{true}, IsUnique: !tc.ordinary, Method: "BTREE"}
			ddl := dialect.JoinSQL(w.Dialect().IndexStatements(w.schema, index))
			original := &xg.ServerError{Code: "E12008"}
			mock.ExpectExec(ddl).WillReturnError(fmt.Errorf("wrapped: %w", original))
			mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(tc.sensitive))
			catalog := mock.ExpectQuery(xuguIndexCoverageSQL).WithArgs("Dst", "Orders")
			if tc.catalogErr != nil {
				catalog.WillReturnError(tc.catalogErr)
			} else {
				catalog.WillReturnRows(sqlmock.NewRows([]string{"schema", "table", "table_id", "table_part", "table_subpart",
					"index", "keys", "fields", "kind", "unique", "local", "part", "subpart", "valid"}).AddRows(tc.rows...))
			}
			var events []repair.Event
			ctx := repair.WithObserver(t.Context(), func(event repair.Event) error {
				events = append(events, event)
				return nil
			})
			err = w.CreateIndex(ctx, index)
			require.Len(t, events, 2)
			require.Equal(t, repair.Event{SQL: ddl, Status: "running"}, events[0])
			if tc.verification == "" {
				require.NoError(t, err)
				require.Equal(t, repair.Event{SQL: ddl, Status: "reused"}, events[1])
			} else {
				require.ErrorIs(t, err, original)
				require.ErrorContains(t, err, tc.verification)
				require.Equal(t, ddl, events[1].SQL)
				require.Equal(t, "failed", events[1].Status)
				require.Equal(t, err.Error(), events[1].Error)
				require.NotNil(t, events[1].DriverError)
				require.Equal(t, original.Code, events[1].DriverError.Code)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestXuguIndexOrdinaryFailureHasNoCatalogSideEffects(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	index := source.IndexInfo{TableName: "Orders", IndexName: "Label", Columns: []string{"Label"}, IsUnique: true}
	ddl := dialect.JoinSQL(w.Dialect().IndexStatements(w.schema, index))
	original := &xg.ServerError{Code: "E13001", Message: "new unique constraint violated"}
	mock.ExpectExec(ddl).WillReturnError(original)
	require.ErrorIs(t, w.CreateIndex(t.Context(), index), original)
	require.NoError(t, mock.ExpectationsWereMet())
}
