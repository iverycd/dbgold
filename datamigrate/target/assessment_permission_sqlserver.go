package target

import (
	"context"
	"database/sql"
	"slices"
)

type sqlServerPermissions struct {
	db       *sql.DB
	schema   string
	newTable *sqlServerWriteGrants
}

func newSQLServerPermissions(db *sql.DB, schema string) AssessmentPermissions {
	return &sqlServerPermissions{db: db, schema: schema}
}

// HAS_PERMS_BY_NAME returns NULL for an indeterminate result. Keep the
// operands separate so a confirmed denial still wins over a missing value.
func (p *sqlServerPermissions) CanCreate(ctx context.Context) PermissionResult {
	var create, alter sql.NullBool
	err := p.db.QueryRowContext(ctx, `SELECT HAS_PERMS_BY_NAME(DB_NAME(), 'DATABASE', 'CREATE TABLE'),
 HAS_PERMS_BY_NAME(@p1, 'SCHEMA', 'ALTER')`, p.schema).Scan(&create, &alter)
	switch {
	case err != nil:
		return permissionUnknown("无法读取 SQL Server 数据库及 Schema 的有效建表权限")
	case create.Valid && !create.Bool:
		return permissionDenied("当前账号缺少目标数据库的 CREATE TABLE 权限")
	case alter.Valid && !alter.Bool:
		return permissionDenied("当前账号缺少目标 Schema 的 ALTER 权限")
	case !create.Valid || !alter.Valid:
		return permissionUnknown("无法同时确认目标数据库的 CREATE TABLE 和 Schema 的 ALTER 权限")
	default:
		return permissionPassed("已核实目标数据库的 CREATE TABLE 和 Schema 的 ALTER 权限")
	}
}

type sqlServerWriteGrants struct {
	insert, alter, owner sql.NullBool
}

func (p *sqlServerPermissions) CanWrite(ctx context.Context, op AssessmentWrite) PermissionResult {
	var g sqlServerWriteGrants
	if op.NewTable {
		// The old object's grants do not survive replacement. Only inherited
		// permissions on the intended schema can be checked before CREATE.
		if p.newTable == nil {
			err := p.db.QueryRowContext(ctx, `SELECT HAS_PERMS_BY_NAME(s.name, 'SCHEMA', 'INSERT'),
 HAS_PERMS_BY_NAME(s.name, 'SCHEMA', 'ALTER'), CASE WHEN s.principal_id=USER_ID() THEN 1 ELSE 0 END
 FROM sys.schemas s WHERE s.name=@p1`, p.schema).Scan(&g.insert, &g.alter, &g.owner)
			if err != nil {
				return permissionUnknown("无法读取新表所在 Schema 的有效写入权限")
			}
			p.newTable = &g
		}
		g = *p.newTable
	} else {
		// On append the source may not have needed a CREATE plan. Use the
		// actual identity column and only require ALTER if it is being loaded.
		var identity sql.NullString
		err := p.db.QueryRowContext(ctx, `SELECT
 HAS_PERMS_BY_NAME(QUOTENAME(s.name)+'.'+QUOTENAME(t.name), 'OBJECT', 'INSERT'),
 HAS_PERMS_BY_NAME(QUOTENAME(s.name)+'.'+QUOTENAME(t.name), 'OBJECT', 'ALTER'),
 CASE WHEN COALESCE(t.principal_id,s.principal_id)=USER_ID() THEN 1 ELSE 0 END, i.name
 FROM sys.tables t JOIN sys.schemas s ON s.schema_id=t.schema_id
 LEFT JOIN sys.identity_columns i ON i.object_id=t.object_id
 WHERE s.name=@p1 AND t.name=@p2`, p.schema, op.Table).Scan(&g.insert, &g.alter, &g.owner, &identity)
		if err != nil {
			return permissionUnknown("无法定位目标表或读取其有效写入权限")
		}
		if identity.Valid && slices.Contains(op.Columns, identity.String) {
			op.Identity = true
		}
	}
	if !op.NewTable && g.insert.Valid && !g.insert.Bool {
		return permissionDenied("当前账号缺少目标表的 INSERT 权限")
	}
	if op.Identity && !g.alter.Bool && !g.owner.Bool {
		if !op.NewTable && g.alter.Valid && g.owner.Valid {
			return permissionDenied("显式写入自增列需要 IDENTITY_INSERT，当前账号不是表属主且缺少 ALTER 权限")
		}
		return permissionUnknown("无法确认 IDENTITY_INSERT 所需的表属主身份或 ALTER 权限")
	}
	if !g.insert.Bool {
		if op.NewTable {
			return permissionUnknown("无法通过 Schema 的有效授权确认新表的 INSERT 权限")
		}
		return permissionUnknown("无法确认目标表的有效 INSERT 权限")
	}
	return permissionPassed("已核实 SQL Server 目标写入所需权限")
}
