package datamigrate

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/sqlsyntax"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/opcode"
)

// A similarly named target function may differ on NULL and empty strings.
func (r *mysqlViewRewriter) xuguNode(node ast.Node) (ast.Node, bool) {
	switch n := node.(type) {
	case ast.ValueExpr:
		if s, ok := n.GetValue().(string); ok && strings.ContainsAny(s, "\\\x00") {
			quoted, err := sqlsyntax.QuoteXuguString(s)
			if err != nil {
				r.err = err
				return node, false
			}
			return &mysqlViewSQL{n, quoted}, true
		}
	case *ast.FuncCallExpr:
		if name, ok := r.m.mySQLXuguViewFunctionName(r.ctx, n.Schema.O, n.FnName.O); ok {
			args := make([]string, 0, len(n.Args))
			for _, arg := range n.Args {
				text, err := r.sql(arg)
				if err != nil {
					r.err = err
					return node, false
				}
				args = append(args, text)
			}
			return &mysqlViewSQL{n, name + "(" + strings.Join(args, ", ") + ")"}, true
		}
		switch {
		case n.Schema.O != "":
			r.err = fmt.Errorf("虚谷视图不支持源函数 %s.%s", n.Schema.O, n.FnName.O)
		case isMySQLConvertUsingUTF8MB4(n):
			return &ast.ParenthesesExpr{Expr: n.Args[0]}, true
		case n.FnName.L == "ifnull" && len(n.Args) == 2:
			n.FnName = ast.NewCIStr("COALESCE")
		case n.FnName.L == "coalesce":
		case n.FnName.L == "if" && len(n.Args) == 3:
			cond := n.Args[0]
			if !xuguViewPredicate(cond) {
				if !r.xuguNumericCondition(cond) {
					if r.err == nil {
						r.err = fmt.Errorf("虚谷视图 IF 条件的布尔转换无法确认，请使用显式比较")
					}
					break
				}
				cond = &ast.BinaryOperationExpr{L: cond, Op: opcode.NE, R: ast.NewValueExpr(int64(0), "", "")}
			}
			return &ast.CaseExpr{WhenClauses: []*ast.WhenClause{{Expr: cond, Result: n.Args[1]}}, ElseClause: n.Args[2]}, true
		default:
			r.err = fmt.Errorf("虚谷视图尚未实现 MySQL 函数 %s 的等价转换", n.FnName.O)
		}
	case *ast.AggregateFuncExpr:
		switch strings.ToLower(n.F) {
		case "count", "sum", "min", "max", "avg":
		default:
			r.err = fmt.Errorf("虚谷视图尚未实现聚合函数 %s", n.F)
		}
	case *ast.VariableExpr, *ast.FuncCastExpr, *ast.PatternRegexpExpr:
		r.err = fmt.Errorf("虚谷视图暂不支持该 MySQL 表达式 %T", n)
	case *ast.BinaryOperationExpr:
		switch n.Op {
		case opcode.NullEQ, opcode.IntDiv, opcode.LogicXor, opcode.LeftShift, opcode.RightShift, opcode.And, opcode.Or, opcode.Xor:
			r.err = fmt.Errorf("虚谷视图暂不支持 MySQL 运算符 %s", n.Op)
		}
	}
	return node, r.err == nil
}

func isMySQLConvertUsingUTF8MB4(n *ast.FuncCallExpr) bool {
	if n.FnName.L != "convert" || len(n.Args) != 2 {
		return false
	}
	arg, ok := n.Args[1].(ast.ValueExpr)
	// The parser synthesizes the USING charset token with an empty charset.
	if !ok || arg.GetType().GetCharset() != "" {
		return false
	}
	charset, ok := arg.GetValue().(string)
	return ok && strings.EqualFold(charset, "utf8mb4")
}

func xuguViewPredicate(e ast.ExprNode) bool {
	switch n := e.(type) {
	case *ast.ParenthesesExpr:
		return xuguViewPredicate(n.Expr)
	case *ast.BinaryOperationExpr:
		switch n.Op {
		case opcode.GE, opcode.LE, opcode.EQ, opcode.NE, opcode.LT, opcode.GT, opcode.LogicAnd, opcode.LogicOr:
			return true
		}
	case *ast.IsNullExpr, *ast.IsTruthExpr, *ast.ExistsSubqueryExpr, *ast.BetweenExpr, *ast.PatternInExpr, *ast.PatternLikeOrIlikeExpr, *ast.CompareSubqueryExpr:
		return true
	case *ast.UnaryOperationExpr:
		return n.Op == opcode.Not || n.Op == opcode.Not2
	}
	return false
}

func (r *mysqlViewRewriter) xuguNumericCondition(e ast.ExprNode) bool {
	switch n := e.(type) {
	case *ast.ParenthesesExpr:
		return r.xuguNumericCondition(n.Expr)
	case ast.ValueExpr:
		switch n.GetValue().(type) {
		case nil, int64, uint64, float32, float64:
			return true
		}
	case *ast.ColumnNameExpr:
		if len(r.scopes) == 0 {
			return false
		}
		scope := r.scopes[len(r.scopes)-1]
		name := n.Name
		for alias, ref := range scope.relations {
			if name.Table.O != "" && alias != name.Table.L || name.Table.O == "" && len(scope.relations) != 1 || ref.table == "" {
				continue
			}
			info, err := r.m.sourceTableDDLInfo(r.ctx, ref.table)
			if err != nil {
				r.err = fmt.Errorf("读取 IF 条件列 %s.%s 类型: %w", ref.table, name.Name.O, err)
				return false
			}
			if info == nil {
				return false
			}
			for _, col := range info.Columns {
				if strings.EqualFold(name.Name.O, col.Name) {
					switch strings.ToLower(col.DataType) {
					case "tinyint", "smallint", "mediumint", "int", "bigint", "decimal", "float", "double":
						return true
					}
				}
			}
		}
	}
	return false
}
