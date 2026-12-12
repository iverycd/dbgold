package repair

// NativeMySQLRecoveryPlan binds reloads to the original source definition and
// the target definition validated in the preview, including generated columns.
type NativeMySQLRecoveryPlan struct {
	Session       NativeMySQLPlan `json:"session"`
	Schema        string          `json:"schema"`
	SourceDDL     string          `json:"source_ddl"`
	TargetDigest  string          `json:"target_digest"`
	AutoIncrement string          `json:"auto_increment,omitempty"`
}
