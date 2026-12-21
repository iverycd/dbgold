package target

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
)

// PGCharTypeChecker validates a generated length declaration in the actual
// server's compatibility mode, without creating objects or touching user data.
type PGCharTypeChecker interface {
	CheckPGCharType(context.Context, string) error
}

var pgCharDeclaration = regexp.MustCompile(`^(var)?char\([1-9][0-9]*\)$`)

func checkPGCharType(ctx context.Context, db *sql.DB, decl string) error {
	// A type modifier cannot be a bind parameter. Accept only the two exact
	// forms emitted by the Oracle mapping, never a user-supplied SQL fragment.
	if !pgCharDeclaration.MatchString(decl) {
		return fmt.Errorf("无效的字符类型声明 %q", decl)
	}
	var value sql.NullString
	return db.QueryRowContext(ctx, "SELECT CAST(NULL AS "+decl+")").Scan(&value)
}

func (w *PostgresWriter) CheckPGCharType(ctx context.Context, decl string) error {
	return checkPGCharType(ctx, w.db, decl)
}

func (w *GaussDBWriter) CheckPGCharType(ctx context.Context, decl string) error {
	return checkPGCharType(ctx, w.db, decl)
}

func (w *HighGoWriter) CheckPGCharType(ctx context.Context, decl string) error {
	return checkPGCharType(ctx, w.db, decl)
}

func (w *KingbaseWriter) CheckPGCharType(ctx context.Context, decl string) error {
	return checkPGCharType(ctx, w.db, decl)
}
