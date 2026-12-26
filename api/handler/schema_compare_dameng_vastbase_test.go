package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/diff"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSchemaCompareSupportedPairs(t *testing.T) {
	router := gin.New()
	router.GET("/schema/compare/supported-pairs", GetSchemaComparePairs)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/schema/compare/supported-pairs", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var pairs []diff.Pair
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &pairs))
	products := []string{"mysql", "dameng", "postgres", "gaussdb", "highgo", "vastbase", "gbase", "seabox", "kingbase"}
	var want []diff.Pair
	for _, src := range products {
		for _, dst := range products {
			require.True(t, diff.SupportsPair(src, dst), "%s → %s", src, dst)
			want = append(want, diff.Pair{Source: src, Target: dst})
		}
	}
	require.ElementsMatch(t, want, pairs)
	for _, unknown := range []string{"", "gbase8a", "oracle", "mongodb", "unknown"} {
		for _, product := range products {
			require.False(t, diff.SupportsPair(unknown, product))
			require.False(t, diff.SupportsPair(product, unknown))
		}
	}
}

func TestSchemaCompareDamengVastbaseApplySelectedColumn(t *testing.T) {
	for _, tc := range []struct {
		from, to, sourceType, targetType, targetColumn string
	}{
		{"dameng", "vastbase", "INT", "int4", "score"},
		{"vastbase", "dameng", "int4", "INT", "SCORE"},
	} {
		t.Run(tc.from+"_to_"+tc.to, func(t *testing.T) {
			column := func(name, typ string) diff.Column {
				return diff.Column{ColumnInfo: source.ColumnInfo{Name: name, DataType: typ, IsNullable: true}}
			}
			src := diff.Catalog{Product: tc.from, Namespace: "Src", Tables: map[string]*diff.Table{
				"users": {Name: "users", Columns: []diff.Column{column("id", tc.sourceType), column("Score", tc.sourceType)},
					Indexes: []diff.Key{{Kind: "index", Name: "idx_score", Columns: []string{"Score"}}}},
			}}
			dst := diff.Catalog{Product: tc.to, Namespace: "Dst", Tables: map[string]*diff.Table{
				"Users": {Name: "Users", Columns: []diff.Column{column("ID", tc.targetType), column("legacy", tc.targetType)}},
			}}
			options := diff.Options{Tables: []string{"USERS"}}
			plan := &schemaComparePlan{Changes: diff.Build(src, dst, options)}
			numberSchemaExecutionOrder(plan.Changes)
			byKind := make(map[string]diff.Change)
			for _, c := range plan.Changes {
				byKind[c.Kind] = c
			}
			require.Len(t, plan.Changes, 3, "%+v", plan.Changes)
			add, index, extra := byKind["column_missing"], byKind["index"], byKind["column_extra"]
			require.Equal(t, 1, add.ExecutionOrder)
			require.Equal(t, 2, index.ExecutionOrder)
			require.Equal(t, []string{add.ID}, index.DependsOn)
			require.Equal(t, diff.Manual, extra.Status)
			require.Empty(t, extra.SQL)
			for _, invalid := range [][]string{{extra.ID}, {index.ID}, {add.ID, extra.ID}} {
				_, err := selectSchemaChanges(plan, invalid)
				require.Error(t, err)
			}

			// Apply only the chosen column, preserving the existing target table's case.
			selected, err := selectSchemaChanges(plan, []string{add.ID})
			require.NoError(t, err)
			require.Equal(t, []diff.Change{add}, selected)
			require.Len(t, add.SQL, 1)
			require.Contains(t, add.SQL[0], `ALTER TABLE "Dst"."Users"`)
			require.Contains(t, add.SQL[0], `"`+tc.targetColumn+`"`)
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			if tc.to == "vastbase" {
				mock.ExpectQuery(`SELECT 'a\\b'`).WillReturnRows(sqlmock.NewRows([]string{"probe"}).AddRow(`a\\b`))
			}
			mock.ExpectExec(add.SQL[0]).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectClose()
			status, err := executeSchemaStatementChange(t.Context(), db, dst, selected[0])
			require.NoError(t, err)
			require.Equal(t, schemaApplied, status)
			require.NoError(t, db.Close())
			require.NoError(t, mock.ExpectationsWereMet())

			// Model a fresh catalog after that DDL. The index should now stand alone.
			users := dst.Tables["Users"]
			users.Columns = append(users.Columns, column(tc.targetColumn, tc.targetType))
			updated := &schemaComparePlan{Changes: diff.Build(src, dst, options)}
			require.Len(t, updated.Changes, 2)
			remaining, err := selectSchemaChanges(updated, []string{index.ID})
			require.NoError(t, err)
			require.Len(t, remaining, 1)
			require.Empty(t, remaining[0].DependsOn)
			_, err = selectSchemaChanges(updated, []string{add.ID})
			require.Error(t, err)
		})
	}
}

func TestSchemaApplyDetectsNewCaseVariantsBetweenGroups(t *testing.T) {
	names := []string{"Orders", "User"}
	for _, kind := range []string{"TABLE", "BASE TABLE", "r", "p", "f"} {
		// A limited catalog read still returns the entire name inventory.
		current := diff.Catalog{Occupied: map[string]string{"Orders": kind, "User": kind, "orders": "i", "Unrelated": kind}}
		require.NoError(t, guardSchemaCaseConflicts(current, names))
		current.Occupied["USER"] = kind
		require.ErrorContains(t, guardSchemaCaseConflicts(current, names), "User")
		delete(current.Occupied, "USER")
		current.Occupied["orders"] = kind
		require.ErrorContains(t, guardSchemaCaseConflicts(current, names), "Orders")
	}
}
