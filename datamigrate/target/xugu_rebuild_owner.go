package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"
)

// A DBA session can inspect both the authenticated login and the effective
// principal. USERENV('SESSION_USERID') only returns the effective user on V12.
const xuguRebuildLoginSQL = `SELECT COUNT(*), MIN(USER_ID), MIN(USER_NAME), MIN(CURR_USER_ID)
 FROM DBA_SESSIONS WHERE DB_ID=CURRENT_DB_ID AND SESSION_ID=CAST(USERENV('SESSIONID') AS INTEGER)`

const xuguRebuildSchemaOwnerSQL = `SELECT s.DB_ID, s.SCHEMA_ID, s.SCHEMA_NAME, s.USER_ID, u.USER_NAME,
 CASE WHEN u.IS_ROLE=FALSE AND u.LOCKED=FALSE AND u.EXPIRED=FALSE
 AND (u.START_TIME IS NULL OR u.START_TIME<=CURRENT_TIMESTAMP)
 AND (u.UNTIL_TIME IS NULL OR u.UNTIL_TIME>CURRENT_TIMESTAMP)
 THEN TRUE ELSE FALSE END
 FROM DBA_SCHEMAS s JOIN DBA_USERS u ON u.DB_ID=s.DB_ID AND u.USER_ID=s.USER_ID
 WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=?`

type xuguRebuildOwnership struct {
	ownerName, loginName string
	loginID              int64
}

func (v XuguRebuildView) ownership() xuguRebuildOwnership {
	return xuguRebuildOwnership{ownerName: v.OwnerName, loginName: v.LoginName, loginID: v.LoginID}
}

// A qualified XuGu CREATE VIEW issued by SYSDBA assigns the owning schema's
// user ID. Permit this path only when it reproduces the original view owner.
func (w *XuguWriter) readXuguRebuildOwnership(ctx context.Context, db xuguRebuildQueryer, obj XuguRebuildObject, ownerID, currentUser int64) (xuguRebuildOwnership, error) {
	if ownerID > 0 && ownerID == currentUser {
		return xuguRebuildOwnership{}, nil
	}
	var count int
	var loginID, effectiveID sql.NullInt64
	var loginName sql.NullString
	if err := db.QueryRowContext(ctx, xuguRebuildLoginSQL).Scan(&count, &loginID, &loginName, &effectiveID); err != nil {
		return xuguRebuildOwnership{}, fmt.Errorf("虚谷视图 %s.%s 的属主 ID 为 %d，执行用户 ID 为 %d，无法核实登录身份: %w",
			obj.Schema, obj.Name, ownerID, currentUser, err)
	}
	if count != 1 || !loginID.Valid || loginID.Int64 <= 0 || !loginName.Valid || loginName.String != "SYSDBA" ||
		!effectiveID.Valid || effectiveID.Int64 != loginID.Int64 || currentUser != loginID.Int64 {
		return xuguRebuildOwnership{}, fmt.Errorf("虚谷视图 %s.%s 的属主 ID 为 %d，执行用户 ID 为 %d，需要以 SYSDBA 身份登录并执行",
			obj.Schema, obj.Name, ownerID, currentUser)
	}
	var dbID, schemaID, schemaOwner int64
	var schema, ownerName string
	var available sql.NullBool
	if err := db.QueryRowContext(ctx, xuguRebuildSchemaOwnerSQL, w.schema).
		Scan(&dbID, &schemaID, &schema, &schemaOwner, &ownerName, &available); err != nil {
		return xuguRebuildOwnership{}, fmt.Errorf("无法核实虚谷视图 %s.%s 所在模式的属主: %w", obj.Schema, obj.Name, err)
	}
	if dbID != obj.DBID || schemaID != obj.SchemaID || schema != obj.Schema || ownerID <= 0 || schemaOwner != ownerID {
		return xuguRebuildOwnership{}, fmt.Errorf("虚谷视图 %s.%s 的属主 ID 为 %d，与模式属主 ID %d 不一致",
			obj.Schema, obj.Name, ownerID, schemaOwner)
	}
	if !available.Valid || !available.Bool || ownerName == "" || !utf8.ValidString(ownerName) || strings.ContainsRune(ownerName, 0) {
		return xuguRebuildOwnership{}, fmt.Errorf("虚谷视图 %s.%s 的原属主 %q 不可用", obj.Schema, obj.Name, ownerName)
	}
	return xuguRebuildOwnership{ownerName: ownerName, loginName: loginName.String, loginID: loginID.Int64}, nil
}
