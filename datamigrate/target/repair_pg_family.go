package target

import (
	"context"
	"fmt"
	"strings"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
)

func pgFamilyRetryable(status string) bool {
	switch status {
	case "pending", "failed", "blocked", "cancelled", "rolled_back":
		return true
	}
	return false
}

// ValidatePGFamilyRepair checks the complete, ordered program before claiming
// a repair attempt and again before opening its transaction.
func ValidatePGFamilyRepair(obj repair.Object, units []repair.Unit) error {
	if !obj.TrustedPGFamily() || len(units) != len(obj.Units) {
		return fmt.Errorf("PG 内核互迁修复必须使用原始完整计划")
	}
	if !pgFamilyRetryable(obj.Status) {
		return fmt.Errorf("PG 内核互迁对象状态 %q 不允许重试", obj.Status)
	}
	for i, unit := range units {
		old := obj.Units[i]
		if unit.ID == "" || unit.ID != old.ID || unit.SQL != old.SQL || unit.OriginalSQL != old.OriginalSQL ||
			!unit.Selected || !old.Selected || unit.Destructive || unit.Status != old.Status || !pgFamilyRetryable(unit.Status) {
			return fmt.Errorf("PG 内核互迁修复步骤 %d 与原计划不一致或状态不允许重试", i+1)
		}
		// The generator emits setval only after creating the sequence or identity.
		sql := strings.ToUpper(strings.TrimSpace(unit.SQL))
		restoreState := (obj.Kind == "table" || obj.Kind == "sequence") && i > 0 && strings.HasPrefix(sql, "SELECT SETVAL(")
		if !strings.HasPrefix(sql, "CREATE ") && !strings.HasPrefix(sql, "ALTER ") &&
			!strings.HasPrefix(sql, "COMMENT ON ") && !restoreState {
			return fmt.Errorf("PG 内核互迁修复步骤 %d 不是可重试的对象 DDL", i+1)
		}
	}
	return nil
}

func executePGFamilyRepair(ctx context.Context, w Writer, obj repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
	out := repair.AttemptUnits(units)
	if err := ValidatePGFamilyRepair(obj, out); err != nil {
		return out, err
	}
	if w == nil || !source.IsPGFamily(w.DBType()) {
		return out, fmt.Errorf("PG 内核互迁修复需要 PG 内核目标库")
	}
	selected, err := selectedRepairSteps(out)
	if err != nil {
		return out, err
	}
	a, err := pgFamilyAccess(ctx, w)
	if err != nil {
		return out, err
	}
	if a.schema != obj.Schema {
		return out, fmt.Errorf("目标 schema 与原修复对象不一致")
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if _, err = executeTargetSQL(ctx, tx, "SET LOCAL search_path TO "+source.QuotePGIdent(a.schema)); err != nil {
		return out, err
	}
	err = runRepairSteps(ctx, out, selected, tx, func(i int) error {
		_, e := executeTargetSQL(ctx, tx, out[i].SQL)
		return e
	}, onStep)
	return out, err
}
