package datamigrate

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"dbgold/datamigrate/source"
)

// sourceTableDDLCache belongs to one Run and contains only original source
// metadata. Target mappings and dedicated reader snapshots remain independent.
type sourceTableDDLCache struct {
	mu        sync.Mutex
	tables    map[string]*source.TableDDLInfo
	comments  map[string][]source.CommentInfo
	indexes   map[string][]source.IndexInfo
	sequences map[string][]source.SequenceInfo
}

func (m *Migrator) resetSourceTableDDLCache() {
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	m.sourceDDLCache.tables = make(map[string]*source.TableDDLInfo)
	m.sourceDDLCache.comments = make(map[string][]source.CommentInfo)
	m.sourceDDLCache.indexes = make(map[string][]source.IndexInfo)
	m.sourceDDLCache.sequences = make(map[string][]source.SequenceInfo)
}

func (m *Migrator) clearSourceTableDDLCache() {
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	m.sourceDDLCache.tables = nil
	m.sourceDDLCache.comments = nil
	m.sourceDDLCache.indexes = nil
	m.sourceDDLCache.sequences = nil
}

// Dedicated planners (notably PG -> MySQL/Xugu) own their metadata snapshots.
func (m *Migrator) scopedCommentReader() source.TableCommentReader {
	r, ok := m.reader.(source.TableCommentReader)
	if !ok {
		return nil
	}
	src, dst := m.reader.DBType(), m.writer.DBType()
	if (dst == "mysql" && (src == "mysql" || src == "dameng")) ||
		(source.IsPGFamily(src) && (dst == "dameng" || dst == "sqlserver")) {
		return r
	}
	return nil
}

func (m *Migrator) sourceComments(ctx context.Context, tables []string, eligible map[string]bool) ([]source.CommentInfo, error) {
	reader := m.scopedCommentReader()
	if reader == nil {
		return m.reader.GetComments(ctx)
	}
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	return cachedTableMetadata(ctx, m.sourceDDLCache.comments, tables, eligible,
		reader.GetCommentsForTables, func(c *source.CommentInfo) string { return c.TableName })
}

func (m *Migrator) scopedIndexReader() source.TableIndexReader {
	r, ok := m.reader.(source.TableIndexReader)
	if !ok || m.writer.DBType() != "gaussdb" {
		return nil
	}
	switch m.reader.DBType() {
	case "oracle", "sqlserver":
		return r
	}
	return nil
}

func (m *Migrator) collectsScopedIndexes() bool {
	return len(m.cfg.ViewNames) == 0 && m.cfg.Content != "data_only" &&
		(!m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "indexes")) && m.scopedIndexReader() != nil
}

func (m *Migrator) sourceIndexesForTables(ctx context.Context, selected, eligible map[string]bool) ([]source.IndexInfo, error) {
	reader := m.scopedIndexReader()
	if reader == nil {
		return m.sourceIndexes(ctx)
	}
	product := "Oracle"
	if m.reader.DBType() == "sqlserver" {
		product = "SQL Server"
	}
	read := func(ctx context.Context, missing []string) ([]source.IndexInfo, error) {
		started := time.Now()
		indexes, err := reader.GetIndexesForTables(ctx, missing)
		if err == nil && ctx.Err() == nil && m.log != nil {
			m.log.Infof("读取 %s 索引元数据：%d 张表，%d 个索引，耗时 %s", product, len(missing), len(indexes), time.Since(started).Round(time.Millisecond))
		}
		return indexes, err
	}
	// SQL Server lists tables using the same collation as its index query.
	// Keep that order across batches and when merging preflight cache hits.
	var names []string
	if s := m.partitionState; m.reader.DBType() == "sqlserver" && s != nil && len(s.all) > 0 {
		names = make([]string, 0, len(selected))
		for _, name := range s.all {
			if selected[name] {
				names = append(names, name)
			}
		}
	} else {
		names = slices.Sorted(maps.Keys(selected))
	}
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	return cachedTableMetadata(ctx, m.sourceDDLCache.indexes, names, eligible, read,
		func(i *source.IndexInfo) string { return i.TableName })
}

// Only fetch missing, eligible tables. If CREATE later fails, the previously
// read objects still participate in dependency reporting without another query.
func cachedTableMetadata[T any](ctx context.Context, cache map[string][]T, tables []string, eligible map[string]bool,
	read func(context.Context, []string) ([]T, error), tableOf func(*T) string) ([]T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cache == nil {
		// Standalone preflight must not retain metadata for a future task.
		cache = make(map[string][]T)
	}
	var scope, missing []string
	fetch := make(map[string]bool, len(tables))
	for _, t := range tables {
		if _, seen := fetch[t]; seen {
			continue
		}
		scope = append(scope, t)
		_, found := cache[t]
		fetch[t] = !found && eligible[t]
		if fetch[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		rows, err := read(ctx, missing)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// An empty result is also a successful lookup.
		for _, t := range missing {
			cache[t] = nil
		}
		for i := range rows {
			if table := tableOf(&rows[i]); fetch[table] {
				cache[table] = append(cache[table], rows[i])
			}
		}
	}
	var count int
	for _, t := range scope {
		count += len(cache[t])
	}
	if count == 0 {
		return nil, nil
	}
	result := make([]T, 0, count)
	for _, t := range scope {
		result = append(result, cache[t]...)
	}
	return result, nil
}

// sourceTableDDLInfo shares successful source reads between repair preparation
// and ordinary table DDL generation. Both phases are serial; holding the lock
// during a read also prevents duplicate loads from concurrent callers.
func (m *Migrator) sourceTableDDLInfo(ctx context.Context, table string) (*source.TableDDLInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if info, ok := m.sourceDDLCache.tables[table]; ok {
		return cloneSourceTableDDLInfo(info), nil
	}
	info, err := m.reader.GetTableDDLInfo(ctx, table)
	if info != nil && m.partitionState != nil {
		if t := m.partitionState.tables[table]; t != nil {
			info.Partition = source.ClonePartitionSpec(t.Source)
		}
	}
	if err != nil {
		return cloneSourceTableDDLInfo(info), err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if info == nil {
		return nil, nil
	}
	if m.sourceDDLCache.tables != nil {
		m.sourceDDLCache.tables[table] = cloneSourceTableDDLInfo(info)
	}
	return cloneSourceTableDDLInfo(info), nil
}

func cloneSourceTableDDLInfo(info *source.TableDDLInfo) *source.TableDDLInfo {
	if info == nil {
		return nil
	}
	copyInfo := *info
	copyInfo.Partition = source.ClonePartitionSpec(info.Partition)
	if info.Columns == nil {
		return &copyInfo
	}
	copyInfo.Columns = make([]source.ColumnInfo, len(info.Columns))
	copy(copyInfo.Columns, info.Columns)
	for i := range copyInfo.Columns {
		column := &copyInfo.Columns[i]
		if column.SpatialSRID != nil {
			value := *column.SpatialSRID
			column.SpatialSRID = &value
		}
		if column.Default != nil {
			value := *column.Default
			column.Default = &value
		}
		if column.IdentityInfo != nil {
			identity := *column.IdentityInfo
			if identity.Last != nil {
				last := *identity.Last
				identity.Last = &last
			}
			column.IdentityInfo = &identity
		}
	}
	return &copyInfo
}
