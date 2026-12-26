package cdc

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Never combine keyed upserts. PostgreSQL rejects a single ON CONFLICT
// statement that updates the same row twice, even though two statements work.
// A plain INSERT is eligible only after the transaction's locked metadata
// checks, with no target defaults, extra columns, identity, or known keys.
func canBatchPostgresInsert(t *TableInfo, target *targetTableMetadata) bool {
	if target == nil || len(t.Columns) == 0 || len(t.Columns) > 32 ||
		len(t.Columns) != len(t.ColumnTypes) || len(t.Columns) != len(target.Columns) ||
		t.LocatorStrategy != LocatorFullRow || len(t.PrimaryKey) > 0 || len(t.UniqueIndexes) > 0 ||
		len(t.AutoIncrement) > 0 || !t.ForeignKeysKnown || len(t.InboundForeignKeys) > 0 || len(target.UniqueSets) > 0 {
		return false
	}
	for i, kind := range t.ColumnTypes {
		switch strings.ToUpper(kind) {
		case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "BIGINT", "VARCHAR", "CHAR":
		default:
			return false
		}
		column := target.Columns[i]
		if column.DefaultValue.Valid || column.Identity != "NO" {
			return false
		}
		switch column.DataType {
		case "smallint", "integer", "bigint", "character", "character varying":
		default:
			return false
		}
	}
	return true
}

// Only consume a consecutive, bounded prefix from the current transaction.
// Stop before a large value so that the regular per-row path handles it.
func postgresInsertPrefix(changes []Change) int {
	n, bytes := 0, 0
	for _, ch := range changes {
		if n >= 32 || ch.Table != changes[0].Table || ch.Action != "insert" || len(ch.Before) > 0 || len(ch.After) != len(ch.Table.Columns) {
			break
		}
		for _, v := range ch.After {
			switch v := v.(type) {
			case nil, int, int8, int16, int32, int64, uint8, uint16, uint32, uint64:
				bytes += 8
			case string:
				if len(v) > 1024 {
					return n
				}
				bytes += len(v)
			case []byte:
				if len(v) > 1024 {
					return n
				}
				bytes += len(v)
			default:
				return n
			}
		}
		if bytes > 16<<10 {
			break
		}
		n++
	}
	return n
}

func (a *PostgresApplier) insertBatch(ctx context.Context, exec checkpointExecutor, changes []Change) error {
	t := changes[0].Table
	var q strings.Builder
	q.WriteString("INSERT INTO " + a.qualified(t.Name) + " (")
	for i, name := range t.Columns {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteString(quoteIdent(a.name(name)))
	}
	q.WriteString(") VALUES ")
	args := make([]any, 0, len(changes)*len(t.Columns))
	for i, ch := range changes {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteByte('(')
		for j, v := range ch.After {
			value, err := a.convertValue(t, j, v)
			if err != nil {
				return fmt.Errorf("批内第 %d 行: %w", i+1, err)
			}
			args = append(args, value)
			if j > 0 {
				q.WriteByte(',')
			}
			q.WriteByte('$')
			q.WriteString(strconv.Itoa(len(args)))
		}
		q.WriteByte(')')
	}
	result, err := exec.ExecContext(ctx, q.String(), args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != int64(len(changes)) {
		return fmt.Errorf("批量新增应影响 %d 行，实际影响 %d 行", len(changes), count)
	}
	return nil
}
