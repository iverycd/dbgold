package target

import "context"

// AssessmentPermissions is scoped to one read-only assessment and one target
// schema. Do not keep authorization snapshots on the reusable writer.
type AssessmentPermissions interface {
	CanCreate(context.Context) PermissionResult
	CanWrite(context.Context, AssessmentWrite) PermissionResult
}

// Some engines also permit CREATE on specific table names. Only use this
// fallback when a complete snapshot found no schema-wide CREATE.
type AssessmentTableCreator interface {
	TableScopedCreate() bool
	CanCreateTable(string) PermissionResult
}

// AssessmentWrite describes the operation at load time. In particular, the
// permissions of a table being replaced need not apply to the new table.
type AssessmentWrite struct {
	Table                  string
	Columns                []string
	NewTable               bool
	ChangeOwnerBeforeWrite bool
	Identity               bool
}

// PermissionResult distinguishes a verified denial from incomplete evidence.
// Reasons are safe for reports: never include driver text or raw grants.
type PermissionResult struct {
	Status, Reason string
}

func permissionPassed(reason string) PermissionResult  { return PermissionResult{"passed", reason} }
func permissionDenied(reason string) PermissionResult  { return PermissionResult{"blocked", reason} }
func permissionUnknown(reason string) PermissionResult { return PermissionResult{"unchecked", reason} }

func NewAssessmentPermissions(w Writer, schema string) AssessmentPermissions {
	if p, ok := w.(AssessmentPermissions); ok {
		return p
	}
	if ow, ok := w.(*OscarWriter); ok {
		return newOscarPermissions(ow, schema)
	}
	a, err := repairAccess(w)
	if err == nil && a.db != nil {
		switch a.family {
		case "postgres":
			return newPGPermissions(w, a.db, schema)
		case "sqlserver":
			return newSQLServerPermissions(a.db, schema)
		case "mysql":
			return &mysqlPermissions{db: a.db, schema: schema}
		case "oracle":
			return newOraclePermissions(a.db, schema)
		case "dameng":
			return newDMPermissions(w, a.db, schema)
		case "xugu":
			return newXuguPermissions(a.db, schema)
		}
	}
	return unavailablePermissions{}
}

type unavailablePermissions struct{}

func (unavailablePermissions) CanCreate(context.Context) PermissionResult {
	return permissionUnknown("当前驱动无法只读核实目标 Schema 的建表权限")
}
func (unavailablePermissions) CanWrite(context.Context, AssessmentWrite) PermissionResult {
	return permissionUnknown("当前驱动无法只读核实目标表的写入权限")
}
