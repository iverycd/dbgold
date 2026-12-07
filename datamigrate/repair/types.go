// Package repair contains the durable, credential-free migration repair contract.
package repair

import (
	"context"
	"crypto/sha256"
	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/mysqldmtrigger"
	"dbgold/datamigrate/mysqltrigger"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/pgoracle"
	"dbgold/datamigrate/source"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

type Unit struct {
	ID          string `json:"id"`
	SQL         string `json:"sql"`
	OriginalSQL string `json:"original_sql"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	Selected    bool   `json:"selected"`
	Destructive bool   `json:"destructive"`
}

type Object struct {
	ManualSQL             bool                   `json:"manual_sql,omitempty"`               // Selected units are user-authored SQL for the bound target connection.
	XuguManualDDLEditable bool                   `json:"xugu_manual_ddl_editable,omitempty"` // Response capability only.
	PGOracleSequence      *pgoracle.SequencePlan `json:"pg_oracle_sequence,omitempty"`
	GaussDBDistribution   []string               `json:"gaussdb_distribution,omitempty"`
	PartitionPlan         *partition.Plan        `json:"partition_plan,omitempty"`
	NativeViewDraft       *NativeViewDraft       `json:"native_view_draft,omitempty"`
	NativeViewEditable    bool                   `json:"native_view_editable,omitempty"`
	ManualTrigger         *ManualTriggerPlan     `json:"manual_trigger,omitempty"`
	ManualTriggerEditable bool                   `json:"manual_trigger_editable,omitempty"` // Response capability only; never execution authority.
	Native                *damengnative.Object   `json:"native,omitempty"`
	NativeFingerprint     string                 `json:"native_fingerprint,omitempty"`
	NativeTable           *damengnative.Table    `json:"native_table,omitempty"`
	MySQLPGTrigger        *mysqltrigger.Plan     `json:"mysql_pg_trigger,omitempty"`
	MySQLDamengTrigger    *mysqldmtrigger.Plan   `json:"mysql_dameng_trigger,omitempty"`
	TriggerFailureStage   string                 `json:"trigger_failure_stage,omitempty"`
	// Deprecated metadata is retained only to read old records; it does not affect execution status.
	Verification       *Verification        `json:"verification,omitempty"`
	ManualVerification *ManualVerification  `json:"manual_verification,omitempty"`
	OriginalStatus     string               `json:"original_status"`
	OriginalError      string               `json:"original_error"`
	ID                 string               `json:"id"`
	Kind               string               `json:"kind"`
	Name               string               `json:"name"`
	Table              string               `json:"table,omitempty"`
	SourceName         string               `json:"source_name,omitempty"`
	SourceTable        string               `json:"source_table,omitempty"`
	TargetName         string               `json:"target_name"`
	TargetOwner        string               `json:"target_owner,omitempty"`
	TargetOwnerID      int64                `json:"target_owner_id,omitempty"`
	Schema             string               `json:"schema"`
	DDL                string               `json:"ddl"`
	SourceDDL          string               `json:"source_ddl,omitempty"` // Reference only; never an execution candidate.
	DiagnosticOnly     bool                 `json:"diagnostic_only,omitempty"`
	SuggestedDDL       string               `json:"suggested_ddl,omitempty"`
	Error              string               `json:"error,omitempty"`
	Status             string               `json:"status"`
	Units              []Unit               `json:"units"`
	Dependencies       []string             `json:"dependencies"`
	ColumnMapping      map[string]string    `json:"column_mapping,omitempty"`
	RefColumnMapping   map[string]string    `json:"ref_column_mapping,omitempty"`
	Columns            []source.ColumnInfo  `json:"columns,omitempty"`
	SourceColumns      []source.ColumnInfo  `json:"source_columns,omitempty"`
	Index              *source.IndexInfo    `json:"index,omitempty"`
	ForeignKey         *source.FKInfo       `json:"foreign_key,omitempty"`
	Sequence           *source.SequenceInfo `json:"sequence,omitempty"`
	Comment            *source.CommentInfo  `json:"comment,omitempty"`
	Legacy             bool                 `json:"legacy"`
	RequiresReview     bool                 `json:"requires_review"`
	DataStatus         string               `json:"data_status,omitempty"`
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
	DataStatus    string `json:"data_status"`
	Status        string `json:"status"`
	CommittedRows int64  `json:"committed_rows"`
	SourceRows    int64  `json:"source_rows"`
	TargetRows    int64  `json:"target_rows"`
	Error         string `json:"error,omitempty"`
}

func Hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// An observer sees SQL execution and read-only "reused" verification events;
// display SQL is never split to infer physical execution units.
type Event struct {
	SQL    string
	Status string
	Error  string
}
type observerKey struct{}

func WithObserver(ctx context.Context, fn func(Event) error) context.Context {
	return context.WithValue(ctx, observerKey{}, fn)
}
func Observe(ctx context.Context, sql, status string, err error) error {
	if fn, ok := ctx.Value(observerKey{}).(func(Event) error); ok {
		e := Event{SQL: sql, Status: status}
		if err != nil {
			e.Error = err.Error()
		}
		return fn(e)
	}
	return nil
}
