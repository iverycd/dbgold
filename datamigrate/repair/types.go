// Package repair contains the durable, credential-free migration repair contract.
package repair

import (
	"context"
	"crypto/sha256"
	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/mysqldmtrigger"
	"dbgold/datamigrate/mysqltrigger"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/pgoracle"
	"dbgold/datamigrate/source"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

type Unit struct {
	ID          string               `json:"id"`
	SQL         string               `json:"sql"`
	OriginalSQL string               `json:"original_sql"`
	Status      string               `json:"status"`
	Error       string               `json:"error,omitempty"`
	DriverError *failure.DriverError `json:"driver_error,omitempty"`
	Selected    bool                 `json:"selected"`
	Destructive bool                 `json:"destructive"`
}

// AttemptUnits keeps execution progress and clears diagnostics that belong
// to an earlier attempt. The original and prior attempt records retain them.
func AttemptUnits(units []Unit) []Unit {
	out := slices.Clone(units)
	for i := range out {
		out[i].DriverError = nil
	}
	return out
}

type Object struct {
	NativeMySQL              *NativeMySQLPlan       `json:"native_mysql,omitempty"`
	NativeMySQLFingerprint   string                 `json:"native_mysql_fingerprint,omitempty"`
	PGFamily                 bool                   `json:"pg_family,omitempty"`
	PGFamilyFingerprint      string                 `json:"pg_family_fingerprint,omitempty"`
	TableTypePlan            *TableTypePlan         `json:"table_type_plan,omitempty"`
	TableTypeEditable        bool                   `json:"table_type_editable,omitempty"` // Response capability only.
	TableTypeBlocker         string                 `json:"table_type_blocker,omitempty"`  // Response capability only.
	TableAlterPlan           *TableAlterPlan        `json:"table_alter_plan,omitempty"`
	TableAlterEditable       bool                   `json:"table_alter_editable,omitempty"` // Response capability only.
	TableAlterBlocker        string                 `json:"table_alter_blocker,omitempty"`  // Response capability only.
	AppliedTargetColumnTypes map[string]string      `json:"applied_target_column_types,omitempty"`
	TableTypeManualDraft     *TableTypeManualDraft  `json:"table_type_manual_draft,omitempty"`
	ManualSQL                bool                   `json:"manual_sql,omitempty"`               // Selected units are user-authored SQL for the bound target connection.
	XuguManualDDLEditable    bool                   `json:"xugu_manual_ddl_editable,omitempty"` // Response capability only.
	PGOracleSequence         *pgoracle.SequencePlan `json:"pg_oracle_sequence,omitempty"`
	GaussDBDistribution      []string               `json:"gaussdb_distribution,omitempty"`
	PartitionPlan            *partition.Plan        `json:"partition_plan,omitempty"`
	NativeViewDraft          *NativeViewDraft       `json:"native_view_draft,omitempty"`
	NativeViewEditable       bool                   `json:"native_view_editable,omitempty"`
	ManualTrigger            *ManualTriggerPlan     `json:"manual_trigger,omitempty"`
	ManualTriggerEditable    bool                   `json:"manual_trigger_editable,omitempty"` // Response capability only; never execution authority.
	Native                   *damengnative.Object   `json:"native,omitempty"`
	NativeFingerprint        string                 `json:"native_fingerprint,omitempty"`
	NativeTable              *damengnative.Table    `json:"native_table,omitempty"`
	MySQLPGTrigger           *mysqltrigger.Plan     `json:"mysql_pg_trigger,omitempty"`
	MySQLDamengTrigger       *mysqldmtrigger.Plan   `json:"mysql_dameng_trigger,omitempty"`
	TriggerFailureStage      string                 `json:"trigger_failure_stage,omitempty"`
	// Deprecated metadata is retained only to read old records; it does not affect execution status.
	Verification        *Verification        `json:"verification,omitempty"`
	ManualVerification  *ManualVerification  `json:"manual_verification,omitempty"`
	OriginalStatus      string               `json:"original_status"`
	OriginalError       string               `json:"original_error"`
	OriginalDriverError *failure.DriverError `json:"original_driver_error,omitempty"`
	ID                  string               `json:"id"`
	Kind                string               `json:"kind"`
	Name                string               `json:"name"`
	Table               string               `json:"table,omitempty"`
	SourceName          string               `json:"source_name,omitempty"`
	SourceTable         string               `json:"source_table,omitempty"`
	TargetName          string               `json:"target_name"`
	TargetOwner         string               `json:"target_owner,omitempty"`
	TargetOwnerID       int64                `json:"target_owner_id,omitempty"`
	Schema              string               `json:"schema"`
	DDL                 string               `json:"ddl"`
	SourceDDL           string               `json:"source_ddl,omitempty"` // Reference only; never an execution candidate.
	DiagnosticOnly      bool                 `json:"diagnostic_only,omitempty"`
	SuggestedDDL        string               `json:"suggested_ddl,omitempty"`
	Error               string               `json:"error,omitempty"`
	Status              string               `json:"status"`
	Units               []Unit               `json:"units"`
	Dependencies        []string             `json:"dependencies"`
	ColumnMapping       map[string]string    `json:"column_mapping,omitempty"`
	RefColumnMapping    map[string]string    `json:"ref_column_mapping,omitempty"`
	Columns             []source.ColumnInfo  `json:"columns,omitempty"`
	SourceColumns       []source.ColumnInfo  `json:"source_columns,omitempty"`
	Index               *source.IndexInfo    `json:"index,omitempty"`
	ForeignKey          *source.FKInfo       `json:"foreign_key,omitempty"`
	Sequence            *source.SequenceInfo `json:"sequence,omitempty"`
	Comment             *source.CommentInfo  `json:"comment,omitempty"`
	Legacy              bool                 `json:"legacy"`
	RequiresReview      bool                 `json:"requires_review"`
	DataStatus          string               `json:"data_status,omitempty"`
}

// TableTypePlan records the reviewed target declaration and the source definition
// it was generated from. Source types remain available for decoding source rows.
type TableTypePlan struct {
	ColumnTypes       map[string]string    `json:"column_types"`
	TargetTypes       map[string]string    `json:"target_types"`
	SourceFingerprint string               `json:"source_fingerprint"`
	BindingVersion    int                  `json:"binding_version,omitempty"`
	OriginalNative    *damengnative.Object `json:"original_native,omitempty"`
	OriginalPartition *partition.Plan      `json:"original_partition,omitempty"`
}

type TableTypeColumn struct {
	SourceName string `json:"source_name"`
	SourceType string `json:"source_type"`
	TargetName string `json:"target_name"`
	TargetType string `json:"target_type"`
}

const TableAlterAttemptKind = "table_type_alter"

// TableAlterTarget describes the live target, including a read-only inventory
// when a table exists but structural repair cannot currently be executed.
type TableAlterTarget struct {
	Exists  bool
	Columns []TableTypeColumn
	Blocker string
}

// TableAlterPlan is independent of the original CREATE units. Its declarations
// are keyed by live target column name and become effective only after readback.
type TableAlterPlan struct {
	ColumnTypes       map[string]string `json:"column_types"`
	TargetFingerprint string            `json:"target_fingerprint"`
	IdentityMode      string            `json:"identity_mode,omitempty"`
	BindingVersion    int               `json:"binding_version"`
	ObjectVersion     int               `json:"object_version"`
	Status            string            `json:"status"`
	Error             string            `json:"error,omitempty"`
	Units             []Unit            `json:"units"`
}

func (o *Object) MarkTableAlterUnknown(message string) {
	if plan := o.TableAlterPlan; plan != nil {
		plan.Status, plan.Error = "unknown", message
		for i := range plan.Units {
			if plan.Units[i].Status == "running" {
				plan.Units[i].Status, plan.Units[i].Error, plan.Units[i].Selected = "unknown", message, false
			}
		}
	}
}

type TableTypeManualDraft struct {
	Units         []Unit            `json:"units"`
	ColumnMapping map[string]string `json:"column_mapping,omitempty"`
}

// ManualTriggerPlan records an explicitly authored target revision. Original is
// the first pre-edit object, not another revision, so source provenance and the
// automatic conversion plan remain available without becoming executable again.
type ManualTriggerPlan struct {
	SQL         string   `json:"sql"`
	FunctionSQL string   `json:"function_sql,omitempty"` // PG trigger functions are saved as a separate execution unit.
	Owner       string   `json:"owner,omitempty"`
	Revision    int      `json:"revision"`
	Original    *Object  `json:"original"`
	PreviousSQL []string `json:"previous_sql,omitempty"`
}

// TrustedManualTrigger binds the saved program to the existing repair identity.
// The response-only editability flag does not participate in this check.
func (o Object) TrustedManualTrigger() bool {
	p := o.ManualTrigger
	if p == nil || p.Revision < 1 || p.Original == nil || p.Original.ManualTrigger != nil || o.Kind != "trigger" || o.DiagnosticOnly || o.Schema == "" || o.TargetName == "" || o.Table == "" {
		return false
	}
	if p.FunctionSQL != "" {
		return o.trustedPGManualTrigger()
	}
	d, err := damengnative.ParseTableTriggerSQL(p.SQL, o.Schema)
	if err != nil || d.Schema != o.Schema || d.Name != o.TargetName || d.TableSchema != o.Schema || d.Table != o.Table || p.Original.Kind != "trigger" || p.Original.Schema != o.Schema || p.Original.TargetName != o.TargetName {
		return false
	}
	creates := 0
	for _, unit := range o.Units {
		if unit.SQL == p.SQL {
			creates++
		}
	}
	return creates == 1 && (o.Native != nil && o.TrustedNative() || o.Native == nil && len(o.Units) == 1)
}

type Verification struct {
	Status  string `json:"status"` // succeeded, failed, unknown
	Message string `json:"message"`
}

type ManualVerification struct {
	ConfirmedBy uint      `json:"confirmed_by"`
	ConfirmedAt time.Time `json:"confirmed_at"`
	Evidence    string    `json:"evidence"`
	Fingerprint string    `json:"fingerprint"`
}

func (o Object) AllUnitsSucceeded() bool {
	if len(o.Units) == 0 {
		return false
	}
	for _, u := range o.Units {
		if u.Status != "succeeded" || strings.TrimSpace(u.SQL) == "" || u.Error != "" {
			return false
		}
	}
	return true
}

// NormalizeLegacyExecution upgrades the old verification-gated status using
// complete saved execution evidence. It never replays SQL or modifies history.
func (o *Object) NormalizeLegacyExecution() bool {
	if o.Status != "unverified" {
		return false
	}
	o.Status = "unknown"
	if !o.DiagnosticOnly && o.AllUnitsSucceeded() {
		o.Status = "succeeded"
		for i := range o.Units {
			o.Units[i].Selected = false
		}
	}
	return true
}

// CanEditDDL requires an object identity, not just a report category label.
func (o Object) CanEditDDL() bool {
	if o.NativeMySQL != nil || o.NativeMySQLFingerprint != "" {
		return false
	}
	if o.PGFamily {
		return false
	}
	if o.ManualSQL {
		return true
	}
	if o.Sequence != nil && o.Sequence.Native != nil && o.Sequence.Native.OracleCross {
		return false
	}
	if o.PGOracleSequence != nil {
		return false
	}
	if o.ManualTrigger != nil {
		return o.TrustedManualTrigger()
	}
	if o.Native != nil {
		return false
	}
	if o.DiagnosticOnly || strings.TrimSpace(o.Schema) == "" || strings.TrimSpace(o.TargetName) == "" {
		return false
	}
	switch o.Kind {
	case "table", "tables", "view", "views", "sequence", "sequences", "owner", "distribution":
		return true
	case "index", "indexes", "primary_key", "primary_keys", "primaryKeys", "unique", "foreign_key", "foreign_keys", "constraints", "comment", "comments":
		return o.Table != "" || o.DDL != "" || len(o.Units) > 0
	default:
		return false
	}
}

// Generated MySQL trigger programs can be retried as a complete immutable
// transaction, while remaining unavailable to the general SQL draft editor.
func (o Object) CanExecuteDDL() bool {
	if o.NativeMySQL != nil || o.NativeMySQLFingerprint != "" {
		return len(o.Units) > 0 && o.TrustedNativeMySQL()
	}
	if o.PGFamily {
		return o.TrustedPGFamily()
	}
	if o.ManualSQL {
		return true
	}
	if o.Sequence != nil && o.Sequence.Native != nil && o.Sequence.Native.OracleCross {
		return o.TrustedCrossOracleSequence()
	}
	if o.PGOracleSequence != nil {
		return o.TrustedPGOracleSequence()
	}
	if o.ManualTrigger != nil {
		return o.TrustedManualTrigger()
	}
	if o.Native != nil {
		return o.TrustedNative()
	}
	return o.CanEditDDL() || (!o.DiagnosticOnly && o.Kind == "trigger" && (o.MySQLPGTrigger != nil || o.MySQLDamengTrigger != nil) && o.Schema != "" && o.TargetName != "")
}

// TrustedPGOracleSequence keeps generated sequence and trigger programs tied to
// the durable source/target identities; they are never editable SQL drafts.
func (o Object) TrustedPGOracleSequence() bool {
	p := o.PGOracleSequence
	if p == nil || o.DiagnosticOnly || p.Schema != o.Schema || p.Validate() != nil || len(o.Units) != 1 {
		return false
	}
	var expected, alternate string
	if o.Kind == "sequence" && o.TargetName == p.Name {
		original := *p
		original.Identity = nil
		statements, err := original.SequenceStatements()
		if err != nil || len(statements) != 1 {
			return false
		}
		expected = statements[0].SQL
		if p.Identity != nil {
			if calibrated, err := p.CalibrationStatements(); err == nil && len(calibrated) == 1 {
				alternate = calibrated[0].SQL
			}
		}
	} else if o.Kind == "trigger" {
		for _, b := range p.Bindings {
			if b.Trigger == o.TargetName && b.Table == o.Table {
				expected = p.TriggerSQL(b)
			}
		}
	}
	return o.Units[0].SQL == o.Units[0].OriginalSQL && (expected != "" && o.Units[0].SQL == expected || alternate != "" && o.Units[0].SQL == alternate)
}

// TrustedNative binds the immutable server-side plan and every physical unit.
// A generic SQL draft can never acquire native execution authority.
func (o Object) TrustedNative() bool {
	if o.DiagnosticOnly || o.Native == nil || o.Native.Managed || o.Schema == "" || o.Schema != o.Native.Schema || o.TargetName != o.Native.Name || o.NativeFingerprint == "" || o.NativeFingerprint != damengnative.Fingerprint(o.Native) || len(o.Units) != len(o.Native.Units) {
		return false
	}
	for i, u := range o.Units {
		if u.SQL == "" || u.SQL != u.OriginalSQL || u.SQL != o.Native.Units[i].SQL {
			return false
		}
	}
	return len(o.Units) > 0 && (o.NativeViewDraft == nil || o.trustedViewRevision())
}

type RecoveryPreview struct {
	NativeMySQL   *NativeMySQLRecoveryPlan `json:"native_mysql,omitempty"`
	TableTypePlan *TableTypePlan           `json:"table_type_plan,omitempty"`
	// Fresh conversion metadata for PG → MySQL. SourceColumns remains the raw
	// catalog shape used to verify old jobs and bind the persisted preview.
	PGMySQLColumns       []source.ColumnInfo     `json:"-"`
	CrossOracleSequences []source.SequenceInfo   `json:"cross_oracle_sequences,omitempty"`
	PGOracleSequences    []pgoracle.SequencePlan `json:"pg_oracle_sequences,omitempty"`
	PartitionPlan        *partition.Plan         `json:"partition_plan,omitempty"`
	PartitionSourceRows  map[string]int64        `json:"partition_source_rows,omitempty"`
	PartitionTargetRows  map[string]int64        `json:"partition_target_rows,omitempty"`
	NativeTable          *damengnative.Table     `json:"native_table,omitempty"`
	NativeObject         *damengnative.Object    `json:"native_object,omitempty"`
	NativeUnits          []Unit                  `json:"native_units,omitempty"`
	NativeDisable        []damengnative.Unit     `json:"native_disable,omitempty"`
	NativeRestore        []damengnative.Unit     `json:"native_restore,omitempty"`
	ObjectID             string                  `json:"object_id"`
	SourceTable          string                  `json:"source_table"`
	TargetTable          string                  `json:"target_table"`
	QualifiedTarget      string                  `json:"qualified_target"`
	SourceRows           int64                   `json:"source_rows"`
	TargetRows           int64                   `json:"target_rows"`
	ColumnMapping        map[string]string       `json:"column_mapping"`
	SourceColumns        []source.ColumnInfo     `json:"source_columns"`
	TargetColumns        []source.ColumnInfo     `json:"target_columns"`
	Related              []Object                `json:"related"`
	DataRequired         bool                    `json:"data_required"`
	Fingerprint          string                  `json:"fingerprint"`
	Warnings             []string                `json:"warnings"`
}

type RecoveryResult struct {
	DataStatus    string               `json:"data_status"`
	Status        string               `json:"status"`
	CommittedRows int64                `json:"committed_rows"`
	SourceRows    int64                `json:"source_rows"`
	TargetRows    int64                `json:"target_rows"`
	Error         string               `json:"error,omitempty"`
	DriverError   *failure.DriverError `json:"driver_error,omitempty"`
}

func Hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// An observer sees SQL execution and read-only "reused" verification events;
// display SQL is never split to infer physical execution units.
type Event struct {
	SQL         string
	Status      string
	Error       string
	DriverError *failure.DriverError
}
type observerKey struct{}

func WithObserver(ctx context.Context, fn func(Event) error) context.Context {
	return context.WithValue(ctx, observerKey{}, fn)
}
func Observe(ctx context.Context, sql, status string, err error) error {
	event := Event{SQL: sql, Status: status}
	if err != nil {
		event.Error = err.Error()
		event.DriverError = failure.DriverDiagnostic(err)
	}
	return ObserveEvent(ctx, event)
}

// ObserveEvent forwards an existing execution observation intact.
func ObserveEvent(ctx context.Context, event Event) error {
	if fn, ok := ctx.Value(observerKey{}).(func(Event) error); ok {
		return fn(event)
	}
	return nil
}

// Bind each PG retry to its immutable scope and complete SQL program, excluding
// execution status so checkpoints never invalidate the original definition.
func (o Object) PGFamilyDigest() string {
	statements := make([]string, len(o.Units))
	for i, u := range o.Units {
		statements[i] = u.OriginalSQL
	}
	return Hash([]any{o.ID, o.Kind, o.Table, o.TargetName, o.Schema, statements})
}
func (o Object) TrustedPGFamily() bool {
	if !o.PGFamily || o.ManualSQL || o.DiagnosticOnly || o.Schema == "" || o.TargetName == "" || len(o.Units) == 0 || o.PGFamilyFingerprint != o.PGFamilyDigest() {
		return false
	}
	for _, u := range o.Units {
		if u.SQL == "" || u.SQL != u.OriginalSQL || u.Destructive {
			return false
		}
	}
	return true
}
