package xugu

import (
	"context"
	"database/sql"
	"database/sql/driver"

	"gitee.com/XuguDB/go-xugu-driver/session"
)

const DriverName = "xugu"

func init() {
	sql.Register(DriverName, &XuguDriver{})
}

// Driver implements database/sql/driver.Driver and DriverContext (SQLGO-DRV-01/02/06).
type Driver struct{}

// XuguDriver is the go-xugu-driver v1.0.15 public name for Driver.
type XuguDriver = Driver

func (d *Driver) Open(name string) (driver.Conn, error) {
	c, err := d.OpenConnector(name)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (d *Driver) OpenConnector(name string) (driver.Connector, error) {
	opt, err := session.ParseDSN(name)
	if err != nil {
		return nil, err
	}
	return &connector{
		drv:  d,
		opt:  opt,
		pool: session.NewHostPool(opt.IPSCooldown),
	}, nil
}

type connector struct {
	drv  *Driver
	opt  *session.Options
	pool *session.HostPool
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, err := session.ConnectContext(ctx, c.opt, c.pool)
	if err != nil {
		return nil, wrapServer(err)
	}
	return &Conn{sess: sess, opt: c.opt}, nil
}

func (c *connector) Driver() driver.Driver { return c.drv }

// Re-export bind-side type codes (XG-MOD-02).
const (
	XG_C_NULL                   = 0
	XG_C_BOOL                   = 1
	XG_C_CHAR                   = 2
	XG_C_TINYINT                = 3
	XG_C_SHORT                  = 4
	XG_C_SMALLINT               = 4
	XG_C_INTEGER                = 5
	XG_C_BIGINT                 = 6
	XG_C_FLOAT                  = 7
	XG_C_DOUBLE                 = 8
	XG_C_NUMERIC                = 9
	XG_C_DATE                   = 10
	XG_C_TIME                   = 11
	XG_C_TIME_TZ                = 12
	XG_C_DATETIME               = 13
	XG_C_TIMESTAMP              = 13
	XG_C_DATETIME_TZ            = 14
	XG_C_BINARY                 = 15
	XG_C_NVARBINARY             = 18
	XG_C_INTERVAL               = 21
	DATETIME_ASLONG             = 23
	XG_C_INTERVAL_YEAR_TO_MONTH = 28
	XG_C_INTERVAL_DAY_TO_SECOND = 31
	XG_C_LOB                    = 40
	XG_C_CLOB                   = 41
	XG_C_BLOB                   = 42
	XG_C_REFCUR                 = 58
	XG_C_NCHAR                  = 62
	XG_C_CHARN1                 = 63
)
