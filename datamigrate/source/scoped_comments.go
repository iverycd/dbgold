package source

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

// Both SELECTs have their own schema and table binds. Restrict the exact
// spelling again because a case-insensitive catalog may return extra names.
func scopedSQLComments(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error),
	schema string, tables []string, tableSQL, columnSQL, nameColumn string) ([]CommentInfo, error) {
	names := slices.Clone(tables)
	slices.Sort(names)
	var comments []CommentInfo
	for batch := range slices.Chunk(slices.Compact(names), 500) {
		filter := " AND " + nameColumn + " IN (" + strings.Repeat("?,", len(batch)-1) + "?)"
		stmt := tableSQL + filter + " UNION ALL " + columnSQL + filter + " ORDER BY 1,2"
		args := make([]any, len(batch)+1)
		args[0] = schema
		for i, name := range batch {
			args[i+1] = name
		}
		values, err := scanCommentRows(query(ctx, stmt, slices.Concat(args, args)...))
		if err != nil {
			return nil, err
		}
		for _, cm := range values {
			if _, ok := slices.BinarySearch(batch, cm.TableName); ok {
				comments = append(comments, cm)
			}
		}
	}
	return comments, nil
}

func scanCommentRows(rows *sql.Rows, err error) ([]CommentInfo, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var comments []CommentInfo
	for rows.Next() {
		var cm CommentInfo
		var column sql.NullString // 达梦将表注释的空列名视作 NULL。
		if err := rows.Scan(&cm.TableName, &column, &cm.Comment); err != nil {
			return nil, err
		}
		cm.ColumnName = column.String
		comments = append(comments, cm)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return comments, nil
}
