package sqlserver

import (
	"dbgold/schema"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppendUniqueTrigger(t *testing.T) {
	var triggers []schema.Routine
	seen := make(map[int64]struct{})

	appendUniqueTrigger(&triggers, seen, 42, "orders_audit", "CREATE TRIGGER orders_audit ON orders AFTER INSERT, UPDATE AS SELECT 1;", true)
	appendUniqueTrigger(&triggers, seen, 42, "orders_audit", "duplicate event row", true)
	appendUniqueTrigger(&triggers, seen, 43, "encrypted_trigger", "", false)

	if assert.Len(t, triggers, 1) {
		assert.Equal(t, "orders_audit", triggers[0].Name)
		assert.Equal(t, "TRIGGER", triggers[0].Type)
		assert.Equal(t, "CREATE TRIGGER orders_audit ON orders AFTER INSERT, UPDATE AS SELECT 1\nGO", triggers[0].Body)
	}
}

func TestRoutineExportUsesSelectedSchema(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	driver := &Driver{db: db}
	const name = "West's Sales"
	mock.ExpectQuery(`o.schema_id = SCHEMA_ID\(@p1\)`).WithArgs(name).
		WillReturnRows(sqlmock.NewRows([]string{"name", "routine_type", "definition"}).AddRow("pay", "PROCEDURE", "CREATE PROC pay AS SELECT 1"))
	mock.ExpectQuery(`t.parent_class = 1 AND OBJECT_SCHEMA_NAME\(t.parent_id\) = @p1`).WithArgs(name).
		WillReturnRows(sqlmock.NewRows([]string{"object_id", "name", "definition"}).AddRow(42, "tr", "CREATE TRIGGER tr ON t AFTER INSERT AS SELECT 1"))
	routines, err := driver.ExtractSchemaRoutines(name)
	require.NoError(t, err)
	require.Len(t, routines, 1)
	require.Equal(t, "pay", routines[0].Name)
	triggers, err := driver.ExtractSchemaTriggers(name)
	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.Equal(t, "tr", triggers[0].Name)
	require.NoError(t, mock.ExpectationsWereMet())
}
