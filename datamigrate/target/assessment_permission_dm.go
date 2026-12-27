package target

import (
	"context"
	"database/sql"
	"maps"
	"strings"
	"sync"
)

// DM8 SESSION_PRIVS also returns role names and object grants without
// schema names. USER_SYS_PRIVS separates direct and PUBLIC system grants.
// Resolve other roles only if the account can read their system grants.
const dmUserPermissions = `SELECT PRIVILEGE FROM USER_SYS_PRIVS
 WHERE PRIVILEGE IN ('CREATE TABLE','INSERT TABLE','CREATE ANY TABLE','INSERT ANY TABLE')
 UNION ALL SELECT 'CHECK ROLES' FROM SESSION_ROLES WHERE ROLE <> 'PUBLIC'`

const dmRolePermissions = `SELECT PRIVILEGE FROM DBA_SYS_PRIVS
 WHERE GRANTEE IN (SELECT ROLE FROM SESSION_ROLES)
 AND PRIVILEGE IN ('CREATE TABLE','INSERT TABLE','CREATE ANY TABLE','INSERT ANY TABLE')`

const dmSchemaPermissions = `SELECT PRIVILEGE FROM USER_SCHEMA_PRIVS WHERE OWNER=?
 UNION ALL SELECT PRIVILEGE FROM ROLE_SCHEMA_PRIVS WHERE OWNER=? AND ROLE IN (SELECT ROLE FROM SESSION_ROLES)`

type dmPermissions struct {
	db                                            *sql.DB
	schema                                        string
	native                                        bool
	once                                          sync.Once
	owner, create, insert, schemaInsert, complete bool
}

func newDMPermissions(w Writer, db *sql.DB, schema string) AssessmentPermissions {
	_, native := w.(*DaMengNativeWriter)
	if !native {
		schema = strings.ToUpper(schema)
	}
	return &dmPermissions{db: db, schema: schema, native: native}
}

func (p *dmPermissions) load(ctx context.Context) {
	// The public view also works without SYS.SYSOBJECTS access. The PID
	// reflects AUTHORIZATION even if a principal owns several schemas.
	const ownerSQL = `SELECT CASE WHEN PID=SYS_CONTEXT('USERENV','CURRENT_USERID') THEN 1 ELSE 0 END FROM SYS.VSYSOBJSCHEMAS WHERE NAME=?`
	ownerKnown := p.db.QueryRowContext(ctx, ownerSQL, p.schema).Scan(&p.owner) == nil
	grants := assessmentGrantNames(ctx, p.db, dmUserPermissions)
	complete := ownerKnown && grants != nil
	if grants["CHECK ROLES"] {
		roles := assessmentGrantNames(ctx, p.db, dmRolePermissions)
		maps.Copy(grants, roles)
		// Session roles need not include transitively granted roles. Missing
		// direct grants alone cannot prove denial for such a user.
		complete = false
	}
	p.create = grants["CREATE ANY TABLE"] || p.owner && grants["CREATE TABLE"]
	p.insert = grants["INSERT ANY TABLE"] || p.owner && grants["INSERT TABLE"]
	if p.create && p.insert {
		return
	}
	scoped := assessmentGrantNames(ctx, p.db, dmSchemaPermissions, p.schema, p.schema)
	p.create = p.create || scoped["CREATE ANY TABLE"]
	p.schemaInsert = scoped["INSERT"] || scoped["INSERT ANY TABLE"]
	p.complete = complete && scoped != nil
}

func (p *dmPermissions) CanCreate(ctx context.Context) PermissionResult {
	if ctx.Err() != nil {
		return permissionUnknown("目标建表权限核对已取消")
	}
	p.once.Do(func() { p.load(ctx) })
	if p.create {
		return permissionPassed("已确认达梦目标模式的建表权限")
	}
	if !p.complete {
		return permissionUnknown("无法完整核实达梦目标模式的归属、角色或建表授权")
	}
	if !p.owner {
		return permissionDenied("当前账号缺少跨模式的 CREATE ANY TABLE 权限")
	}
	return permissionDenied("当前账号缺少目标模式的建表权限")
}

func (p *dmPermissions) CanWrite(ctx context.Context, op AssessmentWrite) PermissionResult {
	if ctx.Err() != nil {
		return permissionUnknown("目标写入权限核对已取消")
	}
	p.once.Do(func() { p.load(ctx) })
	// DM8 allows SET IDENTITY_INSERT even without an object grant. The
	// INSERT itself requires coverage of all written columns, including ID.
	if p.insert || p.schemaInsert && op.NewTable {
		return permissionPassed("已确认达梦目标模式的表写入权限")
	}
	if op.NewTable {
		return permissionUnknown("无法确认达梦新表创建后的写入授权，旧表授权不适用")
	}
	if !p.native {
		op.Table = strings.ToUpper(op.Table)
		cols := make([]string, len(op.Columns))
		for i, col := range op.Columns {
			cols[i] = strings.ToUpper(col)
		}
		op.Columns = cols
	}
	// OFF excludes this object from a schema-wide grant. Independent
	// INSERT grants for the actual table/columns may still apply.
	if p.schemaInsert {
		const exceptions = `SELECT COUNT(*) FROM ALL_TAB_PRIVS WHERE OWNER=? AND TABLE_NAME=? AND PRIVILEGE='INSERT OFF'` + activeGrantees
		var off int
		if p.db.QueryRowContext(ctx, exceptions, p.schema, op.Table).Scan(&off) != nil {
			return permissionUnknown("无法核实目标表是否存在 INSERT OFF 授权例外")
		}
		if off == 0 {
			return permissionPassed("已确认达梦模式写入授权且目标表未被排除")
		}
	}
	return assessmentInsertGrant(ctx, p.db, p.schema, op,
		`SELECT COUNT(*) FROM ALL_TAB_PRIVS WHERE OWNER=? AND TABLE_NAME=?`+insertGrantees,
		`SELECT COLUMN_NAME FROM ALL_COL_PRIVS WHERE TABLE_SCHEMA=? AND TABLE_NAME=?`+insertGrantees, p.complete)
}
