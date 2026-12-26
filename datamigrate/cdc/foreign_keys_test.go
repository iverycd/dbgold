package cdc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func inboundForeignKeyRuleRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"CONSTRAINT_SCHEMA", "TABLE_NAME", "CONSTRAINT_NAME", "UNIQUE_CONSTRAINT_SCHEMA",
		"REFERENCED_TABLE_NAME", "UPDATE_RULE", "DELETE_RULE"})
}

func inboundForeignKeyColumnRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"CONSTRAINT_SCHEMA", "TABLE_SCHEMA", "TABLE_NAME", "CONSTRAINT_NAME",
		"REFERENCED_TABLE_SCHEMA", "REFERENCED_TABLE_NAME", "COLUMN_NAME", "REFERENCED_COLUMN_NAME", "ORDINAL_POSITION"})
}

func TestLoadSourceInboundForeignKeysSkipsUnneededQueries(t *testing.T) {
	t.Run("empty scope", func(t *testing.T) {
		db, _ := newSequenceMock(t)
		require.NoError(t, LoadSourceInboundForeignKeys(t.Context(), db, "SourceDB", nil))
	})

	for _, tc := range []struct {
		name  string
		rules *sqlmock.Rows
	}{
		{name: "no rules", rules: inboundForeignKeyRuleRows()},
		{name: "no exact parent match", rules: inboundForeignKeyRuleRows().
			AddRow("SourceDB", "Child", "OtherFK", "SourceDB", "Ignored", "CASCADE", "CASCADE").
			AddRow("SourceDB", "Child", "OtherCaseFK", "SourceDB", "parent", "CASCADE", "CASCADE").
			AddRow("SourceDB", "Child", "OtherSchemaFK", "sourcedb", "Parent", "CASCADE", "CASCADE")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newSequenceMock(t)
			mock.ExpectQuery(sourceInboundForeignKeyRulesSQL+" AND REFERENCED_TABLE_NAME IN (?,?)").WithArgs("SourceDB", "Parent", "").WillReturnRows(tc.rules).RowsWillBeClosed()
			tables := []TableInfo{{Name: "Parent", ForeignKeysKnown: true, InboundForeignKeys: []foreignKey{{Name: "StaleFK"}}}}
			require.NoError(t, LoadSourceInboundForeignKeys(t.Context(), db, "SourceDB", tables))
			require.True(t, tables[0].ForeignKeysKnown)
			require.Nil(t, tables[0].InboundForeignKeys)
		})
	}
}

func TestLoadSourceInboundForeignKeysPreservesCompositeColumnPairs(t *testing.T) {
	const database = "SourceDB"
	db, mock := newSequenceMock(t)
	mock.ExpectBegin()
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	mock.ExpectQuery(sourceInboundForeignKeyRulesSQL+" AND REFERENCED_TABLE_NAME IN (?,?)").WithArgs(database, "Mixed", "NoChild").WillReturnRows(inboundForeignKeyRuleRows().
		AddRow("SourceDB", "Child", "MixedFK", database, "Mixed", "CASCADE", "SET NULL").
		AddRow("Other.DB", "Child", "MixedFK", database, "Mixed", "NO ACTION", "CASCADE").
		AddRow("Other", "DB.Child", "MixedFK", database, "Mixed", "RESTRICT", "RESTRICT").
		AddRow("Other.DB", "Child", "RuleOnlyFK", database, "Unselected", "CASCADE", "CASCADE")).RowsWillBeClosed()
	mock.ExpectQuery(sourceInboundForeignKeyColumnsSQL+" AND TABLE_NAME IN (?,?)").WithArgs(database, "Child", "DB.Child").WillReturnRows(inboundForeignKeyColumnRows().
		AddRow("SourceDB", "SourceDB", "Child", "MixedFK", database, "Mixed", "ParentA", "A", 2).
		AddRow("Other.DB", "Other.DB", "Child", "MixedFK", database, "Mixed", "ParentId", "Id", 1).
		AddRow("Other", "Other", "DB.Child", "MixedFK", database, "Mixed", "ParentId", "Id", 1).
		AddRow("SourceDB", "SourceDB", "Child", "MixedFK", database, "Mixed", "ParentB", "B", 1).
		AddRow("Other.db", "Other.db", "Child", "MixedFK", database, "Mixed", "MissingRule", "Id", 1).
		AddRow("Other.DB", "Other.DB", "Child", "MixedFk", database, "Mixed", "MissingRule", "Id", 1).
		AddRow("Other.DB", "Other.DB", "Child", "MixedFK", database, "Ignored", "WrongTable", "Id", 1).
		AddRow("Other.DB", "Other.DB", "Child", "MixedFK", "sourcedb", "Mixed", "WrongSchema", "Id", 1)).RowsWillBeClosed()
	mock.ExpectRollback()
	defer func() { require.NoError(t, tx.Rollback()) }()

	tables := schemaTestTables()
	noChild := tables[0]
	noChild.Name = "NoChild"
	tables = append(tables, noChild)
	require.NoError(t, LoadSourceInboundForeignKeys(t.Context(), tx, database, tables))

	// The legacy JOIN ordered matching rows by bytewise child identity and column ordinal.
	expected := schemaTestTables()
	expected = append(expected, noChild)
	expected[0].ForeignKeysKnown = true
	expected[1].ForeignKeysKnown = true
	expected[0].InboundForeignKeys = []foreignKey{
		{Schema: "Other", Table: "DB.Child", Name: "MixedFK", Columns: []string{"ParentId"}, RefColumns: []string{"Id"},
			OnUpdate: "RESTRICT", OnDelete: "RESTRICT"},
		{Schema: "Other.DB", Table: "Child", Name: "MixedFK", Columns: []string{"ParentId"}, RefColumns: []string{"Id"},
			OnUpdate: "NO ACTION", OnDelete: "CASCADE"},
		{Schema: "SourceDB", Table: "Child", Name: "MixedFK", Columns: []string{"ParentB", "ParentA"}, RefColumns: []string{"B", "A"},
			OnUpdate: "CASCADE", OnDelete: "SET NULL"},
	}
	require.Equal(t, expected, tables)
	legacySnapshot, err := NewSourceSchema(database, expected)
	require.NoError(t, err)
	snapshot, err := NewSourceSchema(database, tables)
	require.NoError(t, err)
	require.Equal(t, legacySnapshot.Hash, snapshot.Hash)
}

func TestLoadSourceInboundForeignKeysLeavesFailedInventoryUnknown(t *testing.T) {
	catalogErr := errors.New("read foreign key catalog")
	for _, tc := range []struct {
		name      string
		columns   bool
		iteration bool
	}{
		{name: "rules query"},
		{name: "rules iteration", iteration: true},
		{name: "columns query", columns: true},
		{name: "columns iteration", columns: true, iteration: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const database = "SourceDB"
			db, mock := newSequenceMock(t)
			ruleQuery := mock.ExpectQuery(sourceInboundForeignKeyRulesSQL+" AND REFERENCED_TABLE_NAME IN (?,?)").WithArgs(database, "NoChild", "Parent")
			rules := inboundForeignKeyRuleRows().AddRow("Other", "Child", "MixedFK", database, "Parent", "CASCADE", "RESTRICT")
			switch {
			case tc.columns:
				ruleQuery.WillReturnRows(rules).RowsWillBeClosed()
				columnQuery := mock.ExpectQuery(sourceInboundForeignKeyColumnsSQL+" AND TABLE_NAME IN (?,?)").WithArgs(database, "Child", "")
				if tc.iteration {
					columnQuery.WillReturnRows(inboundForeignKeyColumnRows().
						AddRow("Other", "Other", "Child", "MixedFK", database, "Parent", "ParentId", "Id", 1).
						AddRow("Other", "Other", "Child", "MixedFK", database, "Parent", "ParentName", "Name", 2).
						RowError(1, catalogErr)).RowsWillBeClosed()
				} else {
					columnQuery.WillReturnError(catalogErr)
				}
			case tc.iteration:
				ruleQuery.WillReturnRows(rules.RowError(0, catalogErr)).RowsWillBeClosed()
			default:
				ruleQuery.WillReturnError(catalogErr)
			}

			tables := []TableInfo{
				{Name: "Parent", ForeignKeysKnown: true, InboundForeignKeys: []foreignKey{{Name: "StaleFK"}}},
				{Name: "NoChild", ForeignKeysKnown: true},
			}
			require.ErrorIs(t, LoadSourceInboundForeignKeys(t.Context(), db, database, tables), catalogErr)
			for _, table := range tables {
				require.False(t, table.ForeignKeysKnown)
				require.Nil(t, table.InboundForeignKeys)
			}
		})
	}
}

func TestLoadSourceInboundForeignKeysCanceledBeforeQuery(t *testing.T) {
	db, _ := newSequenceMock(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tables := []TableInfo{{Name: "Parent", ForeignKeysKnown: true, InboundForeignKeys: []foreignKey{{Name: "StaleFK"}}}}
	require.ErrorIs(t, LoadSourceInboundForeignKeys(ctx, db, "SourceDB", tables), context.Canceled)
	require.False(t, tables[0].ForeignKeysKnown)
	require.Nil(t, tables[0].InboundForeignKeys)
}

func TestSourceInboundForeignKeyColumnsQueryKeepsSingleTableAsList(t *testing.T) {
	rules := map[sourceForeignKeyIdentity]sourceForeignKeyActions{
		{schema: "SourceDB", table: "MixedChild", name: "Key"}: {},
		{schema: "OtherDB", table: "MixedChild", name: "Key"}:  {},
	}
	query, args := sourceInboundForeignKeyColumnsQuery("SourceDB", rules)
	require.Equal(t, sourceInboundForeignKeyColumnsSQL+" AND TABLE_NAME IN (?,?)", query)
	require.Equal(t, []any{"SourceDB", "MixedChild", ""}, args)
}

func TestSourceInboundForeignKeyColumnsQueryBoundsTableFilters(t *testing.T) {
	const database = "SourceDB"
	rules := make(map[sourceForeignKeyIdentity]sourceForeignKeyActions)
	for i := range maxSourceInboundForeignKeyTableFilters {
		id := sourceForeignKeyIdentity{schema: "Other", table: fmt.Sprintf("Child_%03d", i), name: "FK"}
		rules[id] = sourceForeignKeyActions{}
	}
	query, args := sourceInboundForeignKeyColumnsQuery(database, rules)
	require.Contains(t, query, " AND TABLE_NAME IN (")
	require.Len(t, args, 1+maxSourceInboundForeignKeyTableFilters)
	require.Equal(t, database, args[0])
	require.Equal(t, "Child_000", args[1])
	require.Equal(t, fmt.Sprintf("Child_%03d", maxSourceInboundForeignKeyTableFilters-1), args[len(args)-1])

	rules[sourceForeignKeyIdentity{schema: "Other", table: "AnotherChild", name: "FK"}] = sourceForeignKeyActions{}
	query, args = sourceInboundForeignKeyColumnsQuery(database, rules)
	require.Equal(t, sourceInboundForeignKeyColumnsSQL, query)
	require.Equal(t, []any{database}, args)
}

func TestDamengIdentityReplacementRejectsInboundForeignKeyAcrossSchemas(t *testing.T) {
	db, mock := newSequenceMock(t)
	row := damengTestRow(t, db, true, false)
	mock.ExpectBegin()
	tx, err := db.Begin()
	require.NoError(t, err)
	mock.ExpectExec(`LOCK TABLE "APP"."ITEMS" IN EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(damengInboundConstraintSQL).WithArgs("APP", "ITEMS").WillReturnRows(
		sqlmock.NewRows([]string{"OWNER", "TABLE_NAME", "CONSTRAINT_NAME"}).AddRow("OTHER", "CHILD", "CHILD_FK"))
	mock.ExpectRollback()
	err = row.apply(context.Background(), tx, Change{Action: "update", Before: []any{int64(7), "old"}, After: []any{int64(9), "new"}}, func(string) error {
		t.Fatal("no identity insert expected")
		return nil
	})
	require.ErrorContains(t, err, "OTHER.CHILD")
	require.NoError(t, tx.Rollback())
}

func TestDamengRejectsSourceCascadeAndUnprovenLegacyLocatorChange(t *testing.T) {
	db, _ := newSequenceMock(t)
	row := damengTestRow(t, db, false, false)
	row.applier.cfg.SourceDatabase = "SourceDB"
	row.applier.cfg.TableNames = []string{"Items", "Detail"}
	row.applier.checkpointGuard = &targetCheckpointGuard{position: Position{File: "bin.000001", Pos: 50}}
	before, after := []any{int64(7), "old"}, []any{int64(9), "new"}
	change := Change{Action: "update", Table: row.table, Before: before, After: after}
	require.ErrorContains(t, row.checkForeignKeyUpdate(change), "旧检查点缺少可信的入向外键信息")
	row.table.ForeignKeysKnown = true
	row.table.InboundForeignKeys = []foreignKey{{Schema: "SourceDB", Table: "Detail", Name: "ParentFK", RefColumns: []string{"Id"}, OnUpdate: "CASCADE"}}
	require.ErrorContains(t, row.checkForeignKeyUpdate(change), "ON UPDATE CASCADE")
	row.applier.cfg.TableNames = []string{"Items"}
	require.NoError(t, row.checkForeignKeyUpdate(change))
}

func TestSourceInboundForeignKeyFanoutUsesBoundedQueries(t *testing.T) {
	db, m := newSequenceMock(t)
	first := map[sourceForeignKeyIdentity]sourceForeignKeyActions{}
	last := map[sourceForeignKeyIdentity]sourceForeignKeyActions{}
	all := map[sourceForeignKeyIdentity]sourceForeignKeyActions{}
	rows := inboundForeignKeyColumnRows()
	for i := range maxSourceInboundForeignKeyTableFilters + 1 {
		id := sourceForeignKeyIdentity{schema: "Other", table: fmt.Sprintf("Child_%03d", i), name: "FK"}
		if i == maxSourceInboundForeignKeyTableFilters {
			id.schema = "First"
		}
		action := sourceForeignKeyActions{update: "CASCADE", delete: "SET NULL"}
		all[id] = action
		if i < maxSourceInboundForeignKeyTableFilters {
			first[id] = action
			rows.AddRow("Other", "Other", id.table, "FK", "db", "Parent", "parent_id", "id", 1)
		} else {
			last[id] = action
		}
	}
	q, _ := sourceInboundForeignKeyColumnsQuery("db", first)
	m.ExpectQuery(q).WillReturnRows(rows).RowsWillBeClosed()
	q, _ = sourceInboundForeignKeyColumnsQuery("db", last)
	m.ExpectQuery(q).WithArgs("db", "Child_256", "").WillReturnRows(inboundForeignKeyColumnRows().AddRow("First", "First", "Child_256", "FK", "db", "Parent", "parent_id", "id", 1)).RowsWillBeClosed()
	found, err := readSourceInboundForeignKeyColumns(t.Context(), db, "db", map[string]bool{"Parent": true}, all)
	require.NoError(t, err)
	require.Len(t, found["Parent"], len(all))
	require.Equal(t, "First", found["Parent"][0].Schema)
	require.Equal(t, "Child_000", found["Parent"][1].Table)
}
