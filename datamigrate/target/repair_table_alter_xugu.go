package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/sqlsyntax"
)

// Xugu can implicitly remove indexes or constraints when the type changes.
// Leave such columns out of the executor until their dependencies can remain
// intact. Other columns retain normal server-side type conversion.
func readXuguRepairAlterDependencies(ctx context.Context, q repairAlterCatalog, o repair.Object, layout *repairAlterLayout) error {
	const partitions = `SELECT COALESCE(t.PARTI_TYPE,0),t.PARTI_KEY,COALESCE(t.SUBPARTI_TYPE,0),t.SUBPARTI_KEY` + xuguTableCatalog + xuguTableFilter
	var partition, subpartition int
	var keys, subkeys sql.NullString
	if err := q.QueryRowContext(ctx, partitions, o.Schema, o.TargetName).Scan(&partition, &keys, &subpartition, &subkeys); err != nil {
		return fmt.Errorf("读取虚谷表分区定义: %w", err)
	}
	layout.Description = fmt.Sprintf("%d:%q:%d:%q;", partition, keys.String, subpartition, subkeys.String)
	if partition != 0 {
		markXuguRepairAlterDependencies(layout, keys, "列参与目标表分区", false)
	}
	if subpartition != 0 {
		markXuguRepairAlterDependencies(layout, subkeys, "列参与目标表子分区", false)
	}
	const comments = `SELECT c.COL_NAME,c.COMMENTS,c.COLLATOR,COALESCE(c.DOMAIN_ID,0)` + xuguTableCatalog + `
JOIN ALL_COLUMNS c ON c.DB_ID=t.DB_ID AND c.TABLE_ID=t.TABLE_ID` + xuguTableFilter + `
AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE ORDER BY c.COL_NO`
	rows, err := q.QueryContext(ctx, comments, o.Schema, o.TargetName)
	if err != nil {
		return fmt.Errorf("读取虚谷列注释及属性: %w", err)
	}
	columnCount := 0
	for rows.Next() {
		var column string
		var comment, collator sql.NullString
		var domain int64
		if err = rows.Scan(&column, &comment, &collator, &domain); err != nil {
			break
		}
		if columnCount >= len(layout.Columns) || layout.Columns[columnCount].Info.Name != column {
			err = fmt.Errorf("读取虚谷列属性时列清单发生变化")
			break
		}
		layout.Columns[columnCount].Info.Comment = comment.String
		columnCount++
		if collator.String != "" || domain != 0 {
			layout.ProtectedColumns[column] = "列使用目标域类型或校验器"
		}
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return err
	}
	if columnCount != len(layout.Columns) {
		return fmt.Errorf("读取虚谷列属性时列清单发生变化")
	}
	const indexes = `SELECT i.INDEX_NAME,i."KEYS"
FROM ALL_INDEXES i JOIN ALL_TABLES t ON t.DB_ID=i.DB_ID AND t.TABLE_ID=i.TABLE_ID
JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=? ORDER BY i.INDEX_NAME`
	rows, err = q.QueryContext(ctx, indexes, o.Schema, o.TargetName)
	if err != nil {
		return fmt.Errorf("读取虚谷索引依赖: %w", err)
	}
	for rows.Next() {
		var name string
		var keys sql.NullString
		if err = rows.Scan(&name, &keys); err != nil {
			break
		}
		layout.Description += fmt.Sprintf("%q:%q;", name, keys.String)
		markXuguRepairAlterDependencies(layout, keys, "索引 "+name, false)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	const constraints = `SELECT f.CONS_NAME,f.DEFINE,CASE WHEN f.REF_TABLE_ID=t.TABLE_ID AND f.TABLE_ID<>t.TABLE_ID THEN 1 ELSE 0 END
FROM ALL_CONSTRAINTS f JOIN ALL_TABLES t ON t.DB_ID=f.DB_ID AND (t.TABLE_ID=f.TABLE_ID OR (f.CONS_TYPE='F' AND t.TABLE_ID=f.REF_TABLE_ID))
JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=?
ORDER BY f.TABLE_ID,f.CONS_NAME`
	rows, err = q.QueryContext(ctx, constraints, o.Schema, o.TargetName)
	if err != nil {
		return fmt.Errorf("读取虚谷约束依赖: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var definition sql.NullString
		var incoming int
		if err = rows.Scan(&name, &definition, &incoming); err != nil {
			return err
		}
		layout.Description += fmt.Sprintf("%q:%q:%d;", name, definition.String, incoming)
		markXuguRepairAlterDependencies(layout, definition, "约束 "+name, incoming != 0)
	}
	return rows.Err()
}

func markXuguRepairAlterDependencies(layout *repairAlterLayout, ddl sql.NullString, reason string, incoming bool) {
	tokens, err := sqlsyntax.Lex(ddl.String)
	matched := false
	if err == nil && !incoming {
		for _, c := range layout.Columns {
			for _, tok := range tokens {
				if (tok.Kind == 'q' || tok.Kind == 'i') && strings.EqualFold(tok.Value, c.Info.Name) {
					layout.ProtectedColumns[c.Info.Name] = reason
					matched = true
					break
				}
			}
		}
	}
	if !matched {
		for _, c := range layout.Columns {
			layout.ProtectedColumns[c.Info.Name] = reason
		}
	}
}

func xuguRepairAlterDefault(raw string) (string, error) {
	tokens, err := sqlsyntax.Lex(raw)
	if err != nil {
		return "", err
	}
	if len(tokens) == 1 && (tokens[0].Is("NULL") || tokens[0].Is("TRUE") || tokens[0].Is("FALSE") || tokens[0].Is("CURRENT_TIMESTAMP")) {
		return strings.ToUpper(tokens[0].Text), nil
	}
	if len(tokens) == 3 && tokens[0].Is("CURRENT_TIMESTAMP") && tokens[1].Is("(") && tokens[2].Is(")") {
		return "CURRENT_TIMESTAMP()", nil
	}
	expr := sqlsyntax.Expr{Tokens: tokens, TypedLiteral: true}
	return expr.Parse()
}
