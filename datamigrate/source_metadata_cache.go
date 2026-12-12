package datamigrate

import (
	"context"
	"sync"

	"dbgold/datamigrate/source"
)

// sourceTableDDLCache belongs to one Run and contains only original source
// metadata. Target mappings and dedicated reader snapshots remain independent.
type sourceTableDDLCache struct {
	mu       sync.Mutex
	tables   map[string]*source.TableDDLInfo
	comments map[string][]source.CommentInfo
}

func (m *Migrator) resetSourceTableDDLCache() {
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	m.sourceDDLCache.tables = make(map[string]*source.TableDDLInfo)
	m.sourceDDLCache.comments = make(map[string][]source.CommentInfo)
}

func (m *Migrator) clearSourceTableDDLCache() {
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	m.sourceDDLCache.tables = nil
	m.sourceDDLCache.comments = nil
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

// Only read eligible tables. A previously read table that later failed CREATE
// keeps its cached comments for dependency reporting, without another query.
func (m *Migrator) sourceComments(ctx context.Context, tables []string, eligible map[string]bool) ([]source.CommentInfo, error) {
	reader := m.scopedCommentReader()
	if reader == nil {
		return m.reader.GetComments(ctx)
	}
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache := m.sourceDDLCache.comments
	if cache == nil {
		// Standalone preflight must not retain metadata for a future task.
		cache = make(map[string][]source.CommentInfo)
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
		rows, err := reader.GetCommentsForTables(ctx, missing)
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
		for _, cm := range rows {
			if fetch[cm.TableName] {
				cache[cm.TableName] = append(cache[cm.TableName], cm)
			}
		}
	}
	var comments []source.CommentInfo
	for _, t := range scope {
		comments = append(comments, cache[t]...)
	}
	return comments, nil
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
