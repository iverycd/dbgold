package driver

import (
	"dbgold/driver/dameng"
	"dbgold/driver/gaussdb"
	"dbgold/driver/highgo"
	"dbgold/driver/mongodb"
	"dbgold/driver/mysql"
	"dbgold/driver/oracle"
	"dbgold/driver/oscar"
	"dbgold/driver/postgres"
	"dbgold/driver/sqlserver"
	"dbgold/driver/xugu"
	"fmt"
)

func NewDriver(dbType string) (Driver, error) {
	switch dbType {
	case "mongodb":
		return mongodb.New(), nil
	case "gbase8a":
		// Share the wire protocol, without exposing MySQL's optional schema
		// or routine export interfaces on a target-only connection.
		return struct{ Driver }{mysql.New()}, nil
	case "mysql":
		return mysql.New(), nil
	case "postgres":
		return postgres.New(), nil
	case "oracle":
		return oracle.New(), nil
	case "sqlserver":
		return sqlserver.New(), nil
	case "gaussdb":
		return gaussdb.New(), nil
	case "seabox":
		return postgres.New(), nil
	case "dameng":
		return dameng.New(), nil
	case "highgo":
		return highgo.New(), nil
	case "vastbase":
		return postgres.New(), nil
	case "gbase":
		return postgres.New(), nil
	case "kingbase":
		return postgres.New(), nil
	case "xugu":
		return xugu.New(), nil
	case "oscar":
		return oscar.New(), nil
	default:
		return nil, fmt.Errorf("unsupported db type: %s", dbType)
	}
}
