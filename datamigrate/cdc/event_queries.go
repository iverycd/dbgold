package cdc

import (
	"fmt"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
)

type queryKind uint8

const (
	queryBegin queryKind = iota + 1
	queryCommit
	queryRollback
	querySavepoint
	queryRelease
	queryRollbackTo
	queryDDL
	queryOtherDDL
)

type binlogQuery struct {
	kind      queryKind
	savepoint string
}

// DDLRequiresDataReview identifies DDL which can remove, replace or move
// rows without changing the table's visible column definitions. A matching
// schema digest alone cannot authorize skipping such a binlog event.
func DDLRequiresDataReview(query string) bool {
	stmt, err := parser.New().ParseOneStmt(queryBody(query), "utf8mb4", "utf8mb4_bin")
	if err != nil {
		return true
	}
	switch q := stmt.(type) {
	case *ast.AlterTableStmt:
		for _, spec := range q.Specs {
			switch spec.Tp {
			case ast.AlterTableRenameTable, ast.AlterTableDropPartition, ast.AlterTableDropFirstPartition,
				ast.AlterTableTruncatePartition, ast.AlterTableExchangePartition,
				ast.AlterTableDiscardTablespace, ast.AlterTableImportTablespace,
				ast.AlterTableDiscardPartitionTablespace, ast.AlterTableImportPartitionTablespace:
				return true
			}
		}
		return false
	case *ast.CreateTableStmt:
		return q.Select != nil
	case *ast.CreateIndexStmt, *ast.DropIndexStmt, *ast.CreateDatabaseStmt, *ast.AlterDatabaseStmt:
		return false
	default:
		return true
	}
}

// Query events are not row events. Only known transaction controls and
// understood standalone DDL may advance the checkpoint. In particular a
// statement-format DML must never turn into an empty committed transaction.
func classifyBinlogQuery(sql, schema string, scope sourceScope) (binlogQuery, error) {
	body := queryBody(sql)
	switch strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(body, ";"))) {
	case "BEGIN", "BEGIN WORK":
		return binlogQuery{kind: queryBegin}, nil
	case "COMMIT", "COMMIT WORK":
		return binlogQuery{kind: queryCommit}, nil
	case "ROLLBACK", "ROLLBACK WORK":
		return binlogQuery{kind: queryRollback}, nil
	}
	keyword := queryKeyword(body)
	switch keyword {
	case "CREATE", "ALTER", "TRUNCATE", "DROP", "RENAME":
		stmt, err := parser.New().ParseOneStmt(body, "utf8mb4", "utf8mb4_bin")
		if err == nil && !ddlTouchesScope(stmt, schema, scope) {
			return binlogQuery{kind: queryOtherDDL}, nil
		}
		// An unparseable DDL is never evidence that a table was unaffected.
		return binlogQuery{kind: queryDDL}, nil
	case "BEGIN", "START", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE":
		stmt, err := parser.New().ParseOneStmt(body, "utf8mb4", "utf8mb4_bin")
		if err == nil {
			switch q := stmt.(type) {
			case *ast.BeginStmt:
				return binlogQuery{kind: queryBegin}, nil
			case *ast.CommitStmt:
				return binlogQuery{kind: queryCommit}, nil
			case *ast.RollbackStmt:
				if q.SavepointName != "" {
					return binlogQuery{queryRollbackTo, q.SavepointName}, nil
				}
				return binlogQuery{kind: queryRollback}, nil
			case *ast.SavepointStmt:
				return binlogQuery{querySavepoint, q.Name}, nil
			case *ast.ReleaseSavepointStmt:
				return binlogQuery{queryRelease, q.Name}, nil
			}
		}
	}
	// Do not include the SQL or parser error: both can contain row values.
	return binlogQuery{}, fmt.Errorf("CDC 不支持语句式 DML 或无法识别的 QueryEvent（%.24s），请使用 ROW 格式并重新核验增量起点", keyword)
}

type ddlReferences struct {
	schema          string
	scope           sourceScope
	found, relevant bool
}

func (d *ddlReferences) Enter(node ast.Node) (ast.Node, bool) {
	if t, ok := node.(*ast.TableName); ok {
		d.found = true
		schema := t.Schema.O
		if schema == "" {
			schema = d.schema
		}
		if schema == "" || t.Name.O == "" {
			d.relevant = true
		}
		for ref := range d.scope.watched {
			if strings.EqualFold(ref.Schema, schema) && strings.EqualFold(ref.Name, t.Name.O) {
				d.relevant = true
				break
			}
		}
	}
	return node, d.relevant
}
func (d *ddlReferences) Leave(node ast.Node) (ast.Node, bool) { return node, true }

func ddlTouchesScope(stmt ast.StmtNode, schema string, scope sourceScope) bool {
	if len(scope.watched) == 0 {
		return true
	}
	var database string
	switch s := stmt.(type) {
	case *ast.CreateDatabaseStmt:
		database = s.Name.O
	case *ast.DropDatabaseStmt:
		database = s.Name.O
	case *ast.AlterDatabaseStmt:
		database = s.Name.O
	case *ast.AlterTableStmt, *ast.CreateTableStmt, *ast.DropTableStmt, *ast.RenameTableStmt,
		*ast.TruncateTableStmt, *ast.CreateIndexStmt, *ast.DropIndexStmt:
		refs := ddlReferences{schema: schema, scope: scope}
		_, ok := stmt.Accept(&refs)
		return !ok || !refs.found || refs.relevant
	default:
		return true
	}
	if database == "" {
		return true
	}
	for ref := range scope.watched {
		if strings.EqualFold(ref.Schema, database) {
			return true
		}
	}
	return false
}

type sourceSavepoint struct {
	name   string
	count  int
	impact error
}
type transactionEffects struct {
	impact     error
	savepoints []sourceSavepoint
}

func (e *transactionEffects) savepoint(q binlogQuery, count int) (int, error) {
	index := -1
	for i, point := range e.savepoints {
		if strings.EqualFold(point.name, q.savepoint) {
			index = i
			break
		}
	}
	if q.kind == queryRollbackTo {
		if index < 0 {
			return count, fmt.Errorf("无法确认 ROLLBACK TO 对应的事务保存点")
		}
		point := e.savepoints[index]
		e.impact = point.impact
		e.savepoints = e.savepoints[:index+1]
		return point.count, nil
	}
	if index >= 0 {
		e.savepoints = append(e.savepoints[:index], e.savepoints[index+1:]...)
	}
	if q.kind == querySavepoint {
		e.savepoints = append(e.savepoints, sourceSavepoint{q.savepoint, count, e.impact})
	}
	return count, nil
}
