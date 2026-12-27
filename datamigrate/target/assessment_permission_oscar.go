package target

import (
	"context"
	"errors"
	"sync"
)

// Oscar uses the JDBC bridge, not database/sql. Limit the native catalog
// lookup to the exact mapped object, including quoted schema spelling.
func (w *OscarWriter) assessmentTableExists(ctx context.Context, schema, table string) (bool, error) {
	owner, err := oscarPartitionLiteral(schema)
	if err != nil {
		return false, err
	}
	name, err := oscarPartitionLiteral(table)
	if err != nil {
		return false, err
	}
	rows, err := w.partitionQuery(ctx, `SELECT c.RELKIND FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 WHERE n.NSPNAME=`+owner+` AND c.RELNAME=`+name)
	if err != nil {
		return false, errors.New("无法读取神通目标表目录")
	}
	if len(rows) == 0 {
		return false, nil
	}
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != "r" && rows[0][0] != "f" {
		return false, errors.New("无法唯一确认神通目标对象为普通表或水平分区表")
	}
	return true, nil
}

type oscarPermissions struct {
	w                                    *OscarWriter
	schema                               string
	once                                 sync.Once
	schemaCheck, tableCheck, columnCheck bool
}

func newOscarPermissions(w *OscarWriter, schema string) AssessmentPermissions {
	return &oscarPermissions{w: w, schema: schema}
}

// Only call a permission function if the target publishes it in its system
// namespace. Never resolve a same-named routine from the application's schema.
const oscarPermissionFunctions = `SELECT DISTINCT p.PRONAME FROM INFO_SCHEM.V_SYS_PROC p
 JOIN INFO_SCHEM.V_SYS_NAMESPACE n ON n.OID=p.PRONAMESPACE
 WHERE n.NSPNAME='INFO_SCHEM' AND p.PRONAME IN ('HAS_SCHEMA_PRIVILEGE','HAS_TABLE_PRIVILEGE','HAS_COLUMN_PRIVILEGE')`

func (p *oscarPermissions) probe(ctx context.Context) {
	rows, err := p.w.partitionQuery(ctx, oscarPermissionFunctions)
	if err != nil {
		return
	}
	for _, row := range rows {
		if len(row) == 1 {
			switch row[0] {
			case "HAS_SCHEMA_PRIVILEGE":
				p.schemaCheck = true
			case "HAS_TABLE_PRIVILEGE":
				p.tableCheck = true
			case "HAS_COLUMN_PRIVILEGE":
				p.columnCheck = true
			}
		}
	}
}

func (p *oscarPermissions) check(ctx context.Context, query string) (bool, bool) {
	rows, err := p.w.partitionQuery(ctx, query)
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 {
		return false, false
	}
	allowed, known := rows[0][0].(bool)
	return allowed, known
}

func (p *oscarPermissions) CanCreate(ctx context.Context) PermissionResult {
	p.once.Do(func() { p.probe(ctx) })
	owner, err := oscarPartitionLiteral(p.schema)
	if p.schemaCheck && err == nil {
		if allowed, known := p.check(ctx, `SELECT INFO_SCHEM.HAS_SCHEMA_PRIVILEGE(n.OID,'CREATE')
 FROM INFO_SCHEM.V_SYS_NAMESPACE n WHERE n.NSPNAME=`+owner); known {
			if allowed {
				return permissionPassed("已核实神通目标模式的 CREATE 权限")
			}
			return permissionDenied("当前账号缺少神通目标模式的 CREATE 权限")
		}
	}
	return permissionUnknown("神通系统目录未能确认目标模式的有效建表权限")
}

func (p *oscarPermissions) CanWrite(ctx context.Context, op AssessmentWrite) PermissionResult {
	if op.NewTable {
		// Neither an existing grant nor schema CREATE identifies the future
		// owner and the permissions in force when the first batch is sent.
		return permissionUnknown("神通目录无法确认新表创建后的属主和 INSERT 权限")
	}
	owner, err := oscarPartitionLiteral(p.schema)
	name, nameErr := oscarPartitionLiteral(op.Table)
	if err != nil || nameErr != nil {
		return permissionUnknown("无法在神通目录中准确定位目标模式和表")
	}
	p.once.Do(func() { p.probe(ctx) })
	var tableKnown bool
	if p.tableCheck {
		allowed, known := p.check(ctx, `SELECT INFO_SCHEM.HAS_TABLE_PRIVILEGE(c.OID,'INSERT')
 FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 WHERE c.RELKIND IN ('r','f') AND n.NSPNAME=`+owner+` AND c.RELNAME=`+name)
		if known && allowed {
			return permissionPassed("已核实神通目标表的 INSERT 权限")
		}
		tableKnown = known
	}
	// oscarJDBC8 4.1.133 exposes V_SYS_COLUMN_PRIVILEGES. A table grant
	// reported by JDBC may cover only some columns. Missing grants may also
	// be inherited via roles, so absence here is not evidence of denial.
	if len(op.Columns) == 0 {
		return permissionUnknown("无法确认神通目标表的有效 INSERT 权限或实际写入列")
	}
	if p.columnCheck {
		if allowed, known := p.checkColumns(ctx, owner, name, op.Columns); known {
			if allowed {
				return permissionPassed("已核实神通全部写入列的有效 INSERT 权限")
			}
			if tableKnown {
				return permissionDenied("神通目标表及部分实际写入列缺少 INSERT 权限")
			}
		}
	}
	rows, err := p.w.partitionQuery(ctx, `SELECT DISTINCT COLUMN_NAME FROM V_SYS_COLUMN_PRIVILEGES
 WHERE TABLE_SCHEM=`+owner+` AND TABLE_NAME=`+name+` AND GRANTEE=CURRENT_USER AND PRIVILEGE='INSERT'`)
	if err != nil {
		return permissionUnknown("无法读取神通目标列的 INSERT 授权")
	}
	granted := make(map[string]bool, len(rows))
	for _, row := range rows {
		if len(row) != 1 {
			return permissionUnknown("神通目标列授权目录返回格式异常")
		}
		col, err := oscarPartitionString(row[0])
		if err != nil || col == "" {
			return permissionUnknown("无法确认神通授权对应的目标列名")
		}
		granted[col] = true
	}
	for _, col := range op.Columns {
		if !granted[col] {
			return permissionUnknown("神通目录未能确认全部写入列的 INSERT 权限及角色授权")
		}
	}
	return permissionPassed("已核实神通全部写入列的 INSERT 授权")
}

// A negative result needs both a table-level denial and a complete set of
// effective column results. Raw grants alone cannot exclude role privileges.
func (p *oscarPermissions) checkColumns(ctx context.Context, owner, table string, columns []string) (bool, bool) {
	rows, err := p.w.partitionQuery(ctx, `SELECT v.COLUMN_NAME,INFO_SCHEM.HAS_COLUMN_PRIVILEGE(c.OID,v.COLUMN_NAME,'INSERT')
 FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 JOIN INFO_SCHEM.V_SYS_COLUMNS v ON v.TABLE_SCHEM=n.NSPNAME AND v.TABLE_NAME=c.RELNAME
 WHERE c.RELKIND IN ('r','f') AND n.NSPNAME=`+owner+` AND c.RELNAME=`+table+` AND v.ORDINAL_POSITION>0`)
	if err != nil {
		return false, false
	}
	results := make(map[string]bool, len(rows))
	for _, row := range rows {
		if len(row) != 2 {
			return false, false
		}
		name, err := oscarPartitionString(row[0])
		granted, ok := row[1].(bool)
		if _, duplicate := results[name]; duplicate || err != nil || name == "" || !ok {
			return false, false
		}
		results[name] = granted
	}
	allowed := true
	for _, name := range columns {
		granted, known := results[name]
		if !known {
			return false, false
		}
		allowed = allowed && granted
	}
	return allowed, true
}
