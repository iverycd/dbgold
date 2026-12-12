package repair

// NativeMySQLPlan binds immutable DDL and the trigger creation environment to
// the physical databases that were inspected before the load.
type NativeMySQLPlan struct {
	SourceUUID   string `json:"source_uuid"`
	TargetUUID   string `json:"target_uuid"`
	SourceSchema string `json:"source_schema"`
	SQLMode      string `json:"sql_mode,omitempty"`
	Charset      string `json:"charset,omitempty"`
	Collation    string `json:"collation,omitempty"`
	Definer      string `json:"definer,omitempty"`
}

func (o Object) NativeMySQLDigest() string {
	steps := make([]any, len(o.Units))
	for i, u := range o.Units {
		steps[i] = []any{u.ID, u.OriginalSQL, u.Destructive}
	}
	return Hash([]any{o.NativeMySQL, o.ID, o.Kind, o.SourceTable, o.SourceName, o.Table, o.TargetName, o.Schema, o.Dependencies, o.SourceDDL, o.SourceColumns, o.ColumnMapping, o.PartitionPlan, steps})
}
func (o Object) TrustedNativeMySQL() bool {
	p := o.NativeMySQL
	if p == nil || p.SourceUUID == "" || p.TargetUUID == "" || p.SourceSchema == "" || o.Schema == "" || o.TargetName == "" || o.DiagnosticOnly || o.ManualSQL || o.NativeMySQLFingerprint != o.NativeMySQLDigest() {
		return false
	}
	for _, u := range o.Units {
		if u.SQL == "" || u.SQL != u.OriginalSQL {
			return false
		}
	}
	return true
}
