package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
)

type mysqlCommentCacheKey struct{}

// The source readers group column comments by table. Keep a single table's
// parsed SHOW CREATE only for this pass over newly created targets.
type mysqlCommentCache struct {
	mu         sync.Mutex
	db         *sql.DB
	qualified  string
	definition *mysqlCommentDefinition
}

// WithMySQLCommentCache scopes definition reuse to full-load comment creation.
// Repairs and standalone previews must always read the current definition.
func WithMySQLCommentCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, mysqlCommentCacheKey{}, &mysqlCommentCache{})
}

// UsesPreparedMySQLComments identifies sources whose comments are applied
// separately using the current MySQL column definition.
func UsesPreparedMySQLComments(srcType string) bool {
	switch srcType {
	case "oracle", "oscar", "sqlserver", "mysql", "dameng":
		return true
	}
	return false
}

func mysqlCommentLimit(cm source.CommentInfo) int {
	if cm.ColumnName != "" {
		return 1024
	}
	return 2048
}

// LimitMySQLComment returns the text to write without changing source metadata.
// Oracle only truncates column comments. Other sources keep their own policies.
func LimitMySQLComment(srcType string, cm source.CommentInfo) source.CommentInfo {
	truncate := srcType == "mysql" || srcType == "dameng" || srcType == "oracle" && cm.ColumnName != ""
	remaining := mysqlCommentLimit(cm)
	if !truncate || len(cm.Comment) <= remaining {
		return cm
	}
	for i := range cm.Comment {
		if remaining == 0 {
			cm.Comment = cm.Comment[:i]
			break
		}
		remaining--
	}
	return cm
}

// PrepareComment preserves the actual target column definition when MySQL
// requires MODIFY COLUMN to change a comment. Preparing never executes DDL.
func (w *MySQLWriter) PrepareComment(ctx context.Context, cm source.CommentInfo) ([]dialect.Statement, error) {
	switch w.srcType {
	case "oscar":
		limit := mysqlCommentLimit(cm)
		if !utf8.ValidString(cm.Comment) || strings.ContainsRune(cm.Comment, 0) || utf8.RuneCountInString(cm.Comment) > limit {
			return nil, fmt.Errorf("目标 MySQL 注释必须是有效文本且最多 %d 个字符", limit)
		}
	case "mysql", "dameng":
		if !utf8.ValidString(cm.Comment) || strings.ContainsRune(cm.Comment, 0) {
			return nil, fmt.Errorf("目标 MySQL 注释必须是有效的 UTF-8 文本且不能包含 NUL")
		}
	}
	cm = LimitMySQLComment(w.srcType, cm)
	if cache, ok := ctx.Value(mysqlCommentCacheKey{}).(*mysqlCommentCache); ok && w.srcType != "mysql" && UsesPreparedMySQLComments(w.srcType) {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return generateRepairComment(ctx, w, cm, cache)
	}
	return GenerateRepairComment(ctx, w, cm)
}

// ExecuteCommentStatements executes the prepared definition using the string
// escaping mode expected by GenerateRepairComment. The private session is
// discarded so its SQL mode cannot affect another operation in the pool.
func (w *MySQLWriter) ExecuteCommentStatements(ctx context.Context, statements []dialect.Statement) error {
	if len(statements) == 0 {
		return nil
	}
	if w.srcType == "oscar" {
		return w.execStatements(ctx, statements)
	}
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}()
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode=CONCAT(@@SESSION.sql_mode, ',NO_BACKSLASH_ESCAPES')"); err != nil {
		return fmt.Errorf("设置 MySQL 注释 SQL 模式: %w", err)
	}
	for _, statement := range statements {
		if _, err := execObserved(ctx, conn, statement.SQL); err != nil {
			return fmt.Errorf("执行 MySQL 注释 DDL [%s]: %w", statement.SQL, err)
		}
	}
	return nil
}
