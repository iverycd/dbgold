package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
)

// The product-specific writers share a catalog profile for the duration of a
// migration. InspectPGFamily initializes it before any parallel data copies.
type pgFamilyCatalog struct {
	profile source.PGProfile
}

func (c *pgFamilyCatalog) pgCatalog() *pgFamilyCatalog { return c }

func pgFamilyAccess(ctx context.Context, w Writer) (repairTarget, error) {
	a, err := repairAccess(w)
	if err != nil {
		return a, err
	}
	if a.family != "postgres" || a.db == nil {
		return a, fmt.Errorf("目标 %s 缺少 PG 内核连接", w.DBType())
	}
	a.schema, err = ResolveRepairSchema(ctx, w)
	return a, err
}

func InspectPGFamily(ctx context.Context, w Writer) (source.PGProfile, error) {
	a, err := pgFamilyAccess(ctx, w)
	if err != nil {
		return source.PGProfile{}, err
	}
	profile, err := source.InspectPGFamily(ctx, a.db, w.DBType(), a.schema)
	if err != nil {
		return profile, fmt.Errorf("读取目标 PG 能力: %w", err)
	}
	if profile.Catalog != "pg_catalog" && profile.Catalog != "sys_catalog" {
		return profile, fmt.Errorf("目标 PG 系统目录无法识别")
	}
	w.(interface{ pgCatalog() *pgFamilyCatalog }).pgCatalog().profile = profile
	return profile, nil
}

type pgFamilyTarget struct {
	repairTarget
	profile source.PGProfile
}

func pgFamilyInspector(ctx context.Context, w Writer) (pgFamilyTarget, error) {
	a, err := pgFamilyAccess(ctx, w)
	if err != nil {
		return pgFamilyTarget{}, err
	}
	profile := w.(interface{ pgCatalog() *pgFamilyCatalog }).pgCatalog().profile
	if profile.Catalog == "" || profile.Schema != a.schema {
		profile, err = InspectPGFamily(ctx, w)
	}
	return pgFamilyTarget{a, profile}, err
}

// Only static catalog SQL is passed here. Object names are parameters or
// individually quoted identifiers when a relation is required in FROM.
func (t pgFamilyTarget) catalogSQL(q string) string {
	return strings.ReplaceAll(q, "@.", source.QuotePGIdent(t.profile.Catalog)+".")
}

func (t pgFamilyTarget) optional(field, expression, fallback string) string {
	if t.profile.Fields[field] {
		return expression
	}
	return fallback
}

func PGFamilyEndpoint(ctx context.Context, w Writer) (string, error) {
	a, err := pgFamilyAccess(ctx, w)
	if err != nil {
		return "", err
	}
	return source.PGFamilyEndpoint(ctx, a.db)
}

// PGFamilyRelation returns the actual catalog kind, including views and
// sequences, so a same-name object cannot be mistaken for a replaceable table.
func PGFamilyRelation(ctx context.Context, w Writer, name string) (string, error) {
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return "", err
	}
	// Both declarative partitions (including subpartition roots) and
	// traditional inheritance children have an entry in pg_inherits.
	var kind string
	var child bool
	err = t.db.QueryRowContext(ctx, t.catalogSQL(`SELECT c.relkind,
 EXISTS (SELECT 1 FROM @.pg_inherits i WHERE i.inhrelid=c.oid)
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=$1 AND c.relname=$2`), t.schema, name).Scan(&kind, &child)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err == nil && child && (kind == "r" || kind == "p") {
		return "", fmt.Errorf("目标表 %s.%s 是物理分区或继承子表，不能单独迁移", t.schema, name)
	}
	return kind, err
}

// ExecPGFamily applies one planned object atomically. Observation must happen
// inside the transaction so a failed CREATE cannot leave a successful DROP.
func ExecPGFamily(ctx context.Context, w Writer, statements []dialect.Statement) error {
	if len(statements) == 0 {
		return nil
	}
	a, err := pgFamilyAccess(ctx, w)
	if err != nil {
		return err
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = executeTargetSQL(ctx, tx, "SET LOCAL search_path TO "+source.QuotePGIdent(a.schema)); err != nil {
		return err
	}
	return execObservedTransaction(ctx, tx, statements)
}

// Scope follows physical partitions of this root only. Traditional inheritance
// does not route COPY into children.
const pgFamilyScope = `WITH RECURSIVE scope(oid,kind) AS (
 SELECT c.oid,c.relkind FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')
 UNION ALL
 SELECT c.oid,c.relkind FROM scope p JOIN @.pg_inherits i ON i.inhparent=p.oid
 JOIN @.pg_class c ON c.oid=i.inhrelid WHERE p.kind='p'
) `

func CheckPGFamilyTriggers(ctx context.Context, w Writer, table string) error {
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return err
	}
	query := pgFamilyScope + `SELECT c.relname,g.tgname FROM scope t
 JOIN @.pg_class c ON c.oid=t.oid JOIN @.pg_trigger g ON g.tgrelid=t.oid
 WHERE NOT g.tgisinternal AND g.tgenabled<>'D' ORDER BY c.relname,g.tgname LIMIT 1`
	var relation, trigger string
	err = t.db.QueryRowContext(ctx, t.catalogSQL(query), t.schema, table).Scan(&relation, &trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查目标表 %s 业务触发器: %w", table, err)
	}
	return fmt.Errorf("目标表 %s.%s 存在启用的业务触发器 %s，请先停用以免重复执行副作用", t.schema, relation, trigger)
}

func CheckPGFamilyCreate(ctx context.Context, w Writer) error {
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return err
	}
	var allowed bool
	if err := t.db.QueryRowContext(ctx, `SELECT has_schema_privilege($1,'CREATE') AND has_schema_privilege($1,'USAGE')`, t.schema).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("当前用户缺少目标 Schema %s 的 CREATE 或 USAGE 权限", t.schema)
	}
	return nil
}

func CheckPGFamilyOwner(ctx context.Context, w Writer, owner string) error {
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return err
	}
	var allowed bool
	// PostgreSQL 16+ distinguishes SET ROLE grants from ordinary membership.
	grant := t.optional("pg_auth_members.set_option", "'SET'", "'MEMBER'")
	q := `SELECT pg_has_role(r.oid,` + grant + `) AND has_schema_privilege(r.oid,$2,'CREATE') FROM @.pg_roles r WHERE r.rolname=$1`
	err = t.db.QueryRowContext(ctx, t.catalogSQL(q), owner, t.schema).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("目标角色 %s 不存在", owner)
	}
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("不能将对象所有权移交给 %s，请核查角色成员资格及 Schema %s 的 CREATE 权限", owner, t.schema)
	}
	return nil
}

// Only query inbound references to the selected table and its descendants.
func PGFamilyIncoming(ctx context.Context, w Writer, table string) ([]MigrationDependency, error) {
	if ConstraintChecksDeferred(ctx) {
		return nil, nil
	}
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return nil, err
	}
	q := pgFamilyScope + `SELECT cn.nspname,c.relname,f.conname FROM scope p JOIN @.pg_constraint f ON f.confrelid=p.oid
 JOIN @.pg_class c ON c.oid=f.conrelid JOIN @.pg_namespace cn ON cn.oid=c.relnamespace
 WHERE f.contype='f' ORDER BY cn.nspname,c.relname,f.conname`
	rows, err := t.db.QueryContext(ctx, t.catalogSQL(q), t.schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var incoming []MigrationDependency
	for rows.Next() {
		d := MigrationDependency{RefSchema: t.schema, RefTable: table}
		if err := rows.Scan(&d.Schema, &d.Table, &d.Name); err != nil {
			return nil, err
		}
		incoming = append(incoming, d)
	}
	return incoming, rows.Err()
}

func PGFamilyRebuildIndex(ctx context.Context, w Writer, table, name string) error {
	if ConstraintChecksDeferred(ctx) {
		return nil
	}
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return err
	}
	var sameTable bool
	q := pgFamilyScope + `SELECT EXISTS(SELECT 1 FROM @.pg_index i JOIN scope p ON p.oid=i.indrelid WHERE i.indexrelid=c.oid)
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$3`
	err = t.db.QueryRowContext(ctx, t.catalogSQL(q), t.schema, table, name).Scan(&sameTable)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sameTable {
		return fmt.Errorf("目标索引名 %s.%s 已被其他对象占用", t.schema, name)
	}
	return nil
}
