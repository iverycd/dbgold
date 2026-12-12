package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"dbgold/datamigrate/failure"
	"github.com/lib/pq"
)

// PGXuguDefinitionError preserves a source expression or object definition
// for the preflight report without treating it as executable target SQL.
type PGXuguDefinitionError struct {
	Cause error
	SQL   string
}

func (e PGXuguDefinitionError) Error() string            { return e.Cause.Error() }
func (e PGXuguDefinitionError) Unwrap() error            { return e.Cause }
func (e PGXuguDefinitionError) SourceDefinition() string { return e.SQL }

// ReadPGXuguSnapshot obtains only the relations selected by this plan. Table
// catalog failures stay local, and view-only jobs need no table privileges.
func (r *PostgresReader) ReadPGXuguSnapshot(ctx context.Context, tables, views []string) (*PGSnapshot, error) {
	snap := &PGSnapshot{Profile: r.profile}
	for _, table := range tables {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		options := PGSnapshotOptions{
			Tables: []string{table}, ScopeTableMetadata: true, ReadTriggers: true,
			ViewDefinitions: []string{}, columnSequencesOnly: true,
		}
		selected := map[string]bool{table: true}
		part, err := r.readPGSnapshotForTarget(ctx, selected, true, true, &options)
		if err != nil {
			if failure.IsTaskError(err) || ctx.Err() != nil {
				return nil, err
			}
			snap.Tables = append(snap.Tables, PGTable{Info: TableDDLInfo{TableName: table}, Unsupported: []PGObject{{Kind: "metadata", Table: table, Name: table, Reason: err.Error()}}})
			continue
		}
		for i := range part.Objects {
			obj := &part.Objects[i]
			if obj.Table == "" {
				obj.Table = table
			}
			if obj.Reason != "" && (obj.Kind == "primary_key" || obj.Kind == "foreign_key" || obj.Kind == "check" || obj.Kind == "sequence" || obj.Kind == "index") && len(part.Tables) == 1 {
				part.Tables[0].Unsupported = append(part.Tables[0].Unsupported, *obj)
			}
		}
		for i := range part.Tables {
			t := &part.Tables[i]
			if pgTableMetadataBlocked(t.Unsupported) {
				continue
			}
			for j := range t.Indexes {
				idx := &t.Indexes[j]
				p := idx.PG
				if p == nil || p.ConstraintName == "" || !p.Deferrable && !p.InitiallyDeferred && p.Validated {
					continue
				}
				// pg_get_indexdef omits DEFERRABLE and constraint validation.
				// Keep the source constraint DDL for unsupported-object reports.
				var definition string
				q := "SELECT pg_get_constraintdef(c.oid) FROM " + r.qcat("pg_constraint") + " c JOIN " + r.qcat("pg_class") + " t ON t.oid=c.conrelid JOIN " + r.qcat("pg_namespace") + " n ON n.oid=t.relnamespace WHERE n.nspname=$1 AND t.relname=$2 AND c.conname=$3"
				err := r.db.QueryRowContext(ctx, q, r.schema, table, p.ConstraintName).Scan(&definition)
				if err != nil {
					if ctx.Err() != nil || failure.IsTaskError(err) {
						return nil, err
					}
					idx.Unsupported = fmt.Sprintf("读取源约束 %s 原定义: %v", p.ConstraintName, err)
				} else {
					idx.Definition = "ALTER TABLE " + QuotePGIdent(r.schema) + "." + QuotePGIdent(table) + " ADD CONSTRAINT " + QuotePGIdent(p.ConstraintName) + " " + definition
				}
			}
		}
		snap.Tables = append(snap.Tables, part.Tables...)
		snap.Objects = append(snap.Objects, part.Objects...)
		snap.Sequences = append(snap.Sequences, part.Sequences...)
	}
	for _, view := range views {
		entry := &PGSnapshot{Profile: r.profile}
		if err := r.readPGMySQLViews(ctx, entry, PGSnapshotOptions{ViewDefinitions: []string{view}, columnSequencesOnly: true}); err != nil {
			if failure.IsTaskError(err) || ctx.Err() != nil {
				return nil, err
			}
			snap.Views = append(snap.Views, ViewInfo{ViewName: view, Unsupported: err.Error()})
			continue
		}
		snap.Views = append(snap.Views, entry.Views...)
	}
	if r.profile.Product == "kingbase" {
		if err := r.normalizeKingbaseMySQLDomains(ctx, snap); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

func (r *PostgresReader) loadPGColumnSequences(ctx context.Context, snap *PGSnapshot, tables []string, pgFamily bool) error {
	// PG can reproduce arbitrary static DEFAULT expressions and independently
	// owned sequences. They need not match the simple AUTO_INCREMENT pattern.
	needsState := pgFamily
	for _, t := range snap.Tables {
		for _, c := range t.Info.Columns {
			if c.Extra == "auto_increment" {
				needsState = true
			}
		}
	}
	if !needsState {
		return nil
	}
	// Ownership identifies IDENTITY and serial. Default dependencies also
	// capture nextval consumers without OWNED BY, including shared generators.
	relation, namespace, depend, attrdef := r.qcat("pg_class"), r.qcat("pg_namespace"), r.qcat("pg_depend"), r.qcat("pg_attrdef")
	query := "WITH selected AS (SELECT t.oid FROM " + relation + " t JOIN " + namespace +
		" n ON n.oid=t.relnamespace WHERE n.nspname=$1 AND t.relname::text=ANY($2::text[])), sequence_ids AS (" +
		"SELECT d.objid oid FROM " + depend + " d JOIN selected t ON t.oid=d.refobjid WHERE d.classid='" + relation +
		"'::regclass AND d.refclassid='" + relation + "'::regclass AND d.deptype IN ('a','i') UNION SELECT d.refobjid FROM " + depend +
		" d JOIN " + attrdef + " a ON a.oid=d.objid JOIN selected t ON t.oid=a.adrelid WHERE d.classid='" + attrdef +
		"'::regclass AND d.refclassid='" + relation + "'::regclass) SELECT c.oid,n.nspname,c.relname, EXISTS(SELECT 1 FROM " + depend +
		" u WHERE u.refclassid='" + relation + "'::regclass AND u.refobjid=c.oid AND u.classid<>'" + attrdef +
		"'::regclass AND u.deptype='n') FROM " + relation +
		" c JOIN " + namespace + " n ON n.oid=c.relnamespace JOIN sequence_ids s ON s.oid=c.oid WHERE c.relkind='S' ORDER BY n.nspname,c.relname"
	selected := make(map[string]bool, len(tables))
	for _, table := range tables {
		selected[table] = true
	}
	return r.readPGSequenceCatalog(ctx, snap, selected, true, query, r.schema, pq.Array(tables))
}

// PGXuguIdentityData checks possible constraint tightening before any DROP.
// MAX and counts share one source snapshot, even for a partitioned root.
func (r *PostgresReader) PGXuguIdentityData(ctx context.Context, table, column string, checkUnique, checkNull bool) (maximum *int64, duplicate, hasNull bool, err error) {
	col := QuotePGIdent(column)
	nulls, duplicates := "false", "false"
	if checkUnique {
		duplicates = "COUNT(" + col + ") <> COUNT(DISTINCT " + col + ")"
	}
	if checkNull {
		nulls = "COUNT(*) <> COUNT(" + col + ")"
	}
	query := "SELECT MAX(" + col + "), " + duplicates + ", " + nulls + " FROM " + QuotePGIdent(r.schema) + "." + QuotePGIdent(table)
	var maxValue sql.NullInt64
	if err = r.db.QueryRowContext(ctx, query).Scan(&maxValue, &duplicate, &hasNull); err == nil && maxValue.Valid {
		maximum = &maxValue.Int64
	}
	return
}

type PGXuguSnapshotReader struct {
	Reader
	snapshot *PGSnapshot
	tables   map[string]*PGTable
}

func NewPGXuguSnapshotReader(reader Reader, snap *PGSnapshot) *PGXuguSnapshotReader {
	r := &PGXuguSnapshotReader{Reader: reader, snapshot: snap, tables: make(map[string]*PGTable, len(snap.Tables))}
	for i := range snap.Tables {
		t := &snap.Tables[i]
		r.tables[t.Info.TableName] = t
	}
	return r
}

func (r *PGXuguSnapshotReader) UnderlyingReader() Reader { return r.Reader }
func (r *PGXuguSnapshotReader) PGProfile() PGProfile     { return r.snapshot.Profile }
func (r *PGXuguSnapshotReader) MigrationSchema() string  { return r.snapshot.Profile.Schema }
func (r *PGXuguSnapshotReader) ListTables(context.Context) ([]string, error) {
	names := make([]string, 0, len(r.tables))
	for _, t := range r.snapshot.Tables {
		names = append(names, t.Info.TableName)
	}
	return names, nil
}
func (r *PGXuguSnapshotReader) GetTableDDLInfo(_ context.Context, table string) (*TableDDLInfo, error) {
	if t := r.tables[table]; t != nil {
		info := t.Info
		info.Columns = slices.Clone(t.Info.Columns)
		return &info, nil
	}
	return nil, fmt.Errorf("源表 %s 不在本次迁移范围", table)
}
func (r *PGXuguSnapshotReader) GetPrimaryKey(_ context.Context, table string) ([]string, error) {
	if t := r.tables[table]; t != nil {
		for _, idx := range t.Indexes {
			if idx.IsPrimary {
				return slices.Clone(idx.Columns), nil
			}
		}
	}
	return nil, nil
}
func (r *PGXuguSnapshotReader) indexes(primary bool) []IndexInfo {
	var indexes []IndexInfo
	for _, t := range r.snapshot.Tables {
		for _, idx := range t.Indexes {
			if idx.IsPrimary == primary {
				indexes = append(indexes, idx)
			}
		}
	}
	return indexes
}
func (r *PGXuguSnapshotReader) GetIndexes(context.Context) ([]IndexInfo, error) {
	return r.indexes(false), nil
}
func (r *PGXuguSnapshotReader) GetPrimaryKeys(context.Context) ([]IndexInfo, error) {
	return r.indexes(true), nil
}
func (r *PGXuguSnapshotReader) GetForeignKeys(context.Context) ([]FKInfo, error) {
	var keys []FKInfo
	for _, t := range r.snapshot.Tables {
		keys = append(keys, t.ForeignKeys...)
	}
	return keys, nil
}
func (r *PGXuguSnapshotReader) GetSequences(context.Context) ([]SequenceInfo, error) { return nil, nil }
func (r *PGXuguSnapshotReader) GetViews(context.Context) ([]ViewInfo, error) {
	return slices.Clone(r.snapshot.Views), nil
}
func (r *PGXuguSnapshotReader) GetComments(context.Context) ([]CommentInfo, error) {
	var comments []CommentInfo
	for _, t := range r.snapshot.Tables {
		if t.Info.Comment != "" {
			comments = append(comments, CommentInfo{TableName: t.Info.TableName, Comment: t.Info.Comment})
		}
		for _, c := range t.Info.Columns {
			if c.Comment != "" {
				comments = append(comments, CommentInfo{TableName: t.Info.TableName, ColumnName: c.Name, Comment: c.Comment})
			}
		}
	}
	return comments, nil
}
func (r *PGXuguSnapshotReader) GetTriggerCount(context.Context) (int, error) {
	count := 0
	for _, o := range r.snapshot.Objects {
		if o.Kind == "trigger" {
			count++
		}
	}
	return count, nil
}
func (r *PGXuguSnapshotReader) ReadPage(ctx context.Context, table string, keys []string, offset, limit int64) ([]string, []string, [][]any, error) {
	t := r.tables[table]
	if t == nil {
		return nil, nil, nil, fmt.Errorf("源表 %s 不在本次迁移范围", table)
	}
	if pg, ok := r.Reader.(*PostgresReader); ok {
		return pg.ReadPGMySQLPage(ctx, table, keys, offset, limit, t.Info.Columns)
	}
	return r.Reader.ReadPage(ctx, table, keys, offset, limit)
}
