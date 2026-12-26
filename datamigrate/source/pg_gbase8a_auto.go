package source

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// A DEFAULT dependency alone is not proof of ownership. The scoped snapshot
// includes consumers outside the selected tables and reads last_value and
// is_called without advancing the sequence.
func pg8aNextValue(t *PGTable, schema, column string) (string, error) {
	var candidate *PGSequence
	for i := range t.Sequences {
		seq := &t.Sequences[i]
		if seq.ColumnName != column {
			continue
		}
		if candidate != nil {
			return "", fmt.Errorf("列 %s 对应多个序列，无法确认续号", column)
		}
		candidate = seq
	}
	if candidate == nil {
		for _, o := range t.Unsupported {
			if o.Kind == "sequence" && o.Reason != "" {
				return "", fmt.Errorf("%s", o.Reason)
			}
		}
		return "", fmt.Errorf("未找到列 %s 的可核验序列绑定", column)
	}
	s := candidate
	switch {
	case s.Unsupported != "":
		return "", fmt.Errorf("%s", s.Unsupported)
	case s.Shared || len(s.Bindings) != 1:
		return "", fmt.Errorf("序列 %s 存在共享或未知使用者", s.Name)
	case s.Increment != 1 || s.Cycle || s.Exhausted || s.Cache != 1:
		return "", fmt.Errorf("序列 %s 非单位正步长、循环、耗尽或缓存导致下一值不确定", s.Name)
	}
	b := s.Bindings[0]
	if !b.Owned || b.Schema != schema || b.TableName != t.Info.TableName || b.ColumnName != column ||
		(b.Identity != "a" && b.Identity != "d" && !pgSimpleNextval(b.Default)) {
		return "", fmt.Errorf("无法确认列 %s 独占序列或直接使用 nextval", column)
	}
	var maxID int64
	for _, c := range t.Info.Columns {
		if c.Name != column {
			continue
		}
		switch c.DataType {
		case "int2":
			maxID = math.MaxInt16
		case "int4":
			maxID = math.MaxInt32
		case "int8":
			maxID = math.MaxInt64 - 1
		}
	}
	if maxID == 0 || s.Max < maxID || s.StartValue <= 0 || s.StartValue > maxID {
		return "", fmt.Errorf("列 %s 的序列上界或下一值与目标整数自增范围不兼容", column)
	}
	for _, idx := range t.Indexes {
		if (!idx.IsPrimary && !idx.IsUnique) || idx.Unsupported != "" || len(idx.Columns) == 0 || idx.Columns[0] != column {
			continue
		}
		p := idx.PG
		if p != nil && p.KeyCount == 1 && p.Valid && p.Immediate && p.Expressions == "" && p.Predicate == "" && !p.NonDefaultOpClass {
			return strconv.FormatInt(s.StartValue, 10), nil
		}
	}
	return "", fmt.Errorf("列 %s 缺少独立唯一键，无法安全续号", column)
}

func (r *PGGBase8aReader) GBase8aAutoValues(ctx context.Context, table, column, _ string) (low, high, next string, err error) {
	t, err := r.snapshot(ctx, table)
	if err != nil {
		return "", "", "", err
	}
	next, err = pg8aNextValue(&t.PGTable, r.schema, column)
	if err != nil {
		return "", "", "", err
	}
	q := QuotePGIdent
	var lo, hi sql.NullString
	query := "SELECT MIN(" + q(column) + ")::pg_catalog.text, MAX(" + q(column) + ")::pg_catalog.text FROM " + q(r.schema) + "." + q(table)
	if err := r.db.QueryRowContext(ctx, query).Scan(&lo, &hi); err != nil {
		return "", "", "", err
	}
	return lo.String, hi.String, next, nil
}

// A skipped maximum-ID row changes GCluster's next allocation. Check the
// other integer fields of that row with the same exact representation.
func (r *PGGBase8aReader) GBase8aAutoRow(ctx context.Context, table, id, high string, columns []ColumnInfo) ([]any, error) {
	if len(columns) == 0 {
		return nil, fmt.Errorf("未指定最大 ID 行的核对列")
	}
	q := QuotePGIdent
	projection := make([]string, len(columns))
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i, c := range columns {
		projection[i] = q(c.Name) + "::pg_catalog.text"
		dest[i] = &values[i]
	}
	query := "SELECT " + strings.Join(projection, ", ") + " FROM " + q(r.schema) + "." + q(table) + " WHERE " + q(id) + "=$1"
	if err := r.db.QueryRowContext(ctx, query, high).Scan(dest...); err != nil {
		return nil, err
	}
	for i, v := range values {
		if v == nil {
			continue
		}
		s, err := gbase8aDecimalText(v)
		if err != nil {
			return nil, fmt.Errorf("列 %s: %w", columns[i].Name, err)
		}
		values[i] = s
	}
	return values, nil
}
