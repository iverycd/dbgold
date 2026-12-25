package target

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/go-sql-driver/mysql"
)

// GBase8aWriter targets the GCluster endpoint. The existing GBaseWriter is a
// distinct PostgreSQL-family product.
type GBase8aWriter struct {
	db                             *sql.DB
	schema, version                string
	autoSupported, timestampMicros bool
	packet                         int64
	mu                             sync.RWMutex
	plans                          map[string]GBase8aTablePlan
}

var _ Writer = (*GBase8aWriter)(nil)

var gbase8aVersion = regexp.MustCompile(`^9\.5\.3\.28(?:\.[0-9a-zA-Z]+)*$`)

// CheckGBase8aVersion requires a product-specific marker as well as a build
// number. GCluster can mask the latter, so a MySQL handshake is insufficient.
func CheckGBase8aVersion(ctx context.Context, db *sql.DB) (string, error) {
	var version string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return "", fmt.Errorf("读取 GBase 8a 版本: %w", err)
	}
	vars, err := gbase8aVariables(ctx, db, "SHOW VARIABLES LIKE '%version'")
	if err != nil {
		return "", err
	}
	visible, hasMarker := vars["gbase_show_version"]
	if !hasMarker && vars["gcluster_hash_version"] == "" {
		return "", fmt.Errorf("未检测到 GBase 8a 集群版本变量，请确认连接的是 GCluster")
	}
	if visible == "0" || strings.EqualFold(visible, "OFF") || strings.Contains(strings.ToUpper(version), "XXX") {
		return "", fmt.Errorf("GBase 8a 版本已隐藏，无法确认 9.5.3.28")
	}
	if !gbase8aVersion.MatchString(version) {
		return "", fmt.Errorf("目标 GBase 8a 版本 %q 不属于 9.5.3.28 系列", version)
	}
	return version, nil
}

func gbase8aVariables(ctx context.Context, db *sql.DB, q string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("读取 GBase 8a 系统变量: %w", err)
	}
	defer rows.Close()
	values := make(map[string]string)
	for rows.Next() {
		var key string
		var value sql.NullString
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		values[strings.ToLower(key)] = value.String
	}
	return values, rows.Err()
}

func NewGBase8a(ctx context.Context, dsn, schema string, pool ConnPoolConfig) (*GBase8aWriter, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("GBase 8a 连接配置无效: %w", err)
	}
	if schema != "" {
		cfg.DBName = schema
	}
	cfg.MultiStatements = false
	cfg.InterpolateParams = true
	cfg.ParseTime = false
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["charset"] = "utf8mb4"
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	pool.applyTo(db)
	w := &GBase8aWriter{db: db, schema: cfg.DBName, packet: int64(cfg.MaxAllowedPacket)}
	if err = w.connect(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return w, nil
}

func (w *GBase8aWriter) connect(ctx context.Context) error {
	if err := w.db.PingContext(ctx); err != nil {
		return fmt.Errorf("连接 GBase 8a: %w", err)
	}
	version, err := CheckGBase8aVersion(ctx, w.db)
	if err != nil {
		return err
	}
	w.version = version
	var actual sql.NullString
	if err = w.db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&actual); err != nil {
		return fmt.Errorf("读取 GBase 8a 当前数据库: %w", err)
	}
	if actual.String == "" || w.schema != "" && !strings.EqualFold(actual.String, w.schema) {
		return fmt.Errorf("GBase 8a 当前库 %q 与目标库 %q 不匹配", actual.String, w.schema)
	}
	switch strings.ToLower(actual.String) {
	case "gctmpdb", "information_schema", "gbase", "mysql", "performance_schema", "sys", "gclusterdb":
		return fmt.Errorf("GBase 8a 系统库 %q 不能作为迁移目标", actual.String)
	}
	w.schema = actual.String
	vars, err := gbase8aVariables(ctx, w.db, "SHOW VARIABLES WHERE Variable_name IN ('autocommit','max_allowed_packet','_gbase_auto_increment_allow_insert','_gbase_timestamp_append_prec','_gbase_auto_increment_base','auto_increment_increment','auto_increment_offset')")
	if err != nil {
		return err
	}
	if !strings.EqualFold(vars["autocommit"], "ON") && vars["autocommit"] != "1" {
		return fmt.Errorf("GBase 8a 写入需要自动提交会话")
	}
	_, allowExplicit := vars["_gbase_auto_increment_allow_insert"]
	w.autoSupported = allowExplicit && vars["_gbase_auto_increment_base"] == "0" &&
		vars["auto_increment_increment"] == "1" && vars["auto_increment_offset"] == "1"
	w.timestampMicros = strings.EqualFold(vars["_gbase_timestamp_append_prec"], "ON") || vars["_gbase_timestamp_append_prec"] == "1"
	packet, err := strconv.ParseInt(vars["max_allowed_packet"], 10, 64)
	if err != nil || packet <= 0 {
		return fmt.Errorf("无法确认 GBase 8a 的 max_allowed_packet")
	}
	if w.packet <= 0 || packet < w.packet {
		w.packet = packet
	}
	return nil
}

func (w *GBase8aWriter) DB() *sql.DB              { return w.db }
func (w *GBase8aWriter) Schema() string           { return w.schema }
func (w *GBase8aWriter) Version() string          { return w.version }
func (w *GBase8aWriter) DBType() string           { return "gbase8a" }
func (w *GBase8aWriter) Dialect() dialect.Dialect { return dialect.NewGBase8a() }
func (w *GBase8aWriter) Close() error             { return w.db.Close() }
func (w *GBase8aWriter) qualified(table string) string {
	return w.Dialect().QualifyTable(w.schema, table)
}

func (w *GBase8aWriter) SchemaExists(ctx context.Context, schema string) (bool, error) {
	var n int
	err := w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", schema).Scan(&n)
	return n > 0, err
}

func (w *GBase8aWriter) TableExists(ctx context.Context, table string) (bool, error) {
	var kind string
	err := w.db.QueryRowContext(ctx, "SELECT TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", w.schema, table).Scan(&kind)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取目标表 %s: %w", table, err)
	}
	if !strings.EqualFold(kind, "BASE TABLE") {
		return false, fmt.Errorf("目标同名对象 %s 为 %s，不能作为普通表迁移", table, kind)
	}
	return true, nil
}

func (w *GBase8aWriter) CountRows(ctx context.Context, table string) (int64, error) {
	var n int64
	err := w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+w.qualified(table)).Scan(&n)
	return n, err
}

func (w *GBase8aWriter) DropTable(ctx context.Context, table string) error {
	_, err := execObserved(ctx, w.db, "DROP TABLE "+w.qualified(table))
	return err
}

func (w *GBase8aWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	if len(stmts) == 0 {
		return fmt.Errorf("GBase 8a 缺少建表语句")
	}
	for _, s := range stmts {
		if _, err := execObserved(ctx, w.db, s.SQL); err != nil {
			return err
		}
	}
	return nil
}

func GBase8aIndexWarning(idx source.IndexInfo) string { return dialect.GBase8aIndexWarning(idx) }
func (w *GBase8aWriter) CreateIndex(ctx context.Context, idx source.IndexInfo) error {
	if reason := GBase8aIndexWarning(idx); reason != "" {
		return fmt.Errorf("索引 %s: %s", idx.IndexName, reason)
	}
	if err := w.CreateTable(ctx, w.Dialect().IndexStatements(w.schema, idx)); err != nil {
		return err
	}
	var column, kind string
	var nonUnique int
	err := w.db.QueryRowContext(ctx, "SELECT COLUMN_NAME, NON_UNIQUE, INDEX_TYPE FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND INDEX_NAME=?", w.schema, idx.TableName, idx.IndexName).Scan(&column, &nonUnique, &kind)
	if err != nil {
		return fmt.Errorf("核对目标索引 %s: %w", idx.IndexName, err)
	}
	if !strings.EqualFold(column, idx.Columns[0]) || nonUnique != 1 || !strings.EqualFold(kind, "GLOBAL HASH") {
		return fmt.Errorf("目标索引 %s 与计划的单列全局哈希索引不一致", idx.IndexName)
	}
	return nil
}
func (w *GBase8aWriter) CreateView(ctx context.Context, v source.ViewInfo) error {
	if v.Unsupported != "" || strings.TrimSpace(v.Definition) == "" {
		return fmt.Errorf("视图 %s 定义不可用: %s", v.ViewName, v.Unsupported)
	}
	return w.CreateTable(ctx, w.Dialect().ViewStatements(w.schema, v))
}

func (*GBase8aWriter) CreateSequence(context.Context, source.SequenceInfo, string) error {
	return fmt.Errorf("GBase 8a 自增属性需在建表时声明")
}
func (w *GBase8aWriter) CreateComment(ctx context.Context, cm source.CommentInfo) error {
	if len(cm.Comment) > 2000 || strings.ContainsRune(cm.Comment, 0) {
		return fmt.Errorf("GBase 8a 注释过长或包含 NUL")
	}
	stmts, err := GenerateRepairComment(ctx, w, cm)
	if err != nil {
		return err
	}
	// Reuse the SHOW CREATE rewrite and its private SQL-quoting session,
	// retaining defaults and AUTO_INCREMENT on the existing target column.
	if err := (&MySQLWriter{db: w.db}).ExecuteCommentStatements(ctx, stmts); err != nil {
		return err
	}
	var comment string
	if cm.ColumnName == "" {
		err = w.db.QueryRowContext(ctx, "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?", w.schema, cm.TableName).Scan(&comment)
	} else {
		err = w.db.QueryRowContext(ctx, "SELECT COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME=?", w.schema, cm.TableName, cm.ColumnName).Scan(&comment)
	}
	if err != nil {
		return fmt.Errorf("核对目标表 %s 的注释: %w", cm.TableName, err)
	}
	if comment != cm.Comment {
		return fmt.Errorf("目标表 %s 的注释与源定义不一致", cm.TableName)
	}
	return nil
}
func (*GBase8aWriter) CreateForeignKey(context.Context, source.FKInfo) error {
	return fmt.Errorf("GBase 8a 无法等价执行 MySQL 外键")
}
func (*GBase8aWriter) AlterDistribute(context.Context, string, []string) error {
	return fmt.Errorf("GBase 8a 分布方式需在建表时声明")
}
func (*GBase8aWriter) ChangeOwner(context.Context, string, string, string) error {
	return fmt.Errorf("GBase 8a 迁移不支持更改所有者")
}
