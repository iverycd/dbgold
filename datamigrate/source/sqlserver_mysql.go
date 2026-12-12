package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"dbgold/datamigrate/validation"
)

// SQLServerMySQLReader binds unqualified source names to one physical table
// per migration. The wrapper is local to this pair and never owns a second DB.
type SQLServerMySQLReader struct {
	*SQLServerReader
	scope *sqlServerMySQLScope
}

func WrapSQLServerForMySQL(r *SQLServerReader) *SQLServerMySQLReader {
	return &SQLServerMySQLReader{SQLServerReader: r}
}

type sqlServerMySQLTable struct {
	name, schema string
	id           int64
	ordinary     bool
	err          error
	info         *TableDDLInfo
}

func (t *sqlServerMySQLTable) qualified() string {
	return quoteMSSQL(t.schema) + "." + quoteMSSQL(t.name)
}

// Preparation and scope narrowing happen before parallel copies. Metadata
// reads can be concurrent during DDL preparation. Only successful batches are
// published, and callers receive copies they can rename for the target.
type sqlServerMySQLScope struct {
	mu          sync.Mutex
	tables      map[string]*sqlServerMySQLTable
	ids         []int64
	byID        map[int64]*sqlServerMySQLTable
	columnsRead bool
	indexes     []IndexInfo
	fks         []FKInfo
	comments    []CommentInfo
	checks      []CheckConstraintInfo
}

const sqlServerMySQLBatchSize = 200

// Each query uses one result set and releases it before the next batch. Reuse
// the same bound parameter list for the two endpoints of a foreign key.
func querySQLServerMySQLBatches[T string | int64](ctx context.Context, db *sql.DB, query string, keys []T, visit func(*sql.Rows) error) error {
	for batch := range slices.Chunk(keys, sqlServerMySQLBatchSize) {
		args := make([]any, len(batch))
		params := make([]string, len(batch))
		for i, key := range batch {
			args[i] = key
			params[i] = "@p" + strconv.Itoa(i+1)
		}
		rows, err := db.QueryContext(ctx, strings.ReplaceAll(query, "@scope", strings.Join(params, ",")), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			if err = visit(rows); err != nil {
				break
			}
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func distinctSQLServerNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func (r *SQLServerMySQLReader) ListTables(ctx context.Context) ([]string, error) {
	names, err := r.SQLServerReader.ListTables(ctx)
	return distinctSQLServerNames(names), err
}

func (r *SQLServerMySQLReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	var out []string
	err := querySQLServerMySQLBatches(ctx, r.db,
		"SELECT t.name FROM sys.tables t WHERE t.type='U' AND t.name IN (@scope) ORDER BY t.name",
		distinctSQLServerNames(names), func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			out = append(out, name)
			return nil
		})
	return distinctSQLServerNames(out), err
}

const sqlServerMySQLScopeQuery = `SELECT t.name,s.name,t.object_id,
 CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i
 JOIN sys.partition_schemes ps ON ps.data_space_id=i.data_space_id
 WHERE i.object_id=t.object_id AND i.index_id IN (0,1)) THEN 1 ELSE 0 END
 FROM sys.tables t JOIN sys.schemas s ON s.schema_id=t.schema_id
 WHERE t.type='U' AND t.name IN (@scope) ORDER BY t.name,s.name`

func (r *SQLServerMySQLReader) PrepareSQLServerMySQLScope(ctx context.Context, tables []string) error {
	r.scope = nil
	s, err := r.loadScope(ctx, tables)
	if err == nil {
		r.scope = s
	}
	return err
}

func (r *SQLServerMySQLReader) loadScope(ctx context.Context, names []string) (*sqlServerMySQLScope, error) {
	names = distinctSQLServerNames(names)
	s := &sqlServerMySQLScope{tables: make(map[string]*sqlServerMySQLTable, len(names)), byID: make(map[int64]*sqlServerMySQLTable, len(names))}
	for _, name := range names {
		s.tables[name] = &sqlServerMySQLTable{name: name}
	}
	err := querySQLServerMySQLBatches(ctx, r.db, sqlServerMySQLScopeQuery, names, func(rows *sql.Rows) error {
		var name, schema string
		var id int64
		var partitioned bool
		if err := rows.Scan(&name, &schema, &id, &partitioned); err != nil {
			return err
		}
		// The database's collation can also return spellings outside the
		// exact selection. Never bind those rows to a different name.
		if t := s.tables[name]; t != nil {
			if t.schema != "" && t.id != id {
				t.err = fmt.Errorf("SQL Server 表 %s 的 schema 身份不唯一", name)
			}
			t.schema, t.id, t.ordinary = schema, id, !partitioned
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		t := s.tables[name]
		if t.schema == "" {
			t.err = fmt.Errorf("SQL Server 表 %s 不存在或无法读取目录", name)
		}
		if t.err == nil {
			s.ids = append(s.ids, t.id)
			s.byID[t.id] = t
		}
	}
	return s, nil
}

// RestrictSQLServerMySQLScope drops blocked tables while retaining frozen
// columns and any inbound references still needed for partition checks.
func (r *SQLServerMySQLReader) RestrictSQLServerMySQLScope(tables []string) {
	s := r.scope
	if s == nil {
		return
	}
	keep := make(map[string]bool, len(tables))
	for _, name := range tables {
		keep[name] = true
	}
	for name, t := range s.tables {
		if !keep[name] {
			delete(s.byID, t.id)
			delete(s.tables, name)
		}
	}
	s.ids = slices.DeleteFunc(s.ids, func(id int64) bool { return s.byID[id] == nil })
	s.indexes = slices.DeleteFunc(s.indexes, func(i IndexInfo) bool { return !keep[i.TableName] })
	s.fks = slices.DeleteFunc(s.fks, func(f FKInfo) bool { return !keep[f.TableName] && !keep[f.RefTable] })
	s.comments = slices.DeleteFunc(s.comments, func(c CommentInfo) bool { return !keep[c.TableName] })
	s.checks = slices.DeleteFunc(s.checks, func(c CheckConstraintInfo) bool { return !keep[c.TableName] })
}

// Standalone repair and metadata calls may happen without migration preflight.
// Never let a one-table lookup permanently replace the job's inventory.
func (r *SQLServerMySQLReader) catalog(ctx context.Context, names ...string) (*sqlServerMySQLScope, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.scope != nil {
		return r.scope, nil
	}
	if names == nil {
		all, err := r.ListTables(ctx)
		if err != nil {
			return nil, err
		}
		names = all
	}
	return r.loadScope(ctx, names)
}

func (r *SQLServerMySQLReader) table(ctx context.Context, name string) (*sqlServerMySQLTable, error) {
	s, err := r.catalog(ctx, name)
	if err != nil {
		return nil, err
	}
	t := s.tables[name]
	if t == nil {
		return nil, fmt.Errorf("SQL Server 表 %s 不在本次迁移范围", name)
	}
	return t, t.err
}

func (r *SQLServerMySQLReader) NonPartitionedTables(ctx context.Context, names []string) (map[string]bool, error) {
	out := make(map[string]bool, len(names))
	if len(names) == 0 {
		return out, nil
	}
	s, err := r.catalog(ctx, names...)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if t := s.tables[name]; t != nil && t.err == nil && t.ordinary {
			out[name] = true
		}
	}
	return out, nil
}

func (r *SQLServerMySQLReader) PartitionMetadata(ctx context.Context, name string) (*PartitionSpec, error) {
	t, err := r.table(ctx, name)
	if err != nil || t.ordinary {
		return nil, err
	}
	// Real partitions are re-read for drift detection before copying.
	spec, err := sqlServerPartitionMetadataByID(ctx, r.db, t.schema, t.id)
	if err == nil && (spec == nil || len(spec.Partitions) == 0) {
		return nil, fmt.Errorf("SQL Server 表 %s 的对象身份或分区定义已变化", t.qualified())
	}
	return spec, err
}

func (r *SQLServerMySQLReader) CountRows(ctx context.Context, name string) (int64, error) {
	t, err := r.table(ctx, name)
	if err != nil {
		return 0, err
	}
	var n int64
	err = r.db.QueryRowContext(ctx, "SELECT COUNT_BIG(*) FROM "+t.qualified()).Scan(&n)
	return n, err
}

// Keep one cursor open even for keyless tables. Do not modify text, binary
// payloads, or driver time values before the MySQL-specific conversion.
func (r *SQLServerMySQLReader) StreamSQLServerMySQLRows(ctx context.Context, name string, batch int, consume func([]string, []string, [][]any) error) error {
	t, err := r.table(ctx, name)
	if err != nil {
		return err
	}
	if batch <= 0 || consume == nil {
		return fmt.Errorf("SQL Server 流式读取需要正数批次大小和回调")
	}
	// An explicit projection also includes SQL Server hidden period columns,
	// which SELECT * would silently omit. The scope is frozen before copying.
	projection := "*"
	if t.info != nil && len(t.info.Columns) > 0 {
		cols := make([]string, len(t.info.Columns))
		for i, c := range t.info.Columns {
			cols[i] = quoteMSSQL(c.Name)
		}
		projection = strings.Join(cols, ",")
	}
	rows, err := r.db.QueryContext(ctx, "SELECT "+projection+" FROM "+t.qualified())
	if err != nil {
		return err
	}
	defer rows.Close()
	return streamSQLBatches(ctx, rows, batch, nil, streamRowFormat{emptyNilBytes: true, maxBatchBytes: 8 << 20}, nil, consume)
}

func (r *SQLServerMySQLReader) StreamPartitionRows(ctx context.Context, name string, batch int, consume func([]string, []string, [][]any) error) error {
	return r.StreamSQLServerMySQLRows(ctx, name, batch, consume)
}

func (r *SQLServerMySQLReader) DescribeValidationTable(ctx context.Context, name string) (validation.Table, error) {
	t, err := r.table(ctx, name)
	if err != nil {
		return validation.Table{}, err
	}
	return validation.NewSQLScanner(r.db, "sqlserver", t.schema).DescribeValidationTable(ctx, name)
}

func (r *SQLServerMySQLReader) OpenValidationScan(ctx context.Context, name string, columns []validation.Column) (validation.RowStream, error) {
	t, err := r.table(ctx, name)
	if err != nil {
		return nil, err
	}
	return validation.NewSQLScanner(r.db, "sqlserver", t.schema).OpenValidationScan(ctx, name, columns)
}

func (r *SQLServerMySQLReader) OpenPartitionValidationScan(ctx context.Context, name string, part validation.PartitionLocation, columns []validation.Column) (validation.RowStream, error) {
	t, err := r.table(ctx, name)
	if err != nil {
		return nil, err
	}
	return validation.NewSQLScanner(r.db, "sqlserver", t.schema).WithPartition(part).OpenValidationScan(ctx, name, columns)
}
