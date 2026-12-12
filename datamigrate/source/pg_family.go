package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// PG-family migrations read optional catalogs only for the requested objects.
func NewPostgresProductForPGFamilyContext(ctx context.Context, product, driverName, dsn, schema string, pool ConnPoolConfig) (*PostgresReader, error) {
	return newPostgresScopedReader(ctx, product, driverName, dsn, schema, pool, pgMetadataOptionalObjects)
}

func InspectPGFamily(ctx context.Context, db *sql.DB, product, schema string) (PGProfile, error) {
	r := &PostgresReader{db: db, schema: schema, metadataMode: pgMetadataOptionalObjects}
	err := r.detectProfile(ctx, product)
	return r.profile, err
}

// The server start instant is independent of connection aliases, roles, time zones
// and session search paths. Also check the configured network endpoint at entry.
func PGFamilyEndpoint(ctx context.Context, db *sql.DB) (string, error) {
	var database, epoch string
	if err := db.QueryRowContext(ctx, "SELECT current_database(), extract(epoch FROM pg_postmaster_start_time())::numeric(30,6)::text").Scan(&database, &epoch); err != nil {
		return "", err
	}
	if database == "" || epoch == "" {
		return "", fmt.Errorf("无法确认 PG 实例与数据库身份")
	}
	return database + "\x00" + epoch, nil
}
func (r *PostgresReader) PGFamilyEndpoint(ctx context.Context) (string, error) {
	return PGFamilyEndpoint(ctx, r.db)
}

// information_schema.tables silently hides tables with no privileges. Keep
// them in the plan so each unreadable table has a named preflight failure.
func (r *PostgresReader) ListPGFamilyTables(ctx context.Context, exact []string) ([]string, error) {
	if exact != nil && len(exact) == 0 {
		return nil, nil
	}
	query := "SELECT c.relname FROM " + r.qcat("pg_class") + " c JOIN " + r.qcat("pg_namespace") +
		" n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind IN ('r','p') AND " +
		r.pgFamilyStandalone("pg_class", "c.oid") + " ORDER BY c.relname"
	query, args := r.pgTableMetadataQuery(query, "c.relname", exact)
	return scanRoutineNames(r.db.QueryContext(ctx, query, args...))
}

// Per-relation reads keep permission failures local and never load definitions
// for unrelated views, routines or triggers.
func (r *PostgresReader) ReadPGFamilyTable(ctx context.Context, name string, dataOnly, checkConstraints bool, objects ...string) (*PGTable, []PGObject, error) {
	options := PGSnapshotOptions{
		Tables: []string{name}, ScopeTableMetadata: true, ViewDefinitions: []string{},
		pgFamily: true, pgFamilyObjects: objects, columnSequencesOnly: true,
		DataOnly: dataOnly, ReadSecondaryIndexes: checkConstraints, ReadChecks: checkConstraints,
	}
	snap, err := r.readPGSnapshotForTarget(ctx, map[string]bool{name: true}, true, true, &options)
	if err != nil {
		return nil, nil, err
	}
	if len(snap.Tables) != 1 {
		return nil, nil, fmt.Errorf("源表 %s 身份不唯一", name)
	}
	t := &snap.Tables[0]
	if len(t.Unsupported) > 0 {
		return nil, nil, fmt.Errorf("%s", t.Unsupported[0].Reason)
	}
	if !dataOnly {
		for i := range t.Indexes {
			idx := &t.Indexes[i]
			if idx.PG == nil || idx.PG.ConstraintName == "" || idx.IsPrimary && !options.wantsPGFamilyObject("primary_keys") {
				continue
			}
			q := "SELECT pg_get_constraintdef(oid) FROM " + r.qcat("pg_constraint") + " WHERE conrelid=$1 AND conname=$2 AND contype IN ('p','u')"
			if err = r.db.QueryRowContext(ctx, q, t.OID, idx.PG.ConstraintName).Scan(&idx.Definition); err != nil {
				return nil, nil, err
			}
		}
		if err = r.completePGFamilySequences(ctx, t.Sequences); err != nil {
			return nil, nil, err
		}
	}
	return t, snap.Objects, nil
}

func (o *PGSnapshotOptions) wantsPGFamilyObject(kind string) bool {
	return o == nil || !o.pgFamily || len(o.pgFamilyObjects) == 0 || slices.Contains(o.pgFamilyObjects, kind)
}

// An absent policy row does not imply unrestricted SELECT. A table with RLS
// enabled and no applicable policy can silently return an empty result.
func (r *PostgresReader) pgFamilyRowSecurity() (string, error) {
	fields := r.profile.Fields
	if !r.profile.Functions["has_table_privilege"] {
		return "", fmt.Errorf("源库缺少 has_table_privilege 或执行权限，无法确认表 SELECT 权限")
	}
	if !fields["pg_inherits.inhparent"] || !fields["pg_inherits.inhrelid"] {
		return "", fmt.Errorf("源库缺少 pg_inherits 继承关系目录，无法确认逻辑表范围")
	}
	var security string
	switch {
	case fields["pg_class.relrowsecurity"]:
		security = "c.relrowsecurity"
	case r.profile.Functions["row_security_active"]:
		security = r.qcat("row_security_active") + "(c.oid)"
	default:
		return "", fmt.Errorf("源库未提供可用的 relrowsecurity 或 row_security_active，无法确认行级安全策略")
	}
	if fields["pg_class.relforcerowsecurity"] {
		security += " OR c.relforcerowsecurity"
	}
	return security, nil
}

// format_type does not include an explicit column COLLATE. A same-name
// collation may use a different provider or version on another server.
func (r *PostgresReader) checkPGFamilyCollation(ctx context.Context, table *PGTable) error {
	if !r.profile.Fields["pg_attribute.attcollation"] {
		return nil
	}
	if !r.profile.Fields["pg_type.typcollation"] {
		return fmt.Errorf("表 %s 缺少列排序规则核验所需的 pg_type.typcollation", table.Info.TableName)
	}
	query := "SELECT a.attname FROM " + r.qcat("pg_attribute") + " a JOIN " + r.qcat("pg_type") + " t ON t.oid=a.atttypid WHERE a.attrelid=$1 AND a.attnum>0 AND NOT a.attisdropped AND a.attcollation<>t.typcollation ORDER BY a.attnum LIMIT 1"
	var name string
	err := r.db.QueryRowContext(ctx, query, table.OID).Scan(&name)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取表 %s 的列排序规则: %w", table.Info.TableName, err)
	}
	return fmt.Errorf("列 %s.%s 显式使用非默认 COLLATE，无法证明目标排序或唯一性语义等价", table.Info.TableName, name)
}

func (r *PostgresReader) IndependentPGFamilySequences(ctx context.Context) ([]PGSequence, error) {
	snap := &PGSnapshot{Profile: r.profile}
	class, ns, dep, def := r.qcat("pg_class"), r.qcat("pg_namespace"), r.qcat("pg_depend"), r.qcat("pg_attrdef")
	query := "SELECT s.oid,n.nspname,s.relname FROM " + class + " s JOIN " + ns + " n ON n.oid=s.relnamespace WHERE s.relkind='S' AND n.nspname=$1 AND NOT EXISTS (SELECT 1 FROM " + dep + " d WHERE d.classid='" + class + "'::regclass AND d.objid=s.oid AND d.deptype IN ('a','i','e')) AND NOT EXISTS (SELECT 1 FROM " + dep + " d WHERE d.refclassid='" + class + "'::regclass AND d.refobjid=s.oid AND d.classid='" + def + "'::regclass) ORDER BY s.relname"
	if err := r.readPGSequenceCatalog(ctx, snap, nil, false, query, r.schema); err != nil {
		return nil, err
	}
	return snap.Sequences, r.completePGFamilySequences(ctx, snap.Sequences)
}

func (r *PostgresReader) completePGFamilySequences(ctx context.Context, seqs []PGSequence) error {
	for i := range seqs {
		s := &seqs[i]
		if s.Unsupported != "" {
			continue
		}
		var err error
		if r.profile.Fields["pg_sequence.seqstart"] {
			typ := "'bigint'"
			if r.profile.Fields["pg_sequence.seqtypid"] {
				typ = "format_type(seqtypid,NULL)"
			}
			err = r.db.QueryRowContext(ctx, "SELECT seqstart,"+typ+" FROM "+r.qcat("pg_sequence")+" WHERE seqrelid=$1", s.OID).Scan(&s.OriginalStart, &s.DataType)
		} else {
			s.DataType = "bigint"
			err = r.db.QueryRowContext(ctx, "SELECT start_value FROM "+QuotePGIdent(s.Schema)+"."+QuotePGIdent(s.Name)).Scan(&s.OriginalStart)
		}
		if err != nil {
			return fmt.Errorf("读取序列 %s 的起点及类型: %w", s.Name, err)
		}
	}
	return nil
}

// Stream one cursor per logical root. Use PostgreSQL's own text representation
// for types where database/sql would otherwise parse or round a value.
func (r *PostgresReader) StreamPGFamily(ctx context.Context, info *TableDDLInfo, size int, consume func([]string, []string, [][]interface{}) error) error {
	var projection []string
	for _, c := range info.Columns {
		if c.Generated != "" {
			continue
		}
		q := QuotePGIdent(c.Name)
		switch c.DataType {
		case "date", "timestamp", "timestamptz", "time", "timetz", "interval", "numeric", "float4", "float8", "money", "json", "jsonb", "uuid", "bit", "varbit":
			q = q + "::text AS " + q
		}
		projection = append(projection, q)
	}
	if len(projection) == 0 {
		return fmt.Errorf("表 %s 没有可写入列", info.TableName)
	}
	return r.streamPGPartitionWithProjection(ctx, info.TableName, size, strings.Join(projection, ", "), consume)
}
