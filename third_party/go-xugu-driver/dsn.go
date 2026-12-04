package xugu

import "gitee.com/XuguDB/go-xugu-driver/session"

// ParseDSN parses a key=value; connection string (SQLGO-DRV-04).
func ParseDSN(dsn string) (*session.Options, error) {
	return session.ParseDSN(dsn)
}
