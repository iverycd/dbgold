// datamigrate/target/mysql.go
package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	mysql "github.com/go-sql-driver/mysql"
)

// MySQLWriter 实现 Writer 接口,写入到 MySQL 数据库。
type MySQLWriter struct {
	db                  *sql.DB
	schema              string // 目标 database(MySQL 的 schema 即 database)
	srcType             string
	valueConv           valueconv.ValueConverter
	dia                 dialect.Dialect
	clientMaxPacket     int64
	oscarFoldTableNames bool
	oscarMySQLVersion   string
	oscarMaxPacket      int64
}

// NewMySQL 创建并连接 MySQL Writer。
// dsn 格式:user:password@tcp(host:port)/database?parseTime=true&charset=utf8mb4
// schema 为目标 database 名;为空时使用 DSN 中的默认库。
func NewMySQL(dsn, schema string, pool ConnPoolConfig) (*MySQLWriter, error) {
	return NewMySQLContext(context.Background(), dsn, schema, pool)
}

// NewMySQLContext bounds the initial connection check by the caller's context.
func NewMySQLContext(ctx context.Context, dsn, schema string, pool ConnPoolConfig) (*MySQLWriter, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	pool.applyTo(db)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return &MySQLWriter{
		db:              db,
		schema:          schema,
		valueConv:       valueconv.NewMySQL(),
		dia:             dialect.NewMySQL(),
		clientMaxPacket: int64(cfg.MaxAllowedPacket),
	}, nil
}

// SetSourceType 由 Migrator 注入源库类型(reader.DBType())。
func (w *MySQLWriter) SetSourceType(srcType string) { w.srcType = srcType }

// Dialect 返回 MySQL 方言。
func (w *MySQLWriter) Dialect() dialect.Dialect { return w.dia }

func (w *MySQLWriter) Close() error   { return w.db.Close() }
func (w *MySQLWriter) DBType() string { return "mysql" }

// quoteIdent 反引号转义。
func (w *MySQLWriter) quoteIdent(name string) string {
	return fmt.Sprintf("`%s`", strings.ReplaceAll(name, "`", "``"))
}

// qualifiedTable 返回带 database 前缀的表名,schema 为空时只返回表名。
func (w *MySQLWriter) qualifiedTable(table string) string {
	if w.schema == "" {
		return w.quoteIdent(table)
	}
	return w.quoteIdent(w.schema) + "." + w.quoteIdent(table)
}

// CreateTable 执行建表 DDL(dialect 用 ";\n" 连接 DROP + CREATE 两句)。
// DROP TABLE IF EXISTS 不会因表不存在报错。
func (w *MySQLWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	return w.execStatements(ctx, stmts)
}

func (w *MySQLWriter) execStatements(ctx context.Context, stmts []dialect.Statement) error {
	if len(stmts) == 0 {
		return nil
	}
	var session func(context.Context) (*sql.Conn, func(), error)
	switch {
	case w.srcType == "sqlserver":
		session = func(ctx context.Context) (*sql.Conn, func(), error) {
			conn, _, restore, err := w.sqlServerMySQLSession(ctx)
			return conn, restore, err
		}
	case w.srcType == "oscar":
		session = w.oscarSession
	case source.IsPGFamily(w.srcType):
		session = w.pgSession
	}
	var executor sqlExecutor = w.db
	if session != nil {
		conn, restore, err := session(ctx)
		if err != nil {
			return err
		}
		defer restore()
		executor = conn
	}
	for _, s := range stmts {
		if _, err := execObserved(ctx, executor, s.SQL); err != nil {
			return fmt.Errorf("执行 MySQL DDL [%s]: %w", s.SQL, err)
		}
	}
	return nil
}
