package target

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/sqlsyntax"
)

type mysqlPermissions struct {
	db                           *sql.DB
	schema                       string
	loaded, valid, fold, partial bool
	observedGlobal, tableCreate  bool
	global, revoked, database    mysqlAccess
	databaseScope                string
	tables                       map[string]*mysqlAccess
}

type mysqlAccess struct {
	create, insert bool
	columns        map[string]bool
}

func (p *mysqlPermissions) CanCreate(ctx context.Context) PermissionResult {
	if !p.load(ctx) {
		return permissionUnknown("无法完整核对 MySQL 当前会话的授权、角色或库级撤权")
	}
	if p.database.create || p.global.create && !p.revoked.create {
		return permissionPassed("已确认当前账号在目标数据库的 CREATE 权限")
	}
	if p.TableScopedCreate() {
		return permissionUnknown("仅发现指定对象的 CREATE 授权，需按实际目标表名核实")
	}
	return permissionDenied("当前账号在目标数据库缺少 CREATE 权限")
}

func (p *mysqlPermissions) TableScopedCreate() bool {
	return p.valid && p.tableCreate && !p.database.create && (!p.global.create || p.revoked.create)
}

func (p *mysqlPermissions) CanCreateTable(name string) PermissionResult {
	if !p.valid {
		return permissionUnknown("无法完整读取 MySQL 的表级建表授权")
	}
	if t := p.tables[p.key(name)]; p.database.create || p.global.create && !p.revoked.create || t != nil && t.create {
		return permissionPassed("已核实目标表名对应的 CREATE 权限")
	}
	return permissionDenied("当前账号在此目标表名上缺少 CREATE 权限")
}

func (p *mysqlPermissions) CanWrite(ctx context.Context, write AssessmentWrite) PermissionResult {
	if !p.load(ctx) {
		return permissionUnknown("无法完整核对 MySQL 当前会话的授权、角色或库级撤权")
	}
	t := p.tables[p.key(write.Table)]
	if p.database.insert || p.global.insert && !p.revoked.insert || t != nil && t.insert {
		return permissionPassed("目标表的有效授权包含 INSERT")
	}
	if t != nil && len(t.columns) != 0 {
		if len(write.Columns) == 0 {
			return permissionUnknown("存在列级 INSERT 授权，缺少实际写入列清单")
		}
		for _, col := range write.Columns {
			if !t.columns[strings.ToLower(col)] {
				return permissionDenied("目标表部分写入列缺少 INSERT 权限")
			}
		}
		return permissionPassed("已确认全部写入列的 INSERT 权限")
	}
	return permissionDenied("当前账号在目标表缺少 INSERT 权限")
}

func (p *mysqlPermissions) key(name string) string {
	if p.fold {
		return strings.ToLower(name)
	}
	return name
}

// Read active roles and effective grants on the same session. Never change
// roles, and never retain the SHOW GRANTS text (it can include account data).
func (p *mysqlPermissions) load(ctx context.Context) bool {
	if p.loaded || ctx.Err() != nil {
		return p.valid && ctx.Err() == nil
	}
	p.loaded = true
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close()
	var version string
	var fold int
	if conn.QueryRowContext(ctx, "SELECT VERSION(), @@lower_case_table_names").Scan(&version, &fold) != nil {
		return false
	}
	v, err := dialect.ParseNativeMySQLVersion(version)
	if err != nil {
		return false
	}
	p.fold = fold != 0
	if v.AtLeast(8, 0, 16) && conn.QueryRowContext(ctx, "SELECT @@partial_revokes").Scan(&p.partial) != nil {
		return false
	}
	query := "SHOW GRANTS"
	if v.Major >= 8 {
		var active string
		if conn.QueryRowContext(ctx, "SELECT CURRENT_ROLE()").Scan(&active) != nil {
			return false
		}
		if active != "NONE" {
			roles, err := mysqlActiveRoleNames(ctx, conn)
			if err != nil || len(roles) == 0 {
				return false
			}
			query += " FOR CURRENT_USER USING " + strings.Join(roles, ", ")
		}
	}
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return false
	}
	defer rows.Close()
	p.tables = make(map[string]*mysqlAccess)
	for rows.Next() {
		var grant string
		if rows.Scan(&grant) != nil || !p.readGrant(grant) {
			return false
		}
	}
	p.valid = p.observedGlobal && rows.Err() == nil && ctx.Err() == nil
	return p.valid
}

func mysqlActiveRoleNames(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT ROLE_NAME, ROLE_HOST FROM information_schema.ENABLED_ROLES")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var roles []string
	for rows.Next() {
		var name, host string
		if err := rows.Scan(&name, &host); err != nil {
			return nil, err
		}
		roles = append(roles, sqlsyntax.QuoteIdent(name)+"@"+sqlsyntax.QuoteIdent(host))
	}
	return roles, rows.Err()
}

// With partial_revokes disabled, database-level grants (only) use LIKE
// patterns. If two patterns apply, SHOW GRANTS cannot establish their priority.
func (p *mysqlPermissions) matchesDatabase(scope string) bool {
	if p.partial {
		return p.key(scope) == p.key(p.schema)
	}
	var expr strings.Builder
	expr.WriteString("(?s)^")
	escape := false
	for _, ch := range p.key(scope) {
		switch {
		case escape:
			expr.WriteString(regexp.QuoteMeta(string(ch)))
			escape = false
		case ch == '\\':
			escape = true
		case ch == '%':
			expr.WriteString(".*")
		case ch == '_':
			expr.WriteString(".")
		default:
			expr.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	if escape {
		expr.WriteString(`\\`)
	}
	matched, _ := regexp.MatchString(expr.String()+"$", p.key(p.schema))
	return matched
}

func (p *mysqlPermissions) readGrant(raw string) bool {
	ts, err := repairMySQLTokens(raw)
	if err != nil || len(ts) < 3 {
		return false
	}
	revoke := ts[0].value == "REVOKE"
	if !revoke && ts[0].value != "GRANT" {
		return false
	}
	on := slices.IndexFunc(ts, func(t repairMySQLToken) bool { return t.kind == 'w' && t.value == "ON" && t.depth == 0 })
	if on < 0 {
		// A role assignment is not an object grant.
		return !revoke && ts[2].value == "@"
	}
	if on < 2 || len(ts) <= on+5 {
		return false
	}
	privs, scope := ts[1:on], ts[on+1:]
	if scope[0].kind == 'w' && (scope[0].value == "PROCEDURE" || scope[0].value == "FUNCTION") || privs[0].value == "PROXY" {
		return true
	}
	if scope[1].value != "." || !revoke && scope[3].value != "TO" || revoke && scope[3].value != "FROM" {
		return false
	}
	var dest *mysqlAccess
	schema, table := scope[0], scope[2]
	switch {
	case schema.kind == 'p' && schema.value == "*":
		if revoke || table.kind != 'p' || table.value != "*" {
			return false
		}
		dest = &p.global
		p.observedGlobal = true
	case table.kind == 'p' && table.value == "*":
		if !p.matchesDatabase(schema.value) {
			return true
		}
		if revoke {
			dest = &p.revoked
		} else {
			if p.databaseScope != "" && p.databaseScope != schema.value {
				return false
			}
			p.databaseScope = schema.value
			dest = &p.database
		}
	default:
		if revoke {
			return false
		}
		if p.key(schema.value) != p.key(p.schema) {
			return true
		}
		name := p.key(table.value)
		if p.tables[name] == nil {
			p.tables[name] = &mysqlAccess{}
		}
		dest = p.tables[name]
	}
	for len(privs) > 0 {
		end := slices.IndexFunc(privs, func(t repairMySQLToken) bool { return t.depth == 0 && t.kind == 'p' && t.value == "," })
		if end < 0 {
			end = len(privs)
		}
		part := privs[:end]
		if len(part) == 0 {
			return false
		}
		switch {
		case len(part) == 2 && part[0].value == "ALL" && part[1].value == "PRIVILEGES":
			dest.create, dest.insert = true, true
		case len(part) == 1 && part[0].value == "CREATE":
			dest.create = true
		case len(part) == 1 && part[0].value == "INSERT":
			dest.insert = true
		case part[0].value == "INSERT":
			if len(part) < 4 || len(part)%2 != 0 || part[1].value != "(" || part[len(part)-1].value != ")" || table.kind == 'p' {
				return false
			}
			if dest.columns == nil {
				dest.columns = map[string]bool{}
			}
			for i, c := range part[2 : len(part)-1] {
				if i%2 == 1 {
					if c.value != "," {
						return false
					}
				} else if c.kind == 'q' || c.kind == 'w' {
					dest.columns[strings.ToLower(c.value)] = true
				} else {
					return false
				}
			}
		}
		privs = privs[min(len(privs), end+1):]
	}
	if table.kind != 'p' && dest.create {
		p.tableCreate = true
	}
	return true
}
