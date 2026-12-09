package target

import (
	"testing"

	"dbgold/datamigrate/repair"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestVerifyRepairTableTypesUsesCatalogDeclaration(t *testing.T) {
	w, mock := repairPGMock(t)
	o := repair.Object{Schema: "app", TargetName: "numbers", TableTypePlan: &repair.TableTypePlan{TargetTypes: map[string]string{"value": "DECIMAL(18,4)"}}}
	description := []string{"attname", "format_type"}
	mock.ExpectQuery(`pg_catalog.format_type`).WithArgs("app", "numbers").WillReturnRows(sqlmock.NewRows(description).AddRow("value", "numeric(18,4)"))
	require.NoError(t, VerifyRepairTableTypes(t.Context(), w, o))
	mock.ExpectQuery(`pg_catalog.format_type`).WithArgs("app", "numbers").WillReturnRows(sqlmock.NewRows(description).AddRow("value", "numeric(18,2)"))
	require.ErrorContains(t, VerifyRepairTableTypes(t.Context(), w, o), "numeric(18,2)")
	mock.ExpectQuery(`pg_catalog.format_type`).WithArgs("app", "numbers").WillReturnRows(sqlmock.NewRows(description))
	require.ErrorContains(t, VerifyRepairTableTypes(t.Context(), w, o), "缺少列 value")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCanonicalRepairColumnTypePreservesTypeSemantics(t *testing.T) {
	for _, item := range []struct {
		family, a, b string
		equal        bool
	}{
		{"mysql", "INTEGER UNSIGNED", "int(10) unsigned", true},
		{"mysql", "BIGINT", "bigint unsigned", false},
		{"mysql", "bool", "tinyint(1)", true},
		{"mysql", "enum('x, y')", "ENUM('x,y')", false},
		{"postgres", "VARCHAR(9)", "character varying(9)", true},
		{"postgres", "TIMESTAMP WITH TIME ZONE", "timestamp(6) with time zone", true},
		{"postgres", "TIME", "time with time zone", false},
		{"postgres", `app."ExactCase"`, `"ExactCase"`, true},
		{"postgres", `"ExactCase"`, "exactcase", false},
		{"sqlserver", "[app].[Code]", "app.Code", true},
		{"oracle", "NUMBER(20)", "number(20,0)", true},
	} {
		t.Run(item.family+"/"+item.a, func(t *testing.T) {
			require.Equal(t, item.equal, canonicalRepairColumnType(item.family, "app", item.a) == canonicalRepairColumnType(item.family, "app", item.b))
		})
	}
}
