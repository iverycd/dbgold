package target

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Oracle and DM expose session privileges and explicit INSERT grants separately.
// A nil set signals an incomplete read. Never use a partial catalog as proof.
func assessmentGrantNames(ctx context.Context, db *sql.DB, query string, args ...any) map[string]bool {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	names := make(map[string]bool)
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil || name == "" {
			return nil
		}
		names[name] = true
	}
	if rows.Err() != nil || ctx.Err() != nil {
		return nil
	}
	return names
}

// ALL_*_PRIVS may also include privileges granted to other principals by
// the user. Limit grantees to the current user, PUBLIC and enabled roles.
const activeGrantees = ` AND (GRANTEE=USER OR GRANTEE='PUBLIC' OR GRANTEE IN (SELECT ROLE FROM SESSION_ROLES))`
const insertGrantees = ` AND PRIVILEGE='INSERT'` + activeGrantees

func assessmentInsertGrant(ctx context.Context, db *sql.DB, schema string, op AssessmentWrite, tableSQL, columnSQL string, complete bool) PermissionResult {
	var n int
	if err := db.QueryRowContext(ctx, tableSQL, schema, op.Table).Scan(&n); err != nil {
		return permissionUnknown("无法读取目标表的有效 INSERT 授权")
	}
	if n > 0 {
		return permissionPassed("已确认目标表的 INSERT 权限")
	}
	columns := assessmentGrantNames(ctx, db, columnSQL, schema, op.Table)
	if columns == nil || len(op.Columns) == 0 && len(columns) > 0 {
		return permissionUnknown("无法核实本次写入列的 INSERT 授权")
	}
	if len(op.Columns) > 0 && !slices.ContainsFunc(op.Columns, func(c string) bool { return !columns[c] }) {
		return permissionPassed("已确认所有写入列的 INSERT 权限")
	}
	if !complete {
		return permissionUnknown("无法完整核实目标模式及写入列的有效 INSERT 授权")
	}
	return permissionDenied("当前账号缺少目标表或部分写入列的 INSERT 权限")
}

type oraclePermissions struct {
	db                              *sql.DB
	schema                          string
	once                            sync.Once
	owner, create, insert, complete bool
}

func newOraclePermissions(db *sql.DB, schema string) AssessmentPermissions {
	return &oraclePermissions{db: db, schema: schema}
}

func (p *oraclePermissions) load(ctx context.Context) {
	var user string
	if p.db.QueryRowContext(ctx, "SELECT USER FROM DUAL").Scan(&user) != nil || user == "" {
		return
	}
	p.owner = user == p.schema
	// ANY privileges do not apply uniformly to protected Oracle schemas.
	if !p.owner && (p.schema == "SYS" || p.schema == "AUDSYS") {
		return
	}
	grants := assessmentGrantNames(ctx, p.db, "SELECT PRIVILEGE FROM SESSION_PRIVS")
	p.create = grants["CREATE ANY TABLE"] || p.owner && grants["CREATE TABLE"]
	p.insert = p.owner || grants["INSERT ANY TABLE"]
	if p.create && p.insert {
		return
	}
	// Schema-scoped ANY grants are a distinct authorization source on
	// recent releases. A failed probe must not turn into a denial.
	var version string
	_ = p.db.QueryRowContext(ctx, `SELECT VERSION FROM PRODUCT_COMPONENT_VERSION WHERE PRODUCT LIKE 'Oracle%' AND ROWNUM=1`).Scan(&version)
	major, _ := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	if major >= 11 && major <= 21 {
		p.complete = grants != nil
		return
	}
	scoped := assessmentGrantNames(ctx, p.db, `SELECT PRIVILEGE FROM SESSION_SCHEMA_PRIVS WHERE "SCHEMA"=:1`, p.schema)
	p.create = p.create || scoped["CREATE ANY TABLE"]
	p.insert = p.insert || scoped["INSERT ANY TABLE"]
	p.complete = grants != nil && scoped != nil
}

func (p *oraclePermissions) CanCreate(ctx context.Context) PermissionResult {
	if ctx.Err() != nil {
		return permissionUnknown("目标建表权限核对已取消")
	}
	p.once.Do(func() { p.load(ctx) })
	if p.create {
		return permissionPassed("已确认 Oracle 目标 Schema 的建表授权，表空间配额需另行核实")
	}
	if !p.complete {
		return permissionUnknown("无法完整读取 Oracle 会话及目标 Schema 的建表授权")
	}
	if !p.owner {
		return permissionDenied("当前账号缺少跨 Schema 的 CREATE ANY TABLE 权限")
	}
	return permissionDenied("当前账号缺少目标 Schema 的建表权限")
}

func (p *oraclePermissions) CanWrite(ctx context.Context, op AssessmentWrite) PermissionResult {
	if ctx.Err() != nil {
		return permissionUnknown("目标写入权限核对已取消")
	}
	p.once.Do(func() { p.load(ctx) })
	if p.insert {
		return permissionPassed("已确认 Oracle 目标 Schema 的表写入权限")
	}
	if op.NewTable {
		return permissionUnknown("无法确认 Oracle 新表创建后的写入授权，旧表授权不适用")
	}
	return assessmentInsertGrant(ctx, p.db, p.schema, op,
		`SELECT COUNT(*) FROM ALL_TAB_PRIVS WHERE TABLE_SCHEMA=:1 AND TABLE_NAME=:2`+insertGrantees,
		`SELECT COLUMN_NAME FROM ALL_COL_PRIVS WHERE TABLE_SCHEMA=:1 AND TABLE_NAME=:2`+insertGrantees, p.complete)
}
