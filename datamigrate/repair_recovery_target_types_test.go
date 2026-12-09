package datamigrate

import (
	"testing"

	"dbgold/datamigrate/repair"
	"github.com/stretchr/testify/require"
)

func TestRecoveryTableTypesUseConfirmedTargetDeclarations(t *testing.T) {
	const qualified = "`app`.`orders`"
	object := repair.Object{
		Status: "draft",
		TableTypePlan: &repair.TableTypePlan{
			ColumnTypes: map[string]string{"legacy_weight": "INT", "label": "VARCHAR(80)"},
			TargetTypes: map[string]string{"stored_weight": "INT", "label": "VARCHAR(80)"},
		},
		TableAlterPlan: &repair.TableAlterPlan{Status: "draft", ColumnTypes: map[string]string{"stored_weight": "DECIMAL(30,8)"}},
		AppliedTargetColumnTypes: map[string]string{
			"stored_weight": "DECIMAL(18,4)",
		},
	}
	mapping := map[string]string{"weight": "stored_weight", "label": "label"}
	unapplied := object
	unapplied.AppliedTargetColumnTypes = nil
	require.Nil(t, recoveryTableTypes(unapplied, qualified, mapping), "neither a pending CREATE nor a pending ALTER overrides target types")
	beforeCreate := recoveryTableTypes(object, qualified, mapping)
	require.Equal(t, map[string]string{"weight": "DECIMAL(18,4)"}, beforeCreate.ColumnTypes)
	require.Equal(t, object.AppliedTargetColumnTypes, beforeCreate.TargetTypes)

	otherSQL := "CREATE TABLE `app`.`orders_other` (id INT)"
	createSQL := "CREATE\nTABLE " + qualified + " (id INT)"
	object.Units = []repair.Unit{{SQL: otherSQL, OriginalSQL: otherSQL, Status: "succeeded"}, {SQL: createSQL, OriginalSQL: createSQL, Status: "pending"}}
	require.Equal(t, beforeCreate, recoveryTableTypes(object, qualified, mapping), "another committed CREATE cannot establish the original table's plan")
	object.Units[1].Status = "succeeded"
	effective := recoveryTableTypes(object, qualified, mapping)
	require.Equal(t, map[string]string{"stored_weight": "DECIMAL(18,4)", "label": "VARCHAR(80)"}, effective.TargetTypes)
	require.Equal(t, map[string]string{"weight": "DECIMAL(18,4)", "label": "VARCHAR(80)"}, effective.ColumnTypes)
	require.Equal(t, "INT", object.TableTypePlan.TargetTypes["stored_weight"], "recovery leaves the original revision intact")
}

func TestRecoveryPreviewStopsOnUnknownTableAlter(t *testing.T) {
	o := repair.Object{Kind: "table", TableAlterPlan: &repair.TableAlterPlan{Status: "unknown"}}
	_, err := PreviewRecovery(t.Context(), nil, nil, Config{}, o, nil, nil)
	require.ErrorContains(t, err, "请先核对目标列类型修改的执行结果")
}
