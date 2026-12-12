package source

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	highgo "dbgold/internal/highgopq"
	opengauss "gitee.com/opengauss/openGauss-connector-go-pq"
	"github.com/lib/pq"
)

// NewMongoSourceContext opens a SQL source for raw document scans. The context
// bounds startup only. Later scans use their own task context. Oscar uses its
// existing JDBC constructor, which takes credentials separately.
func NewMongoSourceContext(ctx context.Context, product, dsn, scope string, pool ConnPoolConfig) (Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var db *sql.DB
	var err error
	switch product {
	case "mysql", "oracle", "sqlserver":
		db, err = sql.Open(product, dsn)
	case "dameng":
		db, err = sql.Open("dm", dsn)
	default:
		if !IsPGFamily(product) {
			return nil, fmt.Errorf("不支持 %s 到 MongoDB 的 SQL 源连接", product)
		}
		db, err = openMongoPGSource(ctx, product, dsn)
	}
	if err != nil {
		return nil, err
	}
	return initializeMongoSource(ctx, db, product, scope, pool)
}

func initializeMongoSource(ctx context.Context, db *sql.DB, product, scope string, pool ConnPoolConfig) (Reader, error) {
	if IsPGFamily(product) {
		// Keep the same catalog profile and default schema as NewPostgresProduct.
		r, err := initializePostgresReader(ctx, db, product, scope, pool, pgMetadataLegacy)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		return r, nil
	}
	pool.applyTo(db)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	switch product {
	case "mysql":
		return &MySQLReader{db: db, dbName: scope}, nil
	case "sqlserver":
		return WrapSQLServerForMySQL(&SQLServerReader{db: db, dbName: scope}), nil
	case "dameng":
		return &DaMengReader{db: db, schema: scope}, nil
	case "oracle":
		version := detectOracleMajorVersionContext(ctx, db)
		if err := ctx.Err(); err != nil {
			_ = db.Close()
			return nil, err
		}
		return &OracleReader{db: db, owner: strings.ToUpper(scope), version: version}, nil
	}
	_ = db.Close()
	return nil, fmt.Errorf("不支持的 MongoDB 迁移源类型 %s", product)
}

// Use connectors directly: the PG drivers' legacy Driver.Open implementations
// dial with context.Background. Bound the subsequent login handshake too, even
// when the peer accepts a socket but never sends its startup response.
func openMongoPGSource(ctx context.Context, product, dsn string) (*sql.DB, error) {
	timeout := 30 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	seconds := max(1, (timeout+time.Second-1)/time.Second)
	dsn += " connect_timeout=" + strconv.Itoa(int(seconds))
	switch product {
	case "gaussdb":
		cfg, err := opengauss.ParseConfig(dsn)
		if err != nil {
			return nil, err
		}
		// openGauss applies connect_timeout to the dial only, but clears
		// the socket deadline after login just like pq.
		dial := cfg.DialFunc
		cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			deadline := time.Now().Add(cfg.ConnectTimeout)
			if at, ok := ctx.Deadline(); ok && at.Before(deadline) {
				deadline = at
			}
			if err := conn.SetDeadline(deadline); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		}
		connector, err := opengauss.NewConnectorConfig(cfg)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(mongoPGConnector{connector}), nil
	case "highgo":
		connector, err := highgo.NewConnector(dsn)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(mongoPGConnector{connector}), nil
	default:
		connector, err := pq.NewConnector(dsn)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(mongoPGConnector{connector}), nil
	}
}

// PG startup reads after dialing may only observe the socket deadline.
// Let a cancelled task return immediately and close any late connection
// instead of handing it back to the pool. The handshake deadline above
// bounds the lifetime of the pending Connect call.
type mongoPGConnector struct{ driver.Connector }

func (c mongoPGConnector) Connect(ctx context.Context) (driver.Conn, error) {
	type result struct {
		conn driver.Conn
		err  error
	}
	ready := make(chan result)
	go func() {
		conn, err := c.Connector.Connect(ctx)
		select {
		case ready <- result{conn, err}:
		case <-ctx.Done():
			if err == nil && conn != nil {
				_ = conn.Close()
			}
		}
	}()
	select {
	case r := <-ready:
		return r.conn, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
