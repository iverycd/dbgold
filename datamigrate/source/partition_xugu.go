package source

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"dbgold/datamigrate/sqlsyntax"
)

// Xugu assigns LIST ordinals by key value independently of creation order.
// Compare the native label and tuple, with OTHERVALUES always emitted last.
func OrderXuguListPartitions(s *PartitionSpec) {
	if s.Method != "LIST" {
		return
	}
	sort.SliceStable(s.Partitions, func(i, j int) bool {
		a, b := s.Partitions[i], s.Partitions[j]
		if a.Default != b.Default {
			return !a.Default
		}
		return a.Name < b.Name
	})
	for i := range s.Partitions {
		s.Partitions[i].Ordinal = i + 1
	}
}

func XuguTemporalPartitionValue(kind, raw string) (PartitionValue, error) {
	result := PartitionValue{Kind: "string"}
	layout := "2006-01-02"
	if kind == "datetime" {
		layout += " 15:04:05"
	}
	if kind == "datetime" && len(raw) == 10 {
		raw += " 00:00:00"
	}
	date, err := time.Parse(layout, raw)
	if err != nil || date.Year() < 1000 || date.Year() > 9999 {
		return result, fmt.Errorf("虚谷 %s 分区边界 %q 不是有效日期", kind, raw)
	}
	if kind == "datetime" {
		layout += ".999999999"
	}
	result.Text = date.Format(layout)
	return result, nil
}

func readXuguPartitionMetadata(ctx context.Context, db *sql.DB, schema, table string) (*PartitionSpec, error) {
	var id int64
	var method, n, auto, subMethod, subN sql.NullInt64
	var keys, subKeys sql.NullString
	err := db.QueryRowContext(ctx, `SELECT t.table_id,t.parti_type,t.parti_num,t.parti_key,t.auto_parti_type,t.subparti_type,t.subparti_num,t.subparti_key
		FROM all_tables t JOIN all_schemas s ON s.db_id=t.db_id AND s.schema_id=t.schema_id
		WHERE t.db_id=CURRENT_DB_ID AND s.schema_name=? AND t.table_name=?`, schema, table).Scan(&id, &method, &n, &keys, &auto, &subMethod, &subN, &subKeys)
	if err != nil {
		return nil, fmt.Errorf("读取虚谷表 %s 的分区目录: %w", table, err)
	}
	if method.Int64 == 0 {
		if n.Int64 != 0 || auto.Int64 != 0 || subMethod.Int64 != 0 || keys.String != "" {
			return nil, fmt.Errorf("虚谷普通表目录与分区信息不一致")
		}
		return nil, nil
	}
	if auto.Int64 != 0 {
		return nil, fmt.Errorf("目标表含自动拓展分区，源 MySQL 拓扑不能与之等价")
	}
	root, err := readXuguPartitionLevel(ctx, db, schema, id, method.Int64, n.Int64, keys.String, false)
	if err != nil {
		return nil, err
	}
	if subMethod.Int64 == 0 {
		if subN.Int64 != 0 || subKeys.String != "" {
			return nil, fmt.Errorf("虚谷子分区目录不一致")
		}
		return root, nil
	}
	if method.Int64 == 3 || subMethod.Int64 != 3 || subN.Int64 != 1 {
		return nil, fmt.Errorf("目标二级分区不是可核验的单桶 HASH 模板")
	}
	template, err := readXuguPartitionLevel(ctx, db, schema, id, subMethod.Int64, subN.Int64, subKeys.String, true)
	if err != nil {
		return nil, err
	}
	for i := range root.Partitions {
		parent := &root.Partitions[i]
		parent.Subpartition = ClonePartitionSpec(template)
		child := &parent.Subpartition.Partitions[0]
		child.XuguTemplateName, child.Name = child.Name, parent.Name
	}
	return root, nil
}

func readXuguPartitionLevel(ctx context.Context, db *sql.DB, schema string, id, kind, n int64, keys string, sub bool) (*PartitionSpec, error) {
	method := map[int64]string{1: "RANGE", 2: "LIST", 3: "HASH"}[kind]
	if method == "" || n < 1 {
		return nil, fmt.Errorf("虚谷分区目录方法 %d 或分区数 %d 无效", kind, n)
	}
	spec := &PartitionSpec{Method: method, RowMovement: "enabled"}
	if method == "HASH" {
		spec.Algorithm = "xugu-native-hash"
	}
	keyNames, err := catalogSplit(keys)
	if err != nil {
		return nil, err
	}
	for _, k := range keyNames {
		t, err := sqlsyntax.Lex(k)
		if err != nil || len(t) != 1 || (t[0].Kind != 'i' && t[0].Kind != 'q') {
			return nil, fmt.Errorf("虚谷分区键 %q 不是已核验的列", k)
		}
		name := t[0].Text
		if t[0].Kind == 'q' {
			name = t[0].Value
		}
		spec.Keys = append(spec.Keys, PartitionKey{Column: name})
	}
	query := `SELECT parti_no,parti_name,parti_val FROM all_partis WHERE db_id=CURRENT_DB_ID AND table_id=? ORDER BY parti_no`
	if sub {
		query = `SELECT subparti_no,subparti_name,subparti_val FROM all_subpartis WHERE db_id=CURRENT_DB_ID AND table_id=? ORDER BY subparti_no`
	}
	rows, err := db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	lastNo := int64(-1)
	for rows.Next() {
		var no int64
		var name string
		var raw sql.NullString
		if err := rows.Scan(&no, &name, &raw); err != nil {
			return nil, err
		}
		if no <= lastNo || name == "" || seen[name] {
			return nil, fmt.Errorf("虚谷分区号或名称重复/无效")
		}
		lastNo, seen[name] = no, true
		p := Partition{Name: name, Schema: schema, Ordinal: len(spec.Partitions) + 1}
		value := strings.TrimSpace(raw.String)
		if (strings.EqualFold(value, "MAXVALUES") || strings.EqualFold(value, "MAXVALUE")) && method == "RANGE" {
			for range spec.Keys {
				p.Upper = append(p.Upper, PartitionValue{Kind: "maxvalue"})
			}
		} else if strings.EqualFold(value, "OTHERVALUES") && method == "LIST" {
			p.Default = true
		} else if method != "HASH" {
			tuple, err := catalogPartitionTuple(value)
			if err != nil {
				return nil, err
			}
			if len(tuple) != len(spec.Keys) {
				return nil, fmt.Errorf("虚谷分区 %s 的边界宽度与分区键不符", name)
			}
			for j, v := range tuple {
				if v.Kind == "number" {
					continue
				}
				if v.Kind != "string" && v.Kind != "date" && v.Kind != "timestamp" {
					return nil, fmt.Errorf("未识别的虚谷分区边界 %q", v.Text)
				}
				kind := "date"
				if len(v.Text) > 10 {
					kind = "datetime"
				}
				tuple[j], err = XuguTemporalPartitionValue(kind, v.Text)
				if err != nil {
					return nil, err
				}
			}
			if method == "LIST" {
				p.Values = [][]PartitionValue{tuple}
			} else {
				p.Upper = tuple
			}
		}
		spec.Partitions = append(spec.Partitions, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if int64(len(spec.Partitions)) != n {
		return nil, fmt.Errorf("虚谷目录分区数为 %d，实际读取 %d", n, len(spec.Partitions))
	}
	catalogFinalizePartitionBounds(spec)
	OrderXuguListPartitions(spec)
	return spec, nil
}
