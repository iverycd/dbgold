package xugu

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"dbgold/driver/driverconfig"
	native "gitee.com/XuguDB/go-xugu-driver"
)

type Driver struct{ db *sql.DB }

func New() *Driver { return &Driver{} }

// BuildDSN verifies fields before composing the driver's semicolon-delimited
// syntax. The bundled parser has no quoting and trims every value.
func BuildDSN(host string, port int, database, username, password string) (string, error) {
	for _, field := range []struct{ name, value string }{
		{"主机", host}, {"数据库", database}, {"用户名", username}, {"密码", password},
	} {
		if strings.Contains(field.value, ";") || strings.TrimSpace(field.value) != field.value {
			return "", fmt.Errorf("虚谷连接的%s不支持分号或首尾空白", field.name)
		}
	}
	if host == "" || database == "" || username == "" || port < 1 || port > 65535 {
		return "", errors.New("虚谷连接需要有效的主机、端口、数据库和用户名")
	}
	return fmt.Sprintf("IP=%s;PORT=%d;DB=%s;USER=%s;PWD=%s;CHAR_SET=utf8;LOGIN_TIMEOUT=15", host, port, database, username, password), nil
}

func (d *Driver) Connect(ctx context.Context, opts driverconfig.ConnectOptions) error {
	db, err := sql.Open(native.DriverName, opts.DSN)
	if err != nil {
		return err
	}
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return err
	}
	d.db = db
	return nil
}

func (d *Driver) Ping(ctx context.Context) error {
	if d.db == nil {
		return errors.New("虚谷连接尚未打开")
	}
	return d.db.PingContext(ctx)
}

func (d *Driver) Close() error {
	if d.db == nil {
		return nil
	}
	return d.db.Close()
}
