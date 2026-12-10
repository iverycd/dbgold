package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/sqlsyntax"
)

const (
	xuguRebuildTableType = 5
	xuguRebuildViewType  = 9
)

// XuguRebuildObject is a physical catalog identity. Schema and name retain the
// catalog spelling, including when the server matches names case-insensitively.
type XuguRebuildObject struct {
	Schema, Name, Kind string
	DBID, SchemaID, ID int64
}

type XuguRebuildDependency struct {
	Dependent, Referenced XuguRebuildObject
	Constraint            string
	Columns, RefColumns   []string
}

type XuguRebuildCatalog struct {
	Schema       string
	FoldNames    bool
	Complete     bool
	Objects      []XuguRebuildObject
	Dependencies []XuguRebuildDependency
}

// The prefix is an internal choice of complete or visibility-filtered catalog
// views. ALL inventory is only useful for diagnostics.
func (w *XuguWriter) InspectXuguRebuild(ctx context.Context) (XuguRebuildCatalog, error) {
	return w.inspectXuguRebuild(ctx, nil)
}

// InspectXuguRebuildForTables reads the named targets and dependencies touching
// them. PG table jobs retain dependent views; they never need a view's transitive
// dependencies to recreate it. An empty list performs no catalog reads.
func (w *XuguWriter) InspectXuguRebuildForTables(ctx context.Context, tables []string) (XuguRebuildCatalog, error) {
	if len(tables) == 0 {
		return XuguRebuildCatalog{Schema: w.schema, Complete: true}, nil
	}
	return w.inspectXuguRebuild(ctx, tables)
}

func (w *XuguWriter) inspectXuguRebuild(ctx context.Context, tables []string) (XuguRebuildCatalog, error) {
	var sensitive bool
	if err := w.db.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&sensitive); err != nil {
		return XuguRebuildCatalog{}, err
	}
	catalog, err := w.readXuguRebuild(ctx, "DBA", tables, sensitive)
	if err == nil {
		catalog.Complete, catalog.FoldNames = true, !sensitive
		return catalog, nil
	}
	if failure.IsTaskError(err) {
		return XuguRebuildCatalog{}, err
	}
	fallback, fallbackErr := w.readXuguRebuild(ctx, "ALL", tables, sensitive)
	if fallbackErr != nil {
		return XuguRebuildCatalog{}, errors.Join(err, fallbackErr)
	}
	fallback.FoldNames = !sensitive
	return fallback, nil
}

func (w *XuguWriter) readXuguRebuild(ctx context.Context, prefix string, tables []string, sensitive bool) (XuguRebuildCatalog, error) {
	result := XuguRebuildCatalog{Schema: w.schema}
	// Each FK query binds the scope twice plus the endpoint schemas. Keep
	// each physical command below the native 2047-parameter limit.
	for start := 0; ; start += 500 {
		names := tables[start:min(start+500, len(tables))]
		objArgs := []any{w.schema}
		depArgs := []any{w.schema}
		fkArgs := []any{w.schema, w.schema}
		objects, dependencies, foreignKeys := xuguRebuildObjectsSQL, xuguRebuildDependenciesSQL, xuguRebuildForeignKeysSQL
		andFilter := func(q, filter string) string { return strings.Replace(q, " ORDER BY", " AND "+filter+" ORDER BY", 1) }
		if len(names) > 0 {
			filter := func(column string) string {
				if !sensitive {
					column = "LOWER(" + column + ")"
				}
				return column + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + ")"
			}
			makeArgs := func() []any {
				args := []any{w.schema}
				for _, n := range names {
					if !sensitive {
						n = strings.ToLower(n)
					}
					args = append(args, n)
				}
				return args
			}
			objects = andFilter(objects, filter("o.OBJ_NAME"))
			dependencies = andFilter(dependencies, filter("r.OBJ_NAME"))
			foreignKeys = strings.Replace(foreignKeys, "(cs.SCHEMA_NAME=? OR ps.SCHEMA_NAME=?)", "((cs.SCHEMA_NAME=? AND "+filter("c.OBJ_NAME")+") OR (ps.SCHEMA_NAME=? AND "+filter("p.OBJ_NAME")+"))", 1)
			objArgs = makeArgs()
			depArgs = objArgs
			fkArgs = append(slices.Clone(objArgs), objArgs...)
		}
		qualify := func(q string) string { return strings.ReplaceAll(q, "DBA_", prefix+"_") }
		if err := w.readXuguRebuildObjects(ctx, qualify(objects), &result, objArgs...); err != nil {
			return result, err
		}
		if ConstraintChecksDeferred(ctx) {
			dependencies = andFilter(dependencies, "NOT (d.OBJ_TYPE1=5 AND d.OBJ_TYPE2=5)")
		} else {
			deps, err := w.readXuguRebuildForeignKeys(ctx, qualify(foreignKeys), fkArgs...)
			if err != nil {
				return result, err
			}
			result.Dependencies = append(result.Dependencies, deps...)
		}
		if err := w.readXuguRebuildDependencies(ctx, qualify(dependencies), &result, depArgs...); err != nil {
			return result, err
		}
		if start+500 >= len(tables) {
			break
		}
	}
	// Both endpoints of an FK may be selected in different batches.
	if len(tables) > 500 {
		type key struct {
			child, parent XuguRebuildObject
			constraint    string
		}
		seen := map[key]bool{}
		result.Dependencies = slices.DeleteFunc(result.Dependencies, func(d XuguRebuildDependency) bool {
			k := key{d.Dependent, d.Referenced, d.Constraint}
			old := seen[k]
			seen[k] = true
			return old
		})
	}
	return result, nil
}

const xuguRebuildObjectsSQL = `SELECT o.DB_ID, o.SCHEMA_ID, o.OBJ_ID, o.OBJ_TYPE, s.SCHEMA_NAME, o.OBJ_NAME
 FROM DBA_OBJECTS o
 JOIN DBA_SCHEMAS s ON s.DB_ID=o.DB_ID AND s.SCHEMA_ID=o.SCHEMA_ID
 WHERE o.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND o.OBJ_TYPE IN (5,9)
 AND COALESCE(o.DROPED,FALSE)=FALSE
 ORDER BY o.OBJ_TYPE, o.OBJ_ID`

// XuGu 12.10.13 stores user IDs, not schema IDs, in DBA_DEPENDS. Refer
// through DBA_OBJECTS to recover the physical schema for both endpoints.
const xuguRebuildDependenciesSQL = `SELECT d.DB_ID, r.SCHEMA_ID, d.OBJ_ID1, d.OBJ_TYPE1, rs.SCHEMA_NAME, r.OBJ_NAME,
 d.DB_ID, COALESCE(c.SCHEMA_ID,0), d.OBJ_ID2, d.OBJ_TYPE2, ds.SCHEMA_NAME, c.OBJ_NAME
 FROM DBA_DEPENDS d
 JOIN DBA_OBJECTS r ON r.DB_ID=d.DB_ID AND r.OBJ_ID=d.OBJ_ID1 AND r.OBJ_TYPE=d.OBJ_TYPE1
 JOIN DBA_SCHEMAS rs ON rs.DB_ID=r.DB_ID AND rs.SCHEMA_ID=r.SCHEMA_ID
 LEFT JOIN DBA_OBJECTS c ON c.DB_ID=d.DB_ID AND c.OBJ_ID=d.OBJ_ID2 AND c.OBJ_TYPE=d.OBJ_TYPE2
 AND COALESCE(c.DROPED,FALSE)=FALSE
 LEFT JOIN DBA_SCHEMAS ds ON ds.DB_ID=c.DB_ID AND ds.SCHEMA_ID=c.SCHEMA_ID
 WHERE d.DB_ID=CURRENT_DB_ID AND rs.SCHEMA_NAME=? AND d.OBJ_TYPE1 IN (5,9)
 AND COALESCE(r.DROPED,FALSE)=FALSE
 ORDER BY d.OBJ_TYPE1, d.OBJ_ID1, d.OBJ_TYPE2, d.OBJ_ID2`

const xuguRebuildForeignKeysSQL = `SELECT f.DB_ID, COALESCE(c.SCHEMA_ID,0), f.TABLE_ID, 5, cs.SCHEMA_NAME, c.OBJ_NAME,
 f.DB_ID, COALESCE(p.SCHEMA_ID,0), COALESCE(f.REF_TABLE_ID,0), 5, ps.SCHEMA_NAME, p.OBJ_NAME, f.CONS_NAME, f.DEFINE
 FROM DBA_CONSTRAINTS f
 LEFT JOIN DBA_OBJECTS c ON c.DB_ID=f.DB_ID AND c.OBJ_ID=f.TABLE_ID AND c.OBJ_TYPE=5 AND COALESCE(c.DROPED,FALSE)=FALSE
 LEFT JOIN DBA_SCHEMAS cs ON cs.DB_ID=c.DB_ID AND cs.SCHEMA_ID=c.SCHEMA_ID
 LEFT JOIN DBA_OBJECTS p ON p.DB_ID=f.DB_ID AND p.OBJ_ID=f.REF_TABLE_ID AND p.OBJ_TYPE=5 AND COALESCE(p.DROPED,FALSE)=FALSE
 LEFT JOIN DBA_SCHEMAS ps ON ps.DB_ID=p.DB_ID AND ps.SCHEMA_ID=p.SCHEMA_ID
 WHERE f.DB_ID=CURRENT_DB_ID AND f.CONS_TYPE='F' AND (cs.SCHEMA_NAME=? OR ps.SCHEMA_NAME=?)
 ORDER BY f.TABLE_ID, f.CONS_NAME, f.REF_TABLE_ID`

type xuguRebuildCatalogObject struct {
	XuguRebuildObject
	kind         int
	schema, name sql.NullString
}

func (obj *xuguRebuildCatalogObject) scanArgs() []any {
	return []any{&obj.DBID, &obj.SchemaID, &obj.ID, &obj.kind, &obj.schema, &obj.name}
}

func (obj *xuguRebuildCatalogObject) identity() XuguRebuildObject {
	obj.Schema, obj.Name = obj.schema.String, obj.name.String
	switch obj.kind {
	case xuguRebuildTableType:
		obj.Kind = "table"
	case xuguRebuildViewType:
		obj.Kind = "view"
	case 7:
		obj.Kind = "routine"
	case 11:
		obj.Kind = "trigger"
	case 15, 35:
		obj.Kind = "synonym"
	case 18:
		obj.Kind = "package"
	default:
		obj.Kind = "object " + strconv.Itoa(obj.kind)
	}
	return obj.XuguRebuildObject
}

func (w *XuguWriter) readXuguRebuildObjects(ctx context.Context, query string, result *XuguRebuildCatalog, args ...any) error {
	rows, err := w.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item xuguRebuildCatalogObject
		if err := rows.Scan(item.scanArgs()...); err != nil {
			return err
		}
		obj := item.identity()
		if obj.Schema == "" || obj.Name == "" {
			return fmt.Errorf("虚谷重建目录中存在没有名称的对象")
		}
		result.Schema = obj.Schema
		result.Objects = append(result.Objects, obj)
	}
	return rows.Err()
}

func (w *XuguWriter) readXuguRebuildForeignKeys(ctx context.Context, query string, args ...any) ([]XuguRebuildDependency, error) {
	rows, err := w.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []XuguRebuildDependency
	for rows.Next() {
		var child, parent xuguRebuildCatalogObject
		var name, definition sql.NullString
		args := append(child.scanArgs(), parent.scanArgs()...)
		if err := rows.Scan(append(args, &name, &definition)...); err != nil {
			return nil, err
		}
		dep := XuguRebuildDependency{Dependent: child.identity(), Referenced: parent.identity(), Constraint: name.String}
		dep.Columns, dep.RefColumns = xuguRebuildFKColumns(definition.String)
		result = append(result, dep)
	}
	return result, rows.Err()
}

func xuguRebuildFKColumns(definition string) ([]string, []string) {
	tokens, err := nativeSQLTokens(definition)
	if err != nil {
		return nil, nil
	}
	columns, next := xuguRebuildColumnList(tokens)
	ref, trailing := xuguRebuildColumnList(next)
	if len(columns) == 0 || len(columns) != len(ref) || len(trailing) != 0 {
		return nil, nil
	}
	return columns, ref
}

func xuguRebuildColumnList(tokens []string) ([]string, []string) {
	if len(tokens) < 3 || tokens[0] != "(" {
		return nil, nil
	}
	var columns []string
	for i := 1; i+1 < len(tokens); i += 2 {
		token := tokens[i]
		if !nativeIdentifierToken(token) {
			break
		}
		columns = append(columns, xuguRebuildIdentifier(token))
		switch tokens[i+1] {
		case ")":
			return columns, tokens[i+2:]
		case ",":
		default:
			return nil, nil
		}
	}
	return nil, nil
}

func (w *XuguWriter) readXuguRebuildDependencies(ctx context.Context, query string, result *XuguRebuildCatalog, args ...any) error {
	rows, err := w.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type link struct {
		child, parent XuguRebuildObject
	}
	foreignKeyLinks := make(map[link]bool, len(result.Dependencies))
	for _, dep := range result.Dependencies {
		foreignKeyLinks[link{dep.Dependent, dep.Referenced}] = true
	}
	for rows.Next() {
		var child, parent xuguRebuildCatalogObject
		if err := rows.Scan(append(parent.scanArgs(), child.scanArgs()...)...); err != nil {
			return err
		}
		dep := XuguRebuildDependency{Dependent: child.identity(), Referenced: parent.identity()}
		if !foreignKeyLinks[link{dep.Dependent, dep.Referenced}] {
			result.Dependencies = append(result.Dependencies, dep)
		}
	}
	return rows.Err()
}

// XuguRebuildView contains only the original, restorable schema metadata.
// Views with explicit ACLs, column comments, or custom options are retained.
type XuguRebuildView struct {
	Object    XuguRebuildObject
	OwnerID   int64
	OwnerName string
	LoginID   int64
	LoginName string
	FoldNames bool
	CreateSQL string
	Comment   *string
	Columns   []string
}

const xuguRebuildViewDefinitionSQL = `SELECT v.DB_ID, s.SCHEMA_ID, v.VIEW_ID, s.SCHEMA_NAME, v.VIEW_NAME,
 v.USER_ID, CURRENT_USERID, v.VALID, v."OPTION", v.COMMENTS,
 CAST(v.DEFINE AS VARCHAR(60000)), LENGTHB(v.DEFINE)
 FROM DBA_VIEWS v
 JOIN DBA_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
 WHERE v.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND v.VIEW_NAME=? AND COALESCE(v.IS_SYS,FALSE)=FALSE`

const xuguRebuildViewACLSQL = `SELECT COUNT(*) FROM DBA_ACLS WHERE DB_ID=CURRENT_DB_ID
 AND (OBJECT_ID=? OR (OBJECT_TYPE=28 AND OBJECT_ID BETWEEN ? AND ?))`

// XuGu V12 packs a column ACL's object identifier into an INTEGER as
// view ID followed by ten bits for the column ordinal.
func xuguRebuildColumnACLRange(viewID int64) (int64, int64) {
	first := int64(int32(uint32(viewID) << 10))
	return first, first + (1<<10 - 1)
}

const xuguRebuildViewColumnCommentsSQL = `SELECT COL_NAME, COMMENTS FROM DBA_VIEW_COLUMNS
 WHERE DB_ID=CURRENT_DB_ID AND VIEW_ID=? ORDER BY COL_NO`

type xuguRebuildQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (w *XuguWriter) SnapshotXuguRebuildView(ctx context.Context, obj XuguRebuildObject) (XuguRebuildView, error) {
	if err := w.checkXuguRebuildViewIdentity(obj); err != nil {
		return XuguRebuildView{}, err
	}
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return XuguRebuildView{}, err
	}
	defer conn.Close()
	snapshot, err := w.readXuguRebuildViewOn(ctx, conn, obj)
	if err != nil {
		return snapshot, err
	}
	if snapshot.Object != obj {
		return snapshot, fmt.Errorf("虚谷视图 %s.%s 的身份已变化", obj.Schema, obj.Name)
	}
	var sensitive bool
	if err := conn.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&sensitive); err != nil {
		return snapshot, err
	}
	snapshot.FoldNames = !sensitive
	if err := withXuguRebuildCurrentSchema(ctx, conn, obj.Schema, func() error { return nil }); err != nil {
		return snapshot, err
	}
	_, err = snapshot.RestoreStatements()
	return snapshot, err
}

func (w *XuguWriter) checkXuguRebuildViewIdentity(obj XuguRebuildObject) error {
	if obj.Schema == "" || obj.Name == "" || obj.DBID <= 0 || obj.SchemaID <= 0 || obj.ID <= 0 ||
		!utf8.ValidString(obj.Schema) || !utf8.ValidString(obj.Name) || strings.ContainsRune(obj.Schema+obj.Name, 0) ||
		obj.Kind != "view" {
		return fmt.Errorf("虚谷重建视图对象身份无效")
	}
	// The original catalog spelling can differ from the requested schema on a
	// case-insensitive server. The bound schema is also checked by the reads.
	return nil
}

func (w *XuguWriter) readXuguRebuildView(ctx context.Context, obj XuguRebuildObject) (XuguRebuildView, error) {
	return w.readXuguRebuildViewOn(ctx, w.db, obj)
}

func (w *XuguWriter) readXuguRebuildViewOn(ctx context.Context, db xuguRebuildQueryer, obj XuguRebuildObject) (XuguRebuildView, error) {
	item := XuguRebuildView{Object: XuguRebuildObject{Kind: "view"}}
	var currentUser int64
	var option sql.NullInt64
	var valid sql.NullBool
	var comment, definition sql.NullString
	var definitionBytes sql.NullInt64
	err := db.QueryRowContext(ctx, xuguRebuildViewDefinitionSQL, w.schema, obj.Name).
		Scan(&item.Object.DBID, &item.Object.SchemaID, &item.Object.ID, &item.Object.Schema,
			&item.Object.Name, &item.OwnerID, &currentUser, &valid, &option, &comment, &definition, &definitionBytes)
	if err != nil {
		return item, err
	}
	if item.Object.DBID != obj.DBID || item.Object.SchemaID != obj.SchemaID ||
		item.Object.Schema != obj.Schema || item.Object.Name != obj.Name {
		return item, fmt.Errorf("虚谷视图 %s.%s 与快照的对象身份不一致", obj.Schema, obj.Name)
	}
	if !valid.Valid || !valid.Bool {
		state := "无效"
		if !valid.Valid {
			state = "未知"
		}
		return item, fmt.Errorf("虚谷视图 %s.%s 的有效状态为%s，保留该视图", obj.Schema, obj.Name, state)
	}
	if !option.Valid || option.Int64 != 0 {
		state := "未知"
		if option.Valid {
			state = strconv.FormatInt(option.Int64, 10)
		}
		return item, fmt.Errorf("虚谷视图 %s.%s 的目录选项为 %s，保留该视图", obj.Schema, obj.Name, state)
	}
	ownership, err := w.readXuguRebuildOwnership(ctx, db, obj, item.OwnerID, currentUser)
	if err != nil {
		return item, err
	}
	item.OwnerName, item.LoginName, item.LoginID = ownership.ownerName, ownership.loginName, ownership.loginID
	var grants int
	firstColumn, lastColumn := xuguRebuildColumnACLRange(item.Object.ID)
	if err := db.QueryRowContext(ctx, xuguRebuildViewACLSQL, item.Object.ID, firstColumn, lastColumn).Scan(&grants); err != nil {
		return item, fmt.Errorf("无法完整核对虚谷视图 %s.%s 的授权: %w", obj.Schema, obj.Name, err)
	}
	if grants != 0 {
		return item, fmt.Errorf("虚谷视图 %s.%s 有显式授权，保留该视图", obj.Schema, obj.Name)
	}
	// Reading DEFINE as a CLOB is not reliable with every XuGu wire mode.
	// Reject truncation rather than saving a partial recovery statement.
	if !definitionBytes.Valid || !definition.Valid || int64(len(definition.String)) != definitionBytes.Int64 {
		return item, fmt.Errorf("虚谷视图 %s.%s 的目录定义不完整", obj.Schema, obj.Name)
	}
	item.CreateSQL, err = xuguRebuildCreateViewSQL(obj, definition.String)
	if err != nil {
		return item, err
	}
	if comment.Valid {
		item.Comment = &comment.String
	}
	rows, err := db.QueryContext(ctx, xuguRebuildViewColumnCommentsSQL, item.Object.ID)
	if err != nil {
		return item, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var text sql.NullString
		if err := rows.Scan(&name, &text); err != nil {
			return item, err
		}
		item.Columns = append(item.Columns, name)
		if text.Valid {
			return item, fmt.Errorf("虚谷视图 %s.%s 的列 %s 有暂不能回放的注释，保留该视图", obj.Schema, obj.Name, name)
		}
	}
	return item, rows.Err()
}

const xuguRebuildIdentifierPattern = `(?:"(?:[^"]|"")*"|[\p{L}_][\p{L}\p{N}_$#]*)`

var xuguRebuildCreateHead = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?VIEW\s+(` +
	xuguRebuildIdentifierPattern + `)(?:\s*\.\s*(` + xuguRebuildIdentifierPattern + `))?`)

func xuguRebuildIdentifier(token string) string {
	if len(token) > 1 && token[0] == '"' && token[len(token)-1] == '"' {
		return strings.ReplaceAll(token[1:len(token)-1], `""`, `"`)
	}
	return token
}

// The catalog supplies the native CREATE. Bind its declaration to the
// physical target and replay exactly one statement with replacement disabled.
func xuguRebuildCreateViewSQL(obj XuguRebuildObject, raw string) (string, error) {
	return xuguRebuildCreateViewSQLMatching(obj, raw, false)
}

func xuguRebuildCreateViewSQLMatching(obj XuguRebuildObject, raw string, foldNames bool) (string, error) {
	invalid := func() (string, error) {
		return "", fmt.Errorf("虚谷视图 %s.%s 没有可安全回放的 CREATE VIEW 定义", obj.Schema, obj.Name)
	}
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return invalid()
	}
	head := xuguRebuildCreateHead.FindStringSubmatchIndex(raw)
	if len(head) != 6 {
		return invalid()
	}
	matches := func(got, expected string) bool {
		return got == expected || foldNames && strings.EqualFold(got, expected)
	}
	first := xuguRebuildIdentifier(raw[head[2]:head[3]])
	if head[4] >= 0 {
		if !matches(first, obj.Schema) {
			return invalid()
		}
		first = xuguRebuildIdentifier(raw[head[4]:head[5]])
	}
	if !matches(first, obj.Name) {
		return invalid()
	}
	suffix := strings.TrimSpace(raw[head[1]:])
	suffix = strings.TrimSpace(strings.TrimSuffix(suffix, ";"))
	tokens, err := nativeSQLTokens(suffix)
	if err != nil || len(tokens) < 2 || slices.Contains(tokens, ";") {
		return invalid()
	}
	for _, token := range tokens {
		// Ordinary strings with a backslash can change lexical meaning with
		// the configured BACKSLASH_ESCAPE mode. Q literals are unambiguous.
		if strings.HasPrefix(token, "'") && strings.ContainsRune(token, '\\') {
			return invalid()
		}
	}
	if !xuguViewQuery(tokens) {
		return invalid()
	}
	return "CREATE VIEW " + dialect.NewXugu().QualifyTable(obj.Schema, obj.Name) + " " + suffix, nil
}

func xuguViewQuery(tokens []string) bool {
	if len(tokens) > 0 && tokens[0] == "(" {
		columns, rest := xuguRebuildColumnList(tokens)
		if len(columns) == 0 {
			return false
		}
		tokens = rest
	}
	return len(tokens) >= 3 && strings.EqualFold(tokens[0], "AS") &&
		(strings.EqualFold(tokens[1], "SELECT") || strings.EqualFold(tokens[1], "WITH") || tokens[1] == "(")
}

// RebuildStatement validates the planned source CREATE before the live view
// is removed, while selecting the previously observed physical spelling.
func (v XuguRebuildView) RebuildStatement(ddl dialect.Statement) (dialect.Statement, error) {
	create, err := xuguRebuildCreateViewSQLMatching(v.Object, ddl.SQL, v.FoldNames)
	return dialect.Statement{SQL: create}, err
}

// RestoreStatements returns the single view CREATE and qualified metadata SQL
// that can be recorded before the live view is removed.
func (v XuguRebuildView) RestoreStatements() ([]dialect.Statement, error) {
	create, err := xuguRebuildCreateViewSQL(v.Object, v.CreateSQL)
	if err != nil {
		return nil, err
	}
	statements := []dialect.Statement{{SQL: create}}
	if v.Comment == nil {
		return statements, nil
	}
	comment, err := v.commentStatement()
	if err != nil {
		return nil, err
	}
	return append(statements, comment), nil
}

func (v XuguRebuildView) commentStatement() (dialect.Statement, error) {
	quoted, err := sqlsyntax.QuoteXuguString(*v.Comment)
	if err != nil {
		return dialect.Statement{}, err
	}
	qualified := dialect.NewXugu().QualifyTable(v.Object.Schema, v.Object.Name)
	return dialect.Statement{SQL: "COMMENT ON VIEW " + qualified + " IS " + quoted}, nil
}

func sameXuguViewMetadata(a, b XuguRebuildView) bool {
	commentMatches := a.Comment == nil && b.Comment == nil ||
		a.Comment != nil && b.Comment != nil && *a.Comment == *b.Comment
	return a.OwnerID == b.OwnerID && a.ownership() == b.ownership() && commentMatches
}

// XuguRebuildDropError reports whether compensation may be needed even though
// the DROP raised an error. A lost connection or ledger error still propagates.
type XuguRebuildDropError struct {
	Err            error
	OutcomeUnknown bool
	Dropped        bool
}

func (e *XuguRebuildDropError) Error() string { return e.Err.Error() }
func (e *XuguRebuildDropError) Unwrap() error { return e.Err }

const xuguRebuildViewPresenceSQL = `SELECT v.VIEW_ID FROM DBA_VIEWS v
 JOIN DBA_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
 WHERE v.DB_ID=CURRENT_DB_ID AND v.DB_ID=? AND v.SCHEMA_ID=? AND s.SCHEMA_NAME=? AND v.VIEW_NAME=?`

func (w *XuguWriter) DropXuguRebuildView(ctx context.Context, v XuguRebuildView) error {
	if err := w.checkXuguRebuildViewIdentity(v.Object); err != nil {
		return err
	}
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return err
	}
	now, err := w.readXuguRebuildViewOn(ctx, conn, v.Object)
	if err != nil {
		conn.Close()
		return err
	}
	if now.Object != v.Object || now.CreateSQL != v.CreateSQL || !sameXuguViewMetadata(now, v) || !slices.Equal(now.Columns, v.Columns) {
		conn.Close()
		return fmt.Errorf("虚谷视图 %s.%s 的快照已过期", v.Object.Schema, v.Object.Name)
	}
	qualified := w.Dialect().QualifyTable(v.Object.Schema, v.Object.Name)
	_, execErr := execObserved(ctx, conn, "DROP VIEW "+qualified+" RESTRICT")
	conn.Close()

	var id int64
	probeErr := w.db.QueryRowContext(ctx, xuguRebuildViewPresenceSQL, v.Object.DBID, v.Object.SchemaID, v.Object.Schema, v.Object.Name).Scan(&id)
	switch {
	case errors.Is(probeErr, sql.ErrNoRows):
		if execErr == nil {
			return nil
		}
		return &XuguRebuildDropError{Err: execErr, Dropped: true}
	case probeErr != nil:
		return &XuguRebuildDropError{
			Err:            errors.Join(execErr, fmt.Errorf("无法确认虚谷视图 %s 的删除结果: %w", qualified, probeErr)),
			OutcomeUnknown: true,
		}
	case id != v.Object.ID:
		return &XuguRebuildDropError{
			Err:     errors.Join(execErr, fmt.Errorf("虚谷视图 %s 在删除期间已更换对象身份", qualified)),
			Dropped: true,
		}
	case execErr != nil:
		return execErr
	default:
		return fmt.Errorf("虚谷视图 %s 在执行删除后仍存在", qualified)
	}
}

const xuguRebuildViewScopeSQL = `SELECT DB_ID, SCHEMA_ID, SCHEMA_NAME, CURRENT_USERID
 FROM DBA_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=?`

func withXuguRebuildCurrentSchema(ctx context.Context, conn *sql.Conn, schema string, fn func() error) error {
	var previous string
	if err := conn.QueryRowContext(ctx, "SHOW CURRENT SCHEMA").Scan(&previous); err != nil {
		return err
	}
	if previous == schema {
		return fn()
	}
	quote := dialect.NewXugu().QuoteIdent
	if _, err := conn.ExecContext(ctx, "SET CURRENT SCHEMA "+quote(schema)); err != nil {
		// A failed command may already have changed the session.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return fmt.Errorf("设置虚谷视图恢复的会话 schema %s: %w", schema, err)
	}
	defer func() {
		reset, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(reset, "SET CURRENT SCHEMA "+quote(previous)); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn()
}

func (w *XuguWriter) CreateXuguRebuildView(ctx context.Context, v XuguRebuildView, ddl dialect.Statement) error {
	_, err := w.createXuguRebuildView(ctx, v, ddl)
	return err
}

func (w *XuguWriter) createXuguRebuildView(ctx context.Context, v XuguRebuildView, ddl dialect.Statement) (XuguRebuildView, error) {
	var created XuguRebuildView
	if err := w.checkXuguRebuildViewIdentity(v.Object); err != nil {
		return created, err
	}
	create, err := v.RebuildStatement(ddl)
	if err != nil {
		return created, err
	}
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return created, err
	}
	defer conn.Close()
	var dbID, schemaID, currentUser int64
	var schema string
	if err := conn.QueryRowContext(ctx, xuguRebuildViewScopeSQL, w.schema).Scan(&dbID, &schemaID, &schema, &currentUser); err != nil {
		return created, err
	}
	if dbID != v.Object.DBID || schemaID != v.Object.SchemaID || schema != v.Object.Schema {
		return created, fmt.Errorf("虚谷视图 %s.%s 的恢复目标已变化", v.Object.Schema, v.Object.Name)
	}
	ownership, err := w.readXuguRebuildOwnership(ctx, conn, v.Object, v.OwnerID, currentUser)
	if err != nil {
		return created, err
	}
	if ownership != v.ownership() {
		return created, fmt.Errorf("虚谷视图 %s.%s 的恢复属主或登录身份已变化", v.Object.Schema, v.Object.Name)
	}
	var id int64
	err = conn.QueryRowContext(ctx, xuguRebuildViewPresenceSQL, dbID, schemaID, schema, v.Object.Name).Scan(&id)
	if err == nil {
		return created, fmt.Errorf("虚谷视图 %s.%s 已存在，拒绝覆盖", schema, v.Object.Name)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return created, err
	}
	err = withXuguRebuildCurrentSchema(ctx, conn, schema, func() error {
		if _, err := execObserved(ctx, conn, create.SQL); err != nil {
			return err
		}
		var err error
		created, err = w.readXuguRebuildViewOn(ctx, conn, v.Object)
		if err != nil {
			return err
		}
		if created.Object.ID == v.Object.ID || created.OwnerID != v.OwnerID || created.ownership() != v.ownership() {
			return fmt.Errorf("虚谷视图 %s.%s 的新对象身份或属主不符，未恢复注释", schema, v.Object.Name)
		}
		if sameXuguViewMetadata(created, v) {
			return nil
		}
		if created.Comment != nil || v.Comment == nil {
			return fmt.Errorf("虚谷视图 %s.%s 已存在不同的注释，拒绝覆盖", schema, v.Object.Name)
		}
		comment, err := v.commentStatement()
		if err != nil {
			return err
		}
		err = conn.QueryRowContext(ctx, xuguRebuildViewPresenceSQL, dbID, schemaID, schema, v.Object.Name).Scan(&id)
		if err != nil {
			return err
		}
		if id != created.Object.ID {
			return fmt.Errorf("虚谷视图 %s.%s 的新对象身份已变化，未恢复注释", schema, v.Object.Name)
		}
		if _, err := execObserved(ctx, conn, comment.SQL); err != nil {
			return err
		}
		actual, err := w.readXuguRebuildViewOn(ctx, conn, v.Object)
		if err != nil {
			return err
		}
		if actual.Object != created.Object || !sameXuguViewMetadata(actual, v) {
			return fmt.Errorf("虚谷视图 %s.%s 的恢复对象或注释与快照不符", schema, v.Object.Name)
		}
		created = actual
		return nil
	})
	return created, err
}

func (w *XuguWriter) RestoreXuguRebuildView(ctx context.Context, v XuguRebuildView) error {
	if err := w.checkXuguRebuildViewIdentity(v.Object); err != nil {
		return err
	}
	statements, err := v.RestoreStatements()
	if err != nil {
		return err
	}
	current, err := w.readXuguRebuildView(ctx, v.Object)
	if err == nil {
		if current.CreateSQL == v.CreateSQL && sameXuguViewMetadata(current, v) && slices.Equal(current.Columns, v.Columns) {
			return nil
		}
		return fmt.Errorf("虚谷视图 %s.%s 已存在且不同于快照，拒绝覆盖", v.Object.Schema, v.Object.Name)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	current, err = w.createXuguRebuildView(ctx, v, statements[0])
	if err != nil {
		return err
	}
	if current.CreateSQL != v.CreateSQL || !slices.Equal(current.Columns, v.Columns) {
		return fmt.Errorf("虚谷视图 %s.%s 恢复后的定义或列与快照不符", v.Object.Schema, v.Object.Name)
	}
	return nil
}

func (w *XuguWriter) VerifyXuguRebuildView(ctx context.Context, v XuguRebuildView) error {
	current, err := w.readXuguRebuildView(ctx, v.Object)
	if err != nil {
		return err
	}
	if !sameXuguViewMetadata(current, v) {
		return fmt.Errorf("虚谷视图 %s.%s 的属主或注释与快照不符", v.Object.Schema, v.Object.Name)
	}
	return nil
}
