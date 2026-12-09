package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	xg "gitee.com/XuguDB/go-xugu-driver"
)

func (w *XuguWriter) createXuguIndex(ctx context.Context, statement string, index source.IndexInfo) error {
	if !utf8.ValidString(statement) {
		return fmt.Errorf("虚谷对象定义含有无效 UTF-8 字符")
	}
	if err := repair.Observe(ctx, statement, "running", nil); err != nil {
		return fmt.Errorf("保存 DDL 执行前状态: %w", err)
	}
	_, err := executeTargetSQL(ctx, w.db, statement)
	status := "succeeded"
	var server *xg.ServerError
	if errors.As(err, &server) && server.Code == "E12008" {
		targetName := dialect.IndexName(w.Dialect(), index)
		if verifyErr := w.verifyXuguIndexCoverage(ctx, targetName, index); verifyErr != nil {
			err = errors.Join(err, fmt.Errorf("核验已有虚谷索引失败: %w", verifyErr))
		} else {
			err, status = nil, "reused"
		}
	}
	if err != nil {
		status = repairErrorStatus(err)
	}
	if persistErr := repair.Observe(ctx, statement, status, err); persistErr != nil {
		return errors.Join(err, fmt.Errorf("保存 DDL 执行结果失败: %w", persistErr))
	}
	return err
}

// ALL_TABLES reports NULL partition types for unpartitioned tables. INDEX_TYPE
// 0 denotes B-tree and VALID 1 denotes a usable index.
const xuguIndexCoverageSQL = `SELECT s.SCHEMA_NAME,t.TABLE_NAME,t.TABLE_ID,
 COALESCE(t.PARTI_TYPE,0),COALESCE(t.SUBPARTI_TYPE,0),
 i.INDEX_NAME,i."KEYS",i.FIELD_NUM,i.INDEX_TYPE,i.IS_UNIQUE,i.IS_LOCAL,i.PARTI_TYPE,i.SUBPARTI_TYPE,i.VALID
 FROM ALL_INDEXES i JOIN ALL_TABLES t ON t.DB_ID=i.DB_ID AND t.TABLE_ID=i.TABLE_ID
 JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
 WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=? AND t.TABLE_TYPE IN (0,1)`

func (w *XuguWriter) verifyXuguIndexCoverage(ctx context.Context, targetName string, index source.IndexInfo) error {
	hasPrefix := func(length int) bool { return length != 0 }
	if len(index.Columns) == 0 || index.IndexName == "" || index.TableName == "" ||
		index.IsPrimary || index.Unsupported != "" || index.MySQLExpression != "" ||
		(index.Method != "" && !strings.EqualFold(index.Method, "BTREE")) ||
		slices.ContainsFunc(index.MySQLPrefixLengths, hasPrefix) || slices.ContainsFunc(index.PrefixLengths, hasPrefix) {
		return fmt.Errorf("仅支持核验普通或唯一 B 树索引的完整列定义")
	}
	var sensitive bool
	if err := w.db.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&sensitive); err != nil {
		return err
	}
	sameName := func(a, b string) bool { return a == b || !sensitive && strings.EqualFold(a, b) }
	rows, err := w.db.QueryContext(ctx, xuguIndexCoverageSQL, w.schema, index.TableName)
	if err != nil {
		return err
	}
	defer rows.Close()
	var tableID int64
	var foundTable, covered, namedIndex bool
	for rows.Next() {
		var schema, table, name string
		var id int64
		var tablePart, tableSubpart int
		var keys sql.NullString
		var fields, kind, part, subpart, valid sql.NullInt64
		var unique, local sql.NullBool
		if err := rows.Scan(&schema, &table, &id, &tablePart, &tableSubpart,
			&name, &keys, &fields, &kind, &unique, &local, &part, &subpart, &valid); err != nil {
			return err
		}
		if !sameName(schema, w.schema) || !sameName(table, index.TableName) {
			continue
		}
		if foundTable && id != tableID {
			return fmt.Errorf("目标目录包含多张匹配表，无法确认索引所属表")
		}
		tableID, foundTable = id, true
		if tablePart != 0 || tableSubpart != 0 {
			return fmt.Errorf("分区表上的索引需要核对分区布局")
		}
		supported := keys.Valid && fields.Valid && fields.Int64 == int64(len(index.Columns)) &&
			kind.Valid && kind.Int64 == 0 && unique.Valid && local.Valid && !local.Bool &&
			part.Valid && part.Int64 == 0 && subpart.Valid && subpart.Int64 == 0 &&
			valid.Valid && valid.Int64 == 1
		matches := supported && xuguIndexKeysMatch(keys.String, index, sameName)
		if sameName(name, targetName) {
			if namedIndex || !matches || unique.Bool != index.IsUnique {
				return fmt.Errorf("目标表已有同名索引 %q，定义与迁移索引不一致或无法核验", name)
			}
			namedIndex = true
		}
		covered = covered || matches && (!index.IsUnique || unique.Bool)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !covered {
		return fmt.Errorf("未找到同表、键列顺序、排序方向及唯一性兼容的有效 B 树索引")
	}
	return nil
}

func xuguIndexKeysMatch(keys string, index source.IndexInfo, sameName func(string, string) bool) bool {
	tokens, err := sqlsyntax.Lex(keys)
	if err != nil {
		return false
	}
	for i, column := range index.Columns {
		if i > 0 {
			if len(tokens) == 0 || !tokens[0].Is(",") {
				return false
			}
			tokens = tokens[1:]
		}
		if len(tokens) == 0 {
			return false
		}
		name := tokens[0].Text
		switch {
		case tokens[0].Kind == 'q' && strings.HasPrefix(tokens[0].Text, `"`):
			name = tokens[0].Value
		case tokens[0].Kind == 'i':
		default:
			return false
		}
		tokens = tokens[1:]
		descending := false
		if len(tokens) > 0 && (tokens[0].Is("ASC") || tokens[0].Is("DESC")) {
			descending = tokens[0].Is("DESC")
			tokens = tokens[1:]
		}
		if !sameName(name, column) || descending != (i < len(index.Descending) && index.Descending[i]) {
			return false
		}
	}
	return len(tokens) == 0
}
