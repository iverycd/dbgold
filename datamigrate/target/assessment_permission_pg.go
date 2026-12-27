package target

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lib/pq"
)

type pgPermissions struct {
	db                       *sql.DB
	product, schema, catalog string
	rowSecurity              string
	newTables                map[bool]PermissionResult
}

func newPGPermissions(w Writer, db *sql.DB, schema string) AssessmentPermissions {
	p := &pgPermissions{
		db: db, schema: schema, product: w.DBType(), catalog: "pg_catalog",
		newTables: make(map[bool]PermissionResult), rowSecurity: "@.row_security_active(c.oid)",
	}
	if p.product == "gaussdb" {
		// A table may enable row security even before any policy is added.
		p.rowSecurity = `(COALESCE('enable_rowsecurity=true'=ANY(c.reloptions),FALSE)
 OR EXISTS (SELECT 1 FROM @.pg_rlspolicy pol WHERE pol.polrelid=c.oid))`
	}
	if v, ok := w.(interface{ pgCatalog() *pgFamilyCatalog }); ok && v.pgCatalog().profile.Catalog == "sys_catalog" {
		p.catalog = "sys_catalog"
	}
	return p
}

// Only the two fixed catalog names may enter SQL. All user identifiers are
// parameters, including mixed-case schema and table names.
func (p *pgPermissions) scan(ctx context.Context, q string, args []any, dest ...any) error {
	query := func(catalog string) error {
		return p.db.QueryRowContext(ctx, strings.ReplaceAll(q, "@.", catalog+"."), args...).Scan(dest...)
	}
	err := query(p.catalog)
	if err != nil && err != sql.ErrNoRows && p.product == "kingbase" && p.catalog == "pg_catalog" && ctx.Err() == nil {
		if query("sys_catalog") == nil {
			p.catalog = "sys_catalog"
			return nil
		}
	}
	return err
}

// On GaussDB, ANY grants cover public and ordinary user schemas only.
// A missing function or an unconfirmed scope is not a negative grant.
func (p *pgPermissions) gaussAny(ctx context.Context, privilege string) sql.NullBool {
	var allowed sql.NullBool
	err := p.scan(ctx, `SELECT @.has_any_privilege(current_user, $2)
 FROM @.pg_namespace WHERE nspname=$1 AND (nspname='public' OR
 (oid>=16384 AND nspname !~ '^(pg|dbe|pkg)_' AND nspname NOT IN
 ('sys','information_schema','blockchain','db4ai','snapshot','sqladvisor')))`, []any{p.schema, privilege}, &allowed)
	if err != nil {
		return sql.NullBool{}
	}
	return allowed
}

func (p *pgPermissions) CanCreate(ctx context.Context) PermissionResult {
	var usage, create sql.NullBool
	const q = `SELECT @.has_schema_privilege($1, 'USAGE'), @.has_schema_privilege($1, 'CREATE')`
	err := p.scan(ctx, q, []any{p.schema}, &usage, &create)
	if err != nil {
		return permissionUnknown("无法读取目标 Schema 的 USAGE 和 CREATE 权限")
	}
	if p.product == "gaussdb" && (!usage.Bool || !create.Bool) {
		anyTable := p.gaussAny(ctx, "CREATE ANY TABLE")
		if anyTable.Bool {
			return permissionPassed("已核实当前账号对目标 Schema 的 CREATE ANY TABLE 权限")
		}
		if !anyTable.Valid || (!usage.Bool && (!create.Valid || create.Bool)) {
			return permissionUnknown("无法确认 GaussDB 系统权限对目标 Schema 的适用范围")
		}
	}
	switch {
	case usage.Valid && !usage.Bool:
		return permissionDenied("当前账号缺少目标 Schema 的 USAGE 权限")
	case create.Valid && !create.Bool:
		return permissionDenied("当前账号缺少目标 Schema 的 CREATE 权限")
	case !usage.Valid || !create.Valid:
		return permissionUnknown("目标 Schema 的 USAGE 或 CREATE 权限返回空值")
	default:
		return permissionPassed("已核实目标 Schema 的 USAGE 和 CREATE 权限")
	}
}

func (p *pgPermissions) CanWrite(ctx context.Context, op AssessmentWrite) PermissionResult {
	if ctx.Err() != nil {
		return permissionUnknown("目标写入权限核对已取消")
	}
	if op.NewTable {
		if result, ok := p.newTables[op.ChangeOwnerBeforeWrite]; ok {
			return result
		}
		result := p.canWriteNew(ctx, op.ChangeOwnerBeforeWrite)
		if ctx.Err() == nil {
			p.newTables[op.ChangeOwnerBeforeWrite] = result
		}
		return result
	}
	// COPY FROM cannot be used with an active PostgreSQL row policy. For
	// compatible engines, an enabled policy alone cannot prove a denial.
	var usage, insert, rls sql.NullBool
	check := func(security string) error {
		q := `SELECT @.has_schema_privilege(n.oid,'USAGE'), @.has_table_privilege(c.oid,'INSERT'), ` + security + `
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')`
		return p.scan(ctx, q, []any{p.schema, op.Table}, &usage, &insert, &rls)
	}
	err := check(p.rowSecurity)
	if compatibilitySQLState(err) == "42883" && p.rowSecurity != "c.relrowsecurity" && ctx.Err() == nil {
		if err = check("c.relrowsecurity"); err == nil {
			p.rowSecurity = "c.relrowsecurity"
		}
	}
	if err != nil {
		return permissionUnknown("无法定位目标表或读取其有效权限和行级安全状态")
	}
	if p.product == "gaussdb" && (!usage.Bool || !insert.Bool) {
		anyTable := p.gaussAny(ctx, "INSERT ANY TABLE")
		if anyTable.Bool {
			insert, usage = anyTable, anyTable
		} else if !anyTable.Valid || !usage.Bool {
			return permissionUnknown("无法确认 GaussDB 系统权限对目标表的适用范围")
		}
	}
	switch {
	case usage.Valid && !usage.Bool:
		return permissionDenied("当前账号缺少目标 Schema 的 USAGE 权限")
	case rls.Bool && p.product == "postgres" && p.rowSecurity != "c.relrowsecurity":
		return permissionDenied("行级安全策略对当前账号生效，无法使用 COPY FROM 写入")
	case rls.Bool || !rls.Valid:
		return permissionUnknown("无法确认目标表的行级安全策略是否允许 COPY FROM 写入")
	case !usage.Valid || !insert.Valid:
		return permissionUnknown("无法确认目标 Schema 的 USAGE 或目标表的 INSERT 权限")
	case insert.Bool:
		return permissionPassed("已核实目标表的 INSERT 权限")
	case len(op.Columns) == 0:
		return permissionUnknown("无表级 INSERT 权限，缺少实际写入列以核实列级授权")
	}
	// Column grants can authorize COPY even without a table-wide grant.
	// A missing column or NULL is not proof of denial.
	var found, allowed, denied int
	err = p.scan(ctx, `SELECT count(*),
 count(CASE WHEN @.has_column_privilege(c.oid,a.attnum,'INSERT') THEN 1 END),
 count(CASE WHEN NOT @.has_column_privilege(c.oid,a.attnum,'INSERT') THEN 1 END)
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace
 JOIN @.pg_attribute a ON a.attrelid=c.oid
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')
 AND a.attnum>0 AND NOT a.attisdropped AND a.attname=ANY($3::text[])`,
		[]any{p.schema, op.Table, pq.Array(op.Columns)}, &found, &allowed, &denied)
	switch {
	case err != nil || found != len(op.Columns):
		return permissionUnknown("未能核对全部实际写入列的 INSERT 权限")
	case denied != 0:
		return permissionDenied("当前账号对部分实际写入列缺少 INSERT 权限")
	case allowed != found:
		return permissionUnknown("部分写入列的 INSERT 权限返回空值")
	default:
		return permissionPassed("已核实全部实际写入列的 INSERT 权限")
	}
}

// A global default ACL replaces the built-in owner grant. Per-schema
// defaults only add privileges. Resolve the creator's defaults, never those
// of an old table with the same name or another role the creator belongs to.
func (p *pgPermissions) canWriteNew(ctx context.Context, changeOwner bool) PermissionResult {
	admin := "r.rolsuper"
	canDeny := p.product == "postgres"
	if p.product == "gaussdb" {
		grant := p.gaussAny(ctx, "INSERT ANY TABLE")
		if grant.Bool {
			return permissionPassed("已核实对新表生效的 INSERT ANY TABLE 权限")
		}
		admin = "(r.rolsuper OR r.rolsystemadmin)"
		canDeny = grant.Valid
	}
	var usage, super, inherit, custom sql.NullBool
	err := p.scan(ctx, `SELECT @.has_schema_privilege(n.oid,'USAGE'), `+admin+`,
 CASE WHEN o.oid IS NULL THEN TRUE ELSE @.pg_has_role(o.oid,'USAGE') END,
 EXISTS (SELECT 1 FROM @.pg_default_acl d WHERE d.defaclrole=r.oid
 AND d.defaclobjtype='r' AND d.defaclnamespace=0)
 FROM @.pg_namespace n JOIN @.pg_roles r ON r.rolname=current_user
 LEFT JOIN @.pg_roles o ON o.rolname=n.nspname WHERE n.nspname=$1`, []any{p.schema},
		&usage, &super, &inherit, &custom)
	if err != nil || !usage.Bool || !custom.Valid {
		return permissionUnknown("无法核实创建账号的 Schema 使用权限和新表默认授权")
	}
	if super.Bool && p.product == "postgres" {
		return permissionPassed("已核实当前 PostgreSQL 超级用户的写入权限")
	}
	// An early owner change can fail without stopping the load. The
	// migration must retain INSERT whether the hand-off succeeds or fails.
	if (changeOwner || p.product == "gaussdb") && !inherit.Bool {
		return permissionUnknown("无法确认当前账号在新表属主变更后仍具有 INSERT 权限")
	}
	if !custom.Bool {
		return permissionPassed("已核实新表属主及默认 INSERT 权限")
	}
	// GaussDB 505 supports aclexplode in the SELECT list but not LATERAL.
	var allowed sql.NullBool
	err = p.scan(ctx, `SELECT EXISTS (
 SELECT 1 FROM (
   SELECT (@.aclexplode(d.defaclacl)).*
   FROM @.pg_default_acl d JOIN @.pg_roles r ON r.oid=d.defaclrole
   JOIN @.pg_namespace n ON n.nspname=$1
   WHERE r.rolname=current_user AND d.defaclobjtype='r' AND d.defaclnamespace IN (0,n.oid)
 ) a WHERE a.privilege_type='INSERT'
 AND CASE WHEN a.grantee=0 THEN TRUE ELSE @.pg_has_role(a.grantee,'USAGE') END)`, []any{p.schema}, &allowed)
	if err != nil || !allowed.Valid {
		return permissionUnknown("无法核实自定义默认授权中的有效 INSERT 权限")
	}
	if !allowed.Bool {
		if !canDeny || !super.Valid || super.Bool {
			return permissionUnknown("无法通过自定义默认授权确认新表的有效 INSERT 权限")
		}
		return permissionDenied("创建账号的新表默认授权不包含有效 INSERT 权限")
	}
	return permissionPassed("已从新表默认授权核实有效 INSERT 权限")
}
