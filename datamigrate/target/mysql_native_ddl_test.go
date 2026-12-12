package target

import (
	"encoding/json"
	"testing"

	"dbgold/datamigrate/repair"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLRepairFreezesProgram(t *testing.T) {
	o := repair.Object{ID: "t", Kind: "table", SourceName: "Src", SourceTable: "Src", Schema: "dst", Table: "src", TargetName: "src", Status: "failed", SourceDDL: "CREATE TABLE Src(Id int)", ColumnMapping: map[string]string{"Id": "id"},
		NativeMySQL: &repair.NativeMySQLPlan{SourceUUID: "one", TargetUUID: "two", SourceSchema: "src", SQLMode: "STRICT_ALL_TABLES"},
		Units: []repair.Unit{
			{ID: "drop", SQL: "DROP TABLE src", OriginalSQL: "DROP TABLE src", Destructive: true, Status: "succeeded"},
			{ID: "create", SQL: "CREATE TABLE src(id int)", OriginalSQL: "CREATE TABLE src(id int)", Selected: true, Status: "failed"},
		}}
	o.NativeMySQLFingerprint = o.NativeMySQLDigest()
	data, err := json.Marshal(o)
	require.NoError(t, err)
	var saved repair.Object
	require.NoError(t, json.Unmarshal(data, &saved))
	require.NoError(t, ValidateNativeMySQLRepair(saved, saved.Units))
	for _, alter := range []func(*repair.Object){
		func(o *repair.Object) { o.Units[0].Status = "failed" },
		func(o *repair.Object) { o.Units[0].Selected = true },
		func(o *repair.Object) { o.Units[1].Status = "unknown" },
		func(o *repair.Object) { o.Units[1].SQL = "CREATE TABLE different(x int)" },
		func(o *repair.Object) { o.NativeMySQL.Definer = "another@host" },
		func(o *repair.Object) { o.SourceDDL = "CREATE TABLE Src(x int)" },
		func(o *repair.Object) { o.ColumnMapping["Id"] = "other" },
		func(o *repair.Object) { o.Dependencies = []string{"x"} },
	} {
		var changed repair.Object
		require.NoError(t, json.Unmarshal(data, &changed))
		alter(&changed)
		require.Error(t, ValidateNativeMySQLRepair(changed, changed.Units))
	}
}
