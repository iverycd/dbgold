package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// In GaussDB A compatibility mode the empty string is SQL NULL. A single
// space cannot be a real MySQL log file, GTID set, or digest. Keep the
// sentinel local to the checkpoint codec, never to business column values.
func (a *PostgresApplier) checkpointText(value string) string {
	if a.cfg.TargetDBType == "gaussdb" && value == "" {
		return " "
	}
	return value
}
func (a *PostgresApplier) checkpointValue(value string) string {
	if a.cfg.TargetDBType == "gaussdb" && value == " " {
		return ""
	}
	return value
}
func (a *PostgresApplier) decodePosition(p *Position) {
	p.File = a.checkpointValue(p.File)
	p.GTID = a.checkpointValue(p.GTID)
}
func (a *PostgresApplier) checkpointDDL(sql string) string {
	if a.cfg.TargetDBType == "gaussdb" {
		return strings.ReplaceAll(sql, "DEFAULT ''", "DEFAULT ' '")
	}
	return sql
}

// GaussDB 505 has no ON CONFLICT (locator). ON DUPLICATE KEY may update
// an unrelated row on a *different* unique index. Constrain the update to the
// frozen locator and let INSERT surface any other uniqueness conflict.
func (a *PostgresApplier) gaussUpsert(ctx context.Context, tx checkpointExecutor, t *TableInfo, sqlText string, cols []string, values []any, indexes []int) error {
	isKey := make([]bool, len(cols))
	var where, sets []string
	var args []any
	for _, idx := range indexes {
		isKey[idx] = true
	}
	for idx, name := range cols {
		if !isKey[idx] {
			args = append(args, values[idx])
			sets = append(sets, fmt.Sprintf("%s=$%d", name, len(args)))
		}
	}
	for _, idx := range indexes {
		args = append(args, values[idx])
		where = append(where, fmt.Sprintf("%s=$%d", cols[idx], len(args)))
	}
	if len(sets) == 0 {
		sets = []string{cols[indexes[0]] + "=" + cols[indexes[0]]}
	}
	result, err := tx.ExecContext(ctx, "UPDATE "+a.qualified(t.Name)+" SET "+strings.Join(sets, ",")+" WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	if n != 0 {
		return requireOneFullRow(t, "upsert", values, damengRowsAffected(n))
	}
	result, err = tx.ExecContext(ctx, sqlText, values...)
	if err != nil {
		return err
	}
	return requireOneFullRow(t, "insert", values, result)
}

func (a *PostgresApplier) saveGaussBootstrap(ctx context.Context, r BootstrapRecord) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, "SELECT bootstrap_state FROM "+a.checkpointTable()+" WHERE job_id=$1 FOR UPDATE", a.jobID).Scan(&state)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err = a.writeBootstrapRecord(ctx, tx, r, err == sql.ErrNoRows); err != nil {
		return err
	}
	return tx.Commit()
}
