package target

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
)

// OracleGaussSequenceRetrySQL keeps a failed final verification retryable even
// when every write committed. It is a ledger marker, never a database command.
const OracleGaussSequenceRetrySQL = "-- 重新核验 GaussDB 自增序列"

// Data recovery may advance a verified existing generator, but must never
// create one or replace a default. Missing bindings await object repair.
func (w *GaussDBWriter) oracleGaussBoundAdvance(ctx context.Context, seq source.SequenceInfo) (bool, []dialect.Statement, error) {
	col, err := w.oracleGaussColumn(ctx, seq)
	if err != nil || !col.bound {
		return false, nil, err
	}
	ss, next, err := w.prepareOracleGaussSequence(ctx, seq, "", col)
	if err != nil {
		return false, nil, err
	}
	if len(ss) > 0 && ss[len(ss)-1].SQL == oracleGaussSetval(col.schema, dialect.SequenceName(w.dia, seq), next) {
		return true, ss[len(ss)-1:], nil
	}
	return true, nil, nil
}

func validateOracleGaussRepairScope(obj repair.Object) error {
	s := obj.Sequence
	if repairKind(obj.Kind) != "sequence" || obj.Schema == "" || obj.Table == "" || s == nil ||
		s.OracleGauss == nil || s.Unsupported != "" || s.TableName != obj.Table || s.ColumnName == "" ||
		dialect.SequenceName(dialect.NewPostgres("gaussdb"), *s) != obj.TargetName {
		return fmt.Errorf("GaussDB 自增序列与原修复对象不一致")
	}
	return nil
}

func oracleGaussRepairOwner(obj repair.Object) string {
	if obj.Sequence.OracleGauss.ChangeOwner {
		return obj.Schema
	}
	return ""
}

// Both CREATE ... START n and setval(..., n, false) end with the planned
// start as their last numeric field. Compare the entire regenerated statement.
var oracleGaussRepairValue = regexp.MustCompile(`([0-9]+)[^0-9]*$`)

// ValidateOracleGaussSequenceRepair binds the request to the complete generated
// object. The saved SQL is evidence, not the executable plan for a retry.
func ValidateOracleGaussSequenceRepair(obj repair.Object, units []repair.Unit, dbType string) error {
	if dbType != "gaussdb" || obj.ManualSQL || len(units) == 0 || len(obj.Units) != len(units) {
		return fmt.Errorf("GaussDB 自增序列修复需保留完整的自动校准方案")
	}
	if err := validateOracleGaussRepairScope(obj); err != nil {
		return err
	}
	d := dialect.NewPostgres(dbType)
	s, owner := *obj.Sequence, oracleGaussRepairOwner(obj)
	bindings := d.SequenceStatements(obj.Schema, s, owner)[1:]
	for i, u := range units {
		orig := obj.Units[i]
		if u.ID != orig.ID || u.Status != orig.Status || u.SQL != orig.OriginalSQL || u.SQL != u.OriginalSQL || u.Destructive {
			return fmt.Errorf("GaussDB 自增序列修复不支持编辑或重排自动校准步骤")
		}
		switch {
		case len(bindings) > 0 && u.SQL == bindings[0].SQL:
			bindings = bindings[1:]
			continue
		case i == len(units)-1 && u.SQL == OracleGaussSequenceRetrySQL:
			continue
		}
		if m := oracleGaussRepairValue.FindStringSubmatch(u.SQL); m != nil {
			n, err := strconv.ParseInt(m[1], 10, 64)
			if err == nil && n > 0 {
				s.StartValue = n
				if i == 0 && u.SQL == d.SequenceStatements(obj.Schema, s, owner)[0].SQL ||
					len(bindings) == 0 && u.SQL == oracleGaussSetval(obj.Schema, obj.TargetName, n) {
					continue
				}
			}
		}
		return fmt.Errorf("GaussDB 自增序列第 %d 步与目标表、列或生成规则不符", i+1)
	}
	if len(bindings) > 0 {
		return fmt.Errorf("GaussDB 自增序列修复缺少完整的目标列绑定步骤")
	}
	return nil
}

func (w *GaussDBWriter) executeOracleGaussSequenceRepair(ctx context.Context, obj repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
	// Keep the committed prefix, replacing only the pending work. In particular,
	// do not recreate a disappeared sequence after an earlier successful CREATE.
	out := make([]repair.Unit, 0, len(units))
	committed := map[string]bool{}
	canCreate := false
	for pos, u := range units {
		switch u.Status {
		case "running", "unknown":
			return units, fmt.Errorf("GaussDB 序列步骤执行结果未知，请先核对目标状态")
		case "succeeded":
			if pos != len(out) {
				return units, fmt.Errorf("GaussDB 序列已执行步骤的顺序与原计划不符")
			}
			u.Selected = false
			out = append(out, u)
			committed[u.SQL] = true
		default:
			if !u.Selected {
				return units, fmt.Errorf("请选择全部未完成的 GaussDB 自增序列步骤")
			}
			canCreate = canCreate || strings.HasPrefix(u.SQL, "CREATE SEQUENCE ")
		}
	}
	if len(out) == len(units) {
		return units, fmt.Errorf("未选择待处理的自增序列步骤")
	}
	seq := *obj.Sequence
	ss, _, err := w.PrepareOracleGaussSequence(ctx, seq, oracleGaussRepairOwner(obj))
	if err != nil {
		return units, err
	}
	if len(ss) > 0 && strings.HasPrefix(ss[0].SQL, "CREATE SEQUENCE ") && !canCreate {
		return units, fmt.Errorf("原目标序列已不存在，禁止重新创建")
	}
	if n := len(ss); n > 0 && strings.HasPrefix(ss[n-1].SQL, "SELECT setval(") && committed[ss[n-1].SQL] {
		return units, fmt.Errorf("目标序列进度与已执行的校准结果不符，请核对目标状态")
	}
	i := len(out)
	ss = slices.DeleteFunc(ss, func(s dialect.Statement) bool { return committed[s.SQL] })
	for _, st := range ss {
		out = append(out, repair.Unit{ID: fmt.Sprintf("step-%d", len(out)+1), SQL: st.SQL, OriginalSQL: st.SQL, Status: "pending", Selected: true})
	}
	persist := func() error {
		if onStep == nil {
			return nil
		}
		return onStep(slices.Clone(out))
	}
	ctx = repair.WithObserver(ctx, func(event repair.Event) error {
		if i >= len(out) || event.SQL != out[i].SQL {
			return fmt.Errorf("GaussDB 序列执行步骤与校准方案不符")
		}
		u := &out[i]
		u.Status, u.Error, u.DriverError = event.Status, event.Error, event.DriverError
		u.Selected = u.Status != "succeeded"
		if err := persist(); err != nil {
			if event.Status == "running" {
				u.Status = "pending"
			} else {
				u.Status, u.Error = "unknown", err.Error()
			}
			return err
		}
		if event.Status == "succeeded" {
			i++
		}
		return nil
	})
	err = w.ExecuteOracleGaussSequence(ctx, seq, ss)
	if err != nil && i == len(out) {
		out = append(out, repair.Unit{
			ID: "verify", SQL: OracleGaussSequenceRetrySQL, OriginalSQL: OracleGaussSequenceRetrySQL,
			Status: "failed", Error: err.Error(), DriverError: failure.DriverDiagnostic(err), Selected: true,
		})
		return out, errors.Join(err, persist())
	}
	return out, err
}
