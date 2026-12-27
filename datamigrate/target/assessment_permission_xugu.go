package target

import (
	"context"
	"database/sql"
	"sync"
)

// XuGu 权限管理 §3.2: TABLE is object type 5. The object ID is zero
// for database grants, -schemaID for schema grants and +tableID for a
// specific table. The same bit can mean different things at different levels.
const (
	xuguInsert    = 0x04
	xuguCreate    = 0x80
	xuguCreateAny = 0x100
	xuguDBA       = 0x7fffff
)

type xuguPermissions struct {
	db                              *sql.DB
	schema                          string
	once                            sync.Once
	userID                          int64
	owner, create, insert, complete bool
}

func newXuguPermissions(db *sql.DB, schema string) AssessmentPermissions {
	return &xuguPermissions{db: db, schema: schema}
}

const xuguPermissionScope = `SELECT SCHEMA_ID, USER_ID, CURRENT_USERID, IS_SYS_DBA()
 FROM ALL_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=?`

func (p *xuguPermissions) load(ctx context.Context) {
	var schemaID, owner, user int64
	var admin bool
	err := p.db.QueryRowContext(ctx, xuguPermissionScope, p.schema).Scan(&schemaID, &owner, &user, &admin)
	if err != nil || schemaID <= 0 || owner <= 0 || user <= 0 {
		return
	}
	p.userID, p.owner = user, user == owner
	if admin {
		p.create, p.insert = true, true
		return
	}
	mask, complete := p.grants(ctx, -schemaID)
	p.complete = complete
	p.create = mask&xuguCreateAny != 0 || p.owner && mask&xuguCreate != 0
	p.insert = mask&xuguInsert != 0
}

// A restricted ALL_ACLS view can supply positive evidence but cannot
// establish that a privilege is missing, particularly for inherited roles.
func (p *xuguPermissions) grants(ctx context.Context, id int64) (int64, bool) {
	const full = `SELECT OBJECT_TYPE, OBJECT_ID, AUTHORITY FROM SYS_ACLS
 WHERE DB_ID=CURRENT_DB_ID AND (GRANTEE_ID=CURRENT_USERID OR GRANTEE_ID IN
 (SELECT ROLE_ID FROM SYS_ROLE_MEMBERS WHERE DB_ID=CURRENT_DB_ID AND USER_ID=CURRENT_USERID))`
	const visible = `SELECT OBJECT_TYPE, OBJECT_ID, AUTHORITY FROM ALL_ACLS
 WHERE DB_ID=CURRENT_DB_ID AND (GRANTEE_ID=CURRENT_USERID OR IS_ROLE_MEMBER(GRANTEE_ID,CURRENT_USERID))`
	filter := ` AND OBJECT_TYPE=5 AND OBJECT_ID=?`
	if id < 0 {
		filter = ` AND ((OBJECT_TYPE=5 AND OBJECT_ID IN (0,?)) OR (OBJECT_TYPE=0 AND OBJECT_ID=0))`
	}
	// If a restricted account could not read SYS_ACLS at schema scope,
	// do not repeat that failed query for every selected table.
	var rows *sql.Rows
	var err error
	if id < 0 || p.complete {
		rows, err = p.db.QueryContext(ctx, full+filter, id)
	}
	complete := err == nil && rows != nil
	if !complete {
		rows, err = p.db.QueryContext(ctx, visible+filter, id)
	}
	if err != nil {
		return 0, false
	}
	defer rows.Close()
	var mask int64
	for rows.Next() {
		var kind, object, bits int64
		if rows.Scan(&kind, &object, &bits) != nil || bits < 0 {
			return 0, false
		}
		if kind == 0 && object == 0 && id < 0 {
			if bits&xuguDBA == xuguDBA {
				mask |= xuguCreateAny | xuguInsert
			}
		} else if kind == 5 && (object == id || id < 0 && object == 0) {
			mask |= bits
		} else {
			return 0, false
		}
	}
	if rows.Err() != nil || ctx.Err() != nil {
		return 0, false
	}
	return mask, complete
}

func (p *xuguPermissions) CanCreate(ctx context.Context) PermissionResult {
	p.once.Do(func() { p.load(ctx) })
	if p.create {
		return permissionPassed("已核实虚谷目标模式的建表授权")
	}
	if !p.complete {
		return permissionUnknown("无法完整读取虚谷模式属主、建表授权和角色信息")
	}
	return permissionDenied("当前账号缺少虚谷目标模式的建表权限")
}

func (p *xuguPermissions) CanWrite(ctx context.Context, op AssessmentWrite) PermissionResult {
	p.once.Do(func() { p.load(ctx) })
	if p.userID == 0 {
		return permissionUnknown("无法确认虚谷执行用户或目标模式属主")
	}
	if op.NewTable {
		if p.insert || p.owner && !op.ChangeOwnerBeforeWrite {
			return permissionPassed("已按虚谷新表属主或目标模式授权核实写入权限")
		}
		return permissionUnknown("无法确认虚谷新表创建后的 INSERT 权限，旧表授权不适用")
	}
	// A table may disable INSERT independently of a user's grants.
	const query = `SELECT t.TABLE_ID, t.USER_ID, t.ACL_MASK` + xuguTableCatalog + xuguTableFilter
	var tableID, owner, mask int64
	err := p.db.QueryRowContext(ctx, query, p.schema, op.Table).Scan(&tableID, &owner, &mask)
	if err != nil || tableID <= 0 || owner <= 0 {
		return permissionUnknown("无法确认虚谷目标表的属主和操作权限")
	}
	if mask&xuguInsert == 0 {
		return permissionUnknown("虚谷目标表的操作权限掩码未确认允许 INSERT")
	}
	if p.insert || owner == p.userID {
		return permissionPassed("已按虚谷表属主或目标模式授权核实写入权限")
	}
	// XuGu column grants cover SELECT and UPDATE only.
	grants, complete := p.grants(ctx, tableID)
	if grants&xuguInsert != 0 {
		return permissionPassed("已核实虚谷目标表的 INSERT 授权")
	}
	if !p.complete || !complete {
		return permissionUnknown("无法完整核实虚谷目标表的 INSERT 授权和角色信息")
	}
	return permissionDenied("当前账号缺少虚谷目标表的 INSERT 权限")
}
