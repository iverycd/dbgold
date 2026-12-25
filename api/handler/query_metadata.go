package handler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	xg "dbgold/driver/xugu"
	"dbgold/internal/jdbcbridge"
	"dbgold/internal/pgschema"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

type queryObject struct {
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	Parent         string   `json:"parent,omitempty"`
	Signature      string   `json:"signature,omitempty"`
	MatchedColumns []string `json:"matched_columns,omitempty"`
}

type queryColumn struct {
	Name       string `json:"name"`
	DataType   string `json:"data_type"`
	Nullable   bool   `json:"nullable"`
	PrimaryKey bool   `json:"primary_key"`
}

type queryCapability struct {
	DBType        string   `json:"db_type"`
	Dialect       string   `json:"dialect"`
	CatalogMode   string   `json:"catalog_mode"`
	NamespaceMode string   `json:"namespace_mode"`
	ObjectTypes   []string `json:"object_types"`
}

func queryEngineCapabilities(product string) (queryCapability, bool) {
	c := queryCapability{DBType: product, Dialect: product, CatalogMode: "list", NamespaceMode: "schema",
		ObjectTypes: []string{"table", "view", "function", "procedure", "trigger", "index", "constraint"}}
	switch {
	case source.IsPGFamily(product):
		c.Dialect = "postgres"
		c.ObjectTypes = append(c.ObjectTypes, "sequence", "materialized_view")
	case product == "mysql":
		c.NamespaceMode = "database"
	case product == "sqlserver":
		c.NamespaceMode = "qualify"
		c.ObjectTypes = append(c.ObjectTypes, "sequence")
	case product == "oracle" || product == "dameng":
		c.CatalogMode = "fixed"
		c.ObjectTypes = append(c.ObjectTypes, "sequence", "materialized_view")
	case product == "oscar" || product == "xugu":
		c.CatalogMode = "manual"
		c.ObjectTypes = append(c.ObjectTypes, "sequence")
		if product == "oscar" {
			c.ObjectTypes = append(c.ObjectTypes, "materialized_view")
		}
	default:
		return c, false
	}
	return c, true
}

func ListQueryCapabilities(c *gin.Context) {
	var result []queryCapability
	for _, product := range []string{"mysql", "postgres", "oracle", "sqlserver", "gaussdb", "dameng", "seabox", "highgo", "vastbase", "gbase", "kingbase", "xugu", "oscar"} {
		info, _ := queryEngineCapabilities(product)
		result = append(result, info)
	}
	c.JSON(http.StatusOK, result)
}

// The catalog belongs to this worksheet. Changing it must never update the saved connection.
func queryCatalogConnection(conn *store.Connection, catalog string) (*store.Connection, error) {
	result := *conn
	capability, supported := queryEngineCapabilities(conn.DBType)
	if !supported {
		return nil, fmt.Errorf("查询中心暂不支持 %s", conn.DBType)
	}
	if catalog == "" || catalog == conn.Database {
		return &result, nil
	}
	if capability.CatalogMode == "fixed" {
		return nil, fmt.Errorf("%s 的服务或实例由连接确定，请选择 Schema", conn.DBType)
	}
	if strings.IndexFunc(catalog, unicode.IsControl) >= 0 {
		return nil, errors.New("数据库名称包含控制字符")
	}
	if conn.DBType == "oscar" && strings.ContainsAny(catalog, "/?;") {
		return nil, errors.New("Oscar 数据库名称不能包含 /、? 或 ;")
	}
	result.Database = catalog
	if conn.DBType == "xugu" {
		if _, err := xg.BuildDSN(result.Host, result.Port, result.Database, result.Username, result.Password); err != nil {
			return nil, err
		}
	}
	return &result, nil
}

func openQueryDB(conn *store.Connection) (*sql.DB, error) {
	var driver string
	switch conn.DBType {
	case "mysql", "oracle", "sqlserver", "xugu":
		driver = conn.DBType
	case "dameng":
		driver = "dm"
	default:
		if !source.IsPGFamily(conn.DBType) {
			return nil, fmt.Errorf("%s 需要专用查询驱动", conn.DBType)
		}
		driver = pgCompatibleDriverName(conn.DBType)
	}
	if conn.DBType == "xugu" {
		dsn, err := xg.BuildDSN(conn.Host, conn.Port, conn.Database, conn.Username, conn.Password)
		if err != nil {
			return nil, err
		}
		return sql.Open(driver, dsn)
	}
	return sql.Open(driver, buildDSN(conn))
}

func setQueryNamespace(ctx context.Context, conn *sql.Conn, product, namespace string) error {
	if namespace == "" {
		return nil
	}
	if strings.ContainsRune(namespace, 0) {
		return errors.New("Schema 名称含空字符")
	}
	quoted := source.QuotePGIdent(namespace)
	var command string
	switch product {
	case "mysql":
		command = "USE " + quoteQueryMySQL(namespace)
	case "oracle":
		command = "ALTER SESSION SET CURRENT_SCHEMA = " + quoted
	case "dameng":
		command = "SET SCHEMA " + quoted
	case "xugu":
		command = "SET CURRENT SCHEMA " + quoted
	case "sqlserver":
		return nil // SQL Server resolves unqualified names using the login's default schema.
	default:
		if !source.IsPGFamily(product) {
			return fmt.Errorf("没有 %s 的原生 Schema 会话", product)
		}
		_, err := conn.ExecContext(ctx, `SELECT set_config('search_path', $1, false)`, quoted)
		return err
	}
	_, err := conn.ExecContext(ctx, command)
	return err
}

func quoteQueryMySQL(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func ListQueryCatalogs(c *gin.Context) {
	conn, ok := queryConnectionFromParam(c)
	if !ok {
		return
	}
	capability, _ := queryEngineCapabilities(conn.DBType)
	catalogs := []string{}
	if capability.CatalogMode == "list" {
		var err error
		catalogs, err = queryConnectionCatalogs(c.Request.Context(), conn)
		if err != nil {
			writeQueryGatewayError(c, err)
			return
		}
	} else if conn.Database != "" {
		catalogs = append(catalogs, conn.Database)
	}
	c.JSON(http.StatusOK, catalogs)
}

type metadataBridge interface {
	ListSchemas(context.Context, uint64) ([]string, error)
	OpenBoundCursor(context.Context, uint64, string, ...string) (uint64, error)
	FetchMigrationCursor(context.Context, uint64, int, int) ([][]any, bool, error)
	CloseCursor(context.Context, uint64) error
	CloseSession(context.Context, uint64) error
}

type metadataReader struct {
	product string
	db      *sql.DB
	bridge  metadataBridge
	session uint64
}

func openMetadata(ctx context.Context, conn *store.Connection) (*metadataReader, error) {
	r := &metadataReader{product: conn.DBType}
	var err error
	if conn.DBType == "oscar" {
		manager := jdbcbridge.Default()
		r.bridge = manager
		r.session, err = manager.OpenSession(ctx, jdbcbridge.SessionOptions{URL: buildDSN(conn), Username: conn.Username, Password: conn.Password, MaxOpenConns: 1, MaxIdleConns: 1})
	} else {
		r.db, err = openQueryDB(conn)
	}
	return r, err
}

func (r *metadataReader) close() {
	if r.db != nil {
		r.db.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.bridge.CloseSession(ctx, r.session)
}

type metadataParams struct{ namespace, name, kind, parent, signature, pattern string }

var metaToken = regexp.MustCompile(`:(namespace|name|kind|parent|signature|pattern)\b`)

func bindMetadata(product, query string, p metadataParams) (string, []string) {
	args := []string{}
	values := map[string]string{":namespace": p.namespace, ":name": p.name, ":kind": p.kind, ":parent": p.parent, ":signature": p.signature, ":pattern": p.pattern}
	bound := metaToken.ReplaceAllStringFunc(query, func(key string) string {
		args = append(args, values[key])
		switch {
		case source.IsPGFamily(product):
			return "$" + strconv.Itoa(len(args))
		case product == "oracle":
			return ":" + strconv.Itoa(len(args))
		case product == "sqlserver":
			return "@p" + strconv.Itoa(len(args))
		default:
			return "?"
		}
	})
	return bound, args
}

// Metadata queries select known catalog fields. JDBC and native drivers feed
// the same rows to the HTTP handlers, including empty strings for SQL NULL.
func (r *metadataReader) selectRows(ctx context.Context, query string, p metadataParams) ([][]string, error) {
	query, args := bindMetadata(r.product, query, p)
	out := [][]string{}
	if r.bridge != nil {
		cursor, err := r.bridge.OpenBoundCursor(ctx, r.session, query, args...)
		if err != nil {
			return nil, err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = r.bridge.CloseCursor(cleanup, cursor)
		}()
		for {
			page, done, e := r.bridge.FetchMigrationCursor(ctx, cursor, 128, 1<<20)
			if e != nil {
				return nil, e
			}
			for _, entry := range page {
				row := make([]string, len(entry))
				for i, v := range entry {
					switch val := v.(type) {
					case nil:
					case []byte:
						row[i] = string(val)
					default:
						row[i] = fmt.Sprint(val)
					}
				}
				out = append(out, row)
			}
			if done {
				return out, nil
			}
		}
	}
	return r.selectNativeRows(ctx, query, args)
}

func (r *metadataReader) selectNativeRows(ctx context.Context, query string, args []string) ([][]string, error) {
	out := [][]string{}
	params := make([]any, len(args))
	for i, arg := range args {
		params[i] = arg
	}
	rows, err := r.db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		values := make([]sql.NullString, len(names))
		dest := make([]any, len(names))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make([]string, len(values))
		for i, v := range values {
			row[i] = v.String
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func withQueryMetadata(c *gin.Context, f func(context.Context, *metadataReader, metadataParams) (any, error)) {
	conn, ok := queryConnectionFromParam(c)
	if !ok {
		return
	}
	conn, err := queryCatalogConnection(conn, c.Query("catalog"))
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), queryTimeout)
	defer cancel()
	r, err := openMetadata(ctx, conn)
	if err != nil {
		writeQueryGatewayError(c, err)
		return
	}
	defer r.close()
	p := metadataParams{namespace: c.Query("namespace"), name: c.Query("object"), kind: c.Query("type"), parent: c.Query("parent"), signature: c.Query("signature")}
	result, err := f(ctx, r, p)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "对象不存在或当前数据库用户无法读取其定义"})
		return
	}
	if err != nil {
		writeQueryGatewayError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func ListQueryNamespaces(c *gin.Context) {
	withQueryMetadata(c, func(ctx context.Context, r *metadataReader, p metadataParams) (any, error) {
		switch r.product {
		case "oscar":
			return r.bridge.ListSchemas(ctx, r.session)
		case "oracle":
			return oracleSchemas(ctx, r.db)
		}
		rows, err := r.selectRows(ctx, namespaceQuery(r.product), p)
		if err != nil {
			return nil, err
		}
		forStructure := c.Query("scope") == "schema_compare"
		names := []string{}
		for _, row := range rows {
			if len(row) != 1 {
				return nil, fmt.Errorf("Schema 目录列数不符")
			}
			if forStructure && !selectableStructureNamespace(r.product, row[0]) {
				continue
			}
			if !source.IsPGFamily(r.product) || !pgschema.IsHidden(row[0]) {
				names = append(names, row[0])
			}
		}
		return names, nil
	})
}

func requireMetadataParams(c *gin.Context, names ...string) bool {
	for _, name := range names {
		if c.Query(name) == "" {
			c.JSON(400, gin.H{"error": name + " is required"})
			return false
		}
	}
	return true
}

func ListQueryObjects(c *gin.Context) {
	if !requireMetadataParams(c, "namespace") {
		return
	}
	withQueryMetadata(c, func(ctx context.Context, r *metadataReader, p metadataParams) (any, error) {
		return r.objects(ctx, p, strings.TrimSpace(c.Query("q")))
	})
}

func (r *metadataReader) objects(ctx context.Context, p metadataParams, keyword string) ([]queryObject, error) {
	spec, err := r.catalog(ctx, p)
	if err != nil {
		return nil, err
	}
	rows, err := r.selectRows(ctx, spec.objects, p)
	if err != nil {
		return nil, err
	}
	matches := map[string][]string{}
	if keyword != "" {
		p.pattern = "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(keyword) + "%"
		q := "SELECT m_table,m_column FROM (" + spec.columns + ") m WHERE LOWER(m_column) LIKE LOWER(:pattern) ESCAPE '!' ORDER BY m_table,m_ordinal"
		cols, err := r.selectRows(ctx, q, p)
		if err != nil {
			return nil, err
		}
		for _, col := range cols {
			if len(col) != 2 {
				return nil, fmt.Errorf("字段搜索目录列数不符")
			}
			matches[col[0]] = append(matches[col[0]], col[1])
		}
	}
	out := []queryObject{}
	for _, row := range rows {
		if len(row) != 4 {
			return nil, fmt.Errorf("对象目录列数不符")
		}
		o := queryObject{Name: row[0], Type: strings.ToLower(row[1]), Parent: row[2], Signature: row[3]}
		if o.Type == "table" || o.Type == "view" || o.Type == "materialized_view" {
			o.MatchedColumns = matches[o.Name]
		}
		if keyword == "" || strings.Contains(strings.ToLower(o.Name), strings.ToLower(keyword)) || len(o.MatchedColumns) > 0 {
			out = append(out, o)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Parent != b.Parent {
			return a.Parent < b.Parent
		}
		return a.Signature < b.Signature
	})
	return out, nil
}

func metaBool(v string) bool {
	switch strings.ToLower(v) {
	case "true", "yes", "y", "1", "t":
		return true
	}
	return false
}

func (r *metadataReader) columns(ctx context.Context, spec metadataSQL, p metadataParams) ([]queryColumn, error) {
	rows, err := r.selectRows(ctx, "SELECT m_column,m_dtype,m_nullable,m_pk FROM ("+spec.columns+") m WHERE m_table=:name ORDER BY m_ordinal", p)
	if err != nil {
		return nil, err
	}
	out := make([]queryColumn, 0, len(rows))
	for _, row := range rows {
		if len(row) != 4 {
			return nil, fmt.Errorf("字段目录列数不符")
		}
		out = append(out, queryColumn{Name: row[0], DataType: row[1], Nullable: metaBool(row[2]), PrimaryKey: metaBool(row[3])})
	}
	if r.product == "xugu" && len(out) > 0 {
		// XuGu stores the whole key as a comma-separated SQL identifier list.
		// Lex it rather than matching substrings inside escaped K1/"K1" names.
		keys, err := r.selectRows(ctx, "SELECT k.DEFINE"+xgConstraintJoin+" AND t.TABLE_NAME=:name AND k.CONS_TYPE='P'", p)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			if len(key) != 1 {
				return nil, fmt.Errorf("虚谷主键目录列数不符")
			}
			tokens, err := sqlsyntax.Lex(key[0])
			if err != nil {
				return nil, err
			}
			for _, token := range tokens {
				if token.Kind == 'q' || token.Kind == 'i' && !token.Is("ASC") && !token.Is("DESC") {
					for i := range out {
						if out[i].Name == token.Identifier(true) {
							out[i].PrimaryKey = true
						}
					}
				}
			}
		}
	}
	return out, nil
}
func ListQueryColumns(c *gin.Context) {
	if !requireMetadataParams(c, "namespace", "object") {
		return
	}
	withQueryMetadata(c, func(ctx context.Context, r *metadataReader, p metadataParams) (any, error) {
		spec, err := r.catalog(ctx, p)
		if err != nil {
			return nil, err
		}
		return r.columns(ctx, spec, p)
	})
}

func GetQueryDefinition(c *gin.Context) {
	if !requireMetadataParams(c, "namespace", "object", "type") {
		return
	}
	withQueryMetadata(c, func(ctx context.Context, r *metadataReader, p metadataParams) (any, error) {
		caps, _ := queryEngineCapabilities(r.product)
		if !slices.Contains(caps.ObjectTypes, p.kind) {
			return nil, sql.ErrNoRows
		}
		return r.definition(ctx, p)
	})
}
