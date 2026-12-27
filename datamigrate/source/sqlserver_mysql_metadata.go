package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const sqlServerMySQLColumns = `SELECT c.object_id,c.name,ty.name,
 CASE WHEN ty.name IN ('nchar','nvarchar') AND c.max_length>0 THEN c.max_length/2 ELSE c.max_length END,
 c.max_length,c.precision,c.scale,c.is_nullable,c.column_id,dc.definition,c.is_computed,ty.is_user_defined,c.is_identity,
 CONVERT(varchar(100),ic.seed_value),CONVERT(varchar(100),ic.increment_value),CONVERT(varchar(100),ic.last_value)
 FROM sys.columns c JOIN sys.types ty ON c.user_type_id=ty.user_type_id
 LEFT JOIN sys.default_constraints dc ON dc.object_id=c.default_object_id
 LEFT JOIN sys.identity_columns ic ON ic.object_id=c.object_id AND ic.column_id=c.column_id
 WHERE c.object_id IN (@scope) ORDER BY c.object_id,c.column_id`

func sqlServerMySQLIdentity(seed, increment, last sql.NullString) *IdentityInfo {
	start, err1 := strconv.ParseInt(seed.String, 10, 64)
	step, err2 := strconv.ParseInt(increment.String, 10, 64)
	if err1 != nil || err2 != nil {
		return nil
	}
	id := &IdentityInfo{Seed: start, Increment: step}
	if last.Valid {
		n, err := strconv.ParseInt(last.String, 10, 64)
		if err != nil {
			return nil
		}
		id.Last = &n
	}
	return id
}

func cloneSQLServerMySQLIdentity(id *IdentityInfo) *IdentityInfo {
	if id == nil {
		return nil
	}
	out := *id
	if id.Last != nil {
		last := *id.Last
		out.Last = &last
	}
	return &out
}

// Callers hold the catalog mutex. Narrowing a scope retains columns already
// read for partition planning and does not revisit excluded tables.
func (s *sqlServerMySQLScope) loadColumns(ctx context.Context, db *sql.DB) error {
	if len(s.ids) == 0 || s.columnsRead {
		return ctx.Err()
	}
	infos := make(map[int64]*TableDDLInfo, len(s.ids))
	for _, id := range s.ids {
		infos[id] = &TableDDLInfo{TableName: s.byID[id].name}
	}
	err := querySQLServerBatches(ctx, db, sqlServerMySQLColumns, s.ids, func(rows *sql.Rows) error {
		var id int64
		var c ColumnInfo
		var def, seed, step, last sql.NullString
		var computed, userDefined, identity bool
		if err := rows.Scan(&id, &c.Name, &c.DataType, &c.Length, &c.DataLength, &c.Precision, &c.Scale,
			&c.IsNullable, &c.Ordinal, &def, &computed, &userDefined, &identity, &seed, &step, &last); err != nil {
			return err
		}
		if def.Valid {
			c.Default = &def.String
		}
		if computed {
			c.Generated = "computed"
		}
		if userDefined {
			c.TypeKind = "user_defined"
		}
		if identity {
			c.Extra = "auto_increment"
			c.IdentityInfo = sqlServerMySQLIdentity(seed, step, last)
		}
		c.DateTimePrecision = c.Scale
		info := infos[id]
		if info == nil {
			return fmt.Errorf("SQL Server 返回了迁移范围外的列元数据")
		}
		info.Columns = append(info.Columns, c)
		return nil
	})
	if err == nil {
		for id, info := range infos {
			s.byID[id].info = info
		}
		s.columnsRead = true
	}
	return err
}

func (r *SQLServerMySQLReader) GetTableDDLInfo(ctx context.Context, name string) (*TableDDLInfo, error) {
	s, err := r.catalog(ctx, name)
	if err != nil {
		return nil, err
	}
	t := s.tables[name]
	if t == nil {
		return nil, fmt.Errorf("SQL Server 表 %s 不在本次迁移范围", name)
	}
	if t.err != nil {
		return nil, t.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadColumns(ctx, r.db); err != nil {
		return nil, err
	}
	if len(t.info.Columns) == 0 {
		return nil, fmt.Errorf("SQL Server 表 %s 不存在或无权读取列元数据", t.qualified())
	}
	info := *t.info
	info.Columns = slices.Clone(t.info.Columns)
	for i := range info.Columns {
		c := &info.Columns[i]
		c.IdentityInfo = cloneSQLServerMySQLIdentity(c.IdentityInfo)
		if c.Default != nil {
			def := *c.Default
			c.Default = &def
		}
	}
	return &info, nil
}

func (r *SQLServerMySQLReader) GetSequences(ctx context.Context) ([]SequenceInfo, error) {
	s, err := r.catalog(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadColumns(ctx, r.db); err != nil {
		return nil, err
	}
	var out []SequenceInfo
	for _, id := range s.ids {
		t := s.byID[id]
		for _, c := range t.info.Columns {
			if c.Extra != "auto_increment" {
				continue
			}
			seq := SequenceInfo{TableName: t.name, ColumnName: c.Name, IdentityInfo: cloneSQLServerMySQLIdentity(c.IdentityInfo)}
			if c.IdentityInfo == nil {
				seq.Unsupported = "无法读取 SQL Server IDENTITY 状态或其值超出 BIGINT 范围"
			} else {
				seq.StartValue = c.IdentityInfo.Seed
			}
			out = append(out, seq)
		}
	}
	return out, nil
}

const sqlServerMySQLIndexes = `SELECT i.object_id,i.name,i.is_primary_key,i.is_unique,i.type,i.has_filter,i.is_disabled,i.is_hypothetical,i.ignore_dup_key,
 c.name,ic.key_ordinal,ic.is_included_column,ic.is_descending_key,
 CASE WHEN ip.function_id IS NULL THEN 'global' WHEN ip.function_id=bp.function_id THEN 'local' ELSE 'unaligned' END,i.filter_definition
 FROM sys.indexes i
 LEFT JOIN sys.index_columns ic ON ic.object_id=i.object_id AND ic.index_id=i.index_id
 LEFT JOIN sys.columns c ON c.object_id=ic.object_id AND c.column_id=ic.column_id
 LEFT JOIN sys.partition_schemes ip ON ip.data_space_id=i.data_space_id
 LEFT JOIN sys.indexes b ON b.object_id=i.object_id AND b.index_id IN (0,1)
 LEFT JOIN sys.partition_schemes bp ON bp.data_space_id=b.data_space_id
 WHERE i.object_id IN (@scope) AND i.type>0
 ORDER BY i.object_id,i.index_id,ic.key_ordinal,ic.index_column_id`

func (r *SQLServerMySQLReader) readIndexes(ctx context.Context, table string, primaryOnly *bool) ([]IndexInfo, error) {
	var names []string
	if table != "" {
		names = []string{table}
	}
	s, err := r.catalog(ctx, names...)
	if err != nil {
		return nil, err
	}
	if table != "" {
		t := s.tables[table]
		if t == nil {
			return nil, fmt.Errorf("SQL Server 表 %s 不在本次迁移范围", table)
		}
		if t.err != nil {
			return nil, t.err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.indexes == nil {
		indexes := []IndexInfo{}
		err := querySQLServerBatches(ctx, r.db, sqlServerMySQLIndexes, s.ids, func(rows *sql.Rows) error {
			var id int64
			var name, locality string
			var primary, unique, filter, disabled, hypothetical, ignoreDuplicate bool
			var kind int
			var col, predicate sql.NullString
			var ordinal sql.NullInt64
			var included, descending sql.NullBool
			if err := rows.Scan(&id, &name, &primary, &unique, &kind, &filter, &disabled, &hypothetical, &ignoreDuplicate,
				&col, &ordinal, &included, &descending, &locality, &predicate); err != nil {
				return err
			}
			t := s.byID[id]
			if t == nil {
				return fmt.Errorf("SQL Server 返回了迁移范围外的索引")
			}
			if len(indexes) == 0 || indexes[len(indexes)-1].IndexName != name || indexes[len(indexes)-1].TableName != t.name {
				indexes = append(indexes, IndexInfo{TableName: t.name, IndexName: name, IsPrimary: primary, IsUnique: unique, Locality: locality})
			}
			idx := &indexes[len(indexes)-1]
			switch {
			case disabled || hypothetical:
				idx.Unsupported = "禁用或假设索引无法等价迁移"
			case filter:
				idx.Unsupported = "SQL Server 过滤索引无法由普通 MySQL 索引等价表示"
				if predicate.Valid {
					idx.Definition = "WHERE " + predicate.String
				}
			case ignoreDuplicate:
				idx.Unsupported = "MySQL 无法保留 SQL Server IGNORE_DUP_KEY 的写入语义"
			case kind != 1 && kind != 2:
				idx.Unsupported = "SQL Server 特殊索引不是普通 B-tree 索引"
			case locality == "unaligned":
				idx.Unsupported = "分区索引未与源表对齐"
			case !col.Valid || !ordinal.Valid:
				idx.Unsupported = "索引列元数据不完整"
			}
			if included.Bool && col.Valid {
				idx.SQLServerIncludedColumns = append(idx.SQLServerIncludedColumns, col.String)
			} else if ordinal.Int64 > 0 && col.Valid {
				if ordinal.Int64 != int64(len(idx.Columns)+1) {
					idx.Unsupported = "索引键列顺序不完整"
				}
				idx.Columns = append(idx.Columns, col.String)
				idx.Descending = append(idx.Descending, descending.Bool)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		for i := range indexes {
			if len(indexes[i].Columns) == 0 && indexes[i].Unsupported == "" {
				indexes[i].Unsupported = "未找到可迁移的索引键列"
			}
		}
		s.indexes = indexes
	}
	var out []IndexInfo
	for _, idx := range s.indexes {
		if table != "" && idx.TableName != table || primaryOnly != nil && idx.IsPrimary != *primaryOnly {
			continue
		}
		idx.Columns = slices.Clone(idx.Columns)
		idx.Descending = slices.Clone(idx.Descending)
		idx.SQLServerIncludedColumns = slices.Clone(idx.SQLServerIncludedColumns)
		out = append(out, idx)
	}
	return out, nil
}

func (r *SQLServerMySQLReader) GetPrimaryKeys(ctx context.Context) ([]IndexInfo, error) {
	primary := true
	return r.readIndexes(ctx, "", &primary)
}

func (r *SQLServerMySQLReader) GetIndexes(ctx context.Context) ([]IndexInfo, error) {
	primary := false
	return r.readIndexes(ctx, "", &primary)
}

func (r *SQLServerMySQLReader) GetPrimaryKey(ctx context.Context, name string) ([]string, error) {
	primary := true
	idx, err := r.readIndexes(ctx, name, &primary)
	if err != nil || len(idx) == 0 {
		return nil, err
	}
	return idx[0].Columns, nil
}

func (r *SQLServerMySQLReader) PartitionIndexes(ctx context.Context, name string) ([]IndexInfo, error) {
	return r.readIndexes(ctx, name, nil)
}

const sqlServerMySQLForeignKeys = `SELECT f.object_id,p.name,f.name,pc.name,rs.name,r.name,rc.name,
 f.delete_referential_action_desc,f.update_referential_action_desc,f.is_disabled,f.is_not_trusted,f.is_not_for_replication,fc.constraint_column_id
 FROM sys.foreign_keys f JOIN sys.foreign_key_columns fc ON f.object_id=fc.constraint_object_id
 JOIN sys.tables p ON p.object_id=f.parent_object_id JOIN sys.tables r ON r.object_id=f.referenced_object_id
 JOIN sys.schemas rs ON rs.schema_id=r.schema_id
 JOIN sys.columns pc ON pc.object_id=p.object_id AND pc.column_id=fc.parent_column_id
 JOIN sys.columns rc ON rc.object_id=r.object_id AND rc.column_id=fc.referenced_column_id
 WHERE (f.parent_object_id IN (@scope) OR f.referenced_object_id IN (@scope))`

func (r *SQLServerMySQLReader) GetForeignKeys(ctx context.Context) ([]FKInfo, error) {
	s, err := r.catalog(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fks == nil {
		fks := []FKInfo{}
		positions := map[int64]int{}
		err := querySQLServerBatches(ctx, r.db, sqlServerMySQLForeignKeys+r.schemaFilter("p.schema_id")+` ORDER BY f.object_id,fc.constraint_column_id`, s.ids, func(rows *sql.Rows) error {
			var id int64
			var fk FKInfo
			var col, refCol string
			var disabled, untrusted, notForReplication bool
			var ordinal int
			if err := rows.Scan(&id, &fk.TableName, &fk.ConstraintName, &col, &fk.RefSchema, &fk.RefTable, &refCol,
				&fk.OnDelete, &fk.OnUpdate, &disabled, &untrusted, &notForReplication, &ordinal); err != nil {
				return err
			}
			pos, found := positions[id]
			if !found {
				fk.OnDelete = strings.ReplaceAll(fk.OnDelete, "_", " ")
				fk.OnUpdate = strings.ReplaceAll(fk.OnUpdate, "_", " ")
				if r.schema != "" && fk.RefSchema != r.schema {
					fk.Unsupported = fmt.Sprintf("跨 Schema 外键引用 %s.%s，需要人工适配", fk.RefSchema, fk.RefTable)
				} else if disabled || untrusted {
					fk.Unsupported = "禁用或未受信任的 SQL Server 外键无法等价迁移"
				} else if notForReplication {
					fk.Unsupported = "MySQL 无法保留 SQL Server 外键 NOT FOR REPLICATION 的语义"
				} else if fk.OnDelete == "SET DEFAULT" || fk.OnUpdate == "SET DEFAULT" {
					fk.Unsupported = "MySQL 不支持 SQL Server 外键 SET DEFAULT 动作"
				}
				pos = len(fks)
				positions[id] = pos
				fks = append(fks, fk)
			}
			// A relationship spanning batches is returned for both endpoints.
			if ordinal <= len(fks[pos].Columns) {
				return nil
			}
			if ordinal != len(fks[pos].Columns)+1 {
				fks[pos].Unsupported = "外键列元数据不完整"
			}
			fks[pos].Columns = append(fks[pos].Columns, col)
			fks[pos].RefColumns = append(fks[pos].RefColumns, refCol)
			return nil
		}, r.schemaArgs()...)
		if err != nil {
			return nil, err
		}
		s.fks = fks
	}
	out := slices.Clone(s.fks)
	for i := range out {
		out[i].Columns = slices.Clone(out[i].Columns)
		out[i].RefColumns = slices.Clone(out[i].RefColumns)
	}
	return out, nil
}

func (r *SQLServerMySQLReader) GetComments(ctx context.Context) ([]CommentInfo, error) {
	s, err := r.catalog(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.comments == nil {
		const query = `SELECT ep.major_id,COALESCE(c.name,''),CONVERT(nvarchar(max),ep.value)
 FROM sys.extended_properties ep LEFT JOIN sys.columns c ON c.object_id=ep.major_id AND c.column_id=ep.minor_id
 WHERE ep.major_id IN (@scope) AND ep.class=1 AND ep.name='MS_Description' AND (ep.minor_id=0 OR c.column_id IS NOT NULL)
 ORDER BY ep.major_id,ep.minor_id`
		comments := []CommentInfo{}
		err := querySQLServerBatches(ctx, r.db, query, s.ids, func(rows *sql.Rows) error {
			var id int64
			var col string
			var text sql.NullString
			if err := rows.Scan(&id, &col, &text); err != nil {
				return err
			}
			if t := s.byID[id]; t != nil && text.Valid {
				comments = append(comments, CommentInfo{TableName: t.name, ColumnName: col, Comment: text.String})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.comments = comments
	}
	return slices.Clone(s.comments), nil
}

// SQLServerMySQLChecks preserves the original predicate for the migration
// report. Never send T-SQL expressions to the target as executable DDL.
func (r *SQLServerMySQLReader) SQLServerMySQLChecks(ctx context.Context) ([]CheckConstraintInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := r.scope
	if s == nil {
		return nil, fmt.Errorf("读取 SQL Server CHECK 约束前未确定迁移表范围")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checks == nil {
		const query = `SELECT cc.parent_object_id,cc.name,cc.definition,cc.is_disabled,cc.is_not_trusted
 FROM sys.check_constraints cc WHERE cc.parent_object_id IN (@scope)
 ORDER BY cc.parent_object_id,cc.name`
		checks := []CheckConstraintInfo{}
		err := querySQLServerBatches(ctx, r.db, query, s.ids, func(rows *sql.Rows) error {
			var id int64
			var check CheckConstraintInfo
			var def sql.NullString
			var disabled, untrusted bool
			if err := rows.Scan(&id, &check.Name, &def, &disabled, &untrusted); err != nil {
				return err
			}
			t := s.byID[id]
			if t == nil {
				return fmt.Errorf("SQL Server 返回了迁移范围外的 CHECK 约束")
			}
			check.TableName, check.Definition = t.name, def.String
			switch {
			case strings.TrimSpace(def.String) == "":
				check.Unsupported = "SQL Server CHECK 表达式不可读取"
			case disabled || untrusted:
				check.Unsupported = "禁用或未受信任的 SQL Server CHECK 约束需要手工适配"
			default:
				check.Unsupported = "SQL Server CHECK 表达式需要手工适配"
			}
			checks = append(checks, check)
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.checks = checks
	}
	return slices.Clone(s.checks), nil
}

func (r *SQLServerMySQLReader) GetTriggerCount(ctx context.Context) (int, error) {
	s, err := r.catalog(ctx)
	if err != nil {
		return 0, err
	}
	const query = `SELECT COUNT(*) FROM sys.triggers WHERE is_ms_shipped=0 AND parent_class=1 AND parent_id IN (@scope)`
	var n int
	err = querySQLServerBatches(ctx, r.db, query, s.ids, func(rows *sql.Rows) error {
		var count int
		if err := rows.Scan(&count); err != nil {
			return err
		}
		n += count
		return nil
	})
	return n, err
}
