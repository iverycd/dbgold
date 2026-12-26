package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// A retry or a divergent target may already contain the locator. Assigning a
// different alternate key during an upsert can fire ON UPDATE even though the
// MySQL event was INSERT. Source-declared changes go through checkCascade.
// For other assignments, permit only an absent row or unchanged FK values.
func (a *PostgresApplier) guardImplicitCascade(ctx context.Context, tx *sql.Tx, ch Change, changed map[string]bool, checks *pgForeignKeyChecks) error {
	t := ch.Table
	rules, ok := checks.rules[t.Name]
	if !ok {
		var err error
		rules, err = readPostgresInboundForeignKeys(ctx, tx, a.schema, a.name(t.Name))
		if err != nil {
			return err
		}
		checks.rules[t.Name] = rules
	}
	var cols []int
	var children []string
	for _, fk := range rules {
		if !fkMutatesChild(fk.rule.OnUpdate) {
			continue
		}
		var touched bool
		for i, c := range t.Columns {
			if (changed[c] && t.ForeignKeysKnown) || slices.Contains(t.LocatorColumns, c) || !slices.Contains(fk.rule.RefColumns, a.name(c)) {
				continue
			}
			touched = true
			if !slices.Contains(cols, i) {
				cols = append(cols, i)
			}
		}
		if touched {
			children = append(children, qualifiedIdent(fk.rule.Schema, fk.rule.Table))
		}
	}
	if len(cols) == 0 {
		return nil
	}
	// Also serialize the absent-row case with any concurrent key insertion.
	if !checks.lockedForProbe[t.Name] {
		if err := lockTargetTables(ctx, tx, "LOCK TABLE "+a.qualified(t.Name)+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return fmt.Errorf("锁定表 %s 核实隐式级联失败: %w", t.Name, err)
		}
		if checks.lockedForProbe == nil {
			checks.lockedForProbe = map[string]bool{}
		}
		checks.lockedForProbe[t.Name] = true
	}
	old := ch.After
	if ch.Action == "update" {
		old = ch.Before
	}
	if len(old) != len(t.Columns) || len(ch.After) != len(t.Columns) {
		return fmt.Errorf("表 %s 级联核实缺少完整行", t.Name)
	}
	indexes, err := locatorColumnIndexes(t)
	if err != nil {
		return err
	}
	var args []any
	var where, diff []string
	for _, i := range indexes {
		v, e := a.convertValue(t, i, old[i])
		if e != nil {
			return e
		}
		args = append(args, v)
		where = append(where, fmt.Sprintf("%s=$%d", quoteIdent(a.name(t.Columns[i])), len(args)))
	}
	for _, i := range cols {
		v, e := a.convertValue(t, i, ch.After[i])
		if e != nil {
			return e
		}
		args = append(args, v)
		diff = append(diff, fmt.Sprintf("%s IS DISTINCT FROM $%d", quoteIdent(a.name(t.Columns[i])), len(args)))
	}
	var hit int
	q := "SELECT 1 FROM " + a.qualified(t.Name) + " WHERE " + strings.Join(where, " AND ") + " AND (" + strings.Join(diff, " OR ") + ") LIMIT 1"
	err = tx.QueryRowContext(ctx, q, args...).Scan(&hit)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("表 %s 核实隐式级联失败: %w", t.Name, err)
	}
	return fmt.Errorf("表 %s 的目标唯一列 %v 与源值不符，写入可能对 %s 触发源事件之外的 ON UPDATE 级联，已保留检查点", t.Name, columnNamesAt(t, cols), strings.Join(children, "、"))
}
