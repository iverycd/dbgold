// Package fixture configures the loopback-only CDC integration databases.
package fixture

import (
	"fmt"
	"os"
	"strconv"
)

func Port(name string, fallback int) int {
	v, exists := os.LookupEnv(name)
	if !exists {
		return fallback
	}
	n, err := strconv.ParseUint(v, 10, 16)
	if err != nil || n == 0 {
		panic(fmt.Sprintf("invalid test port %s", name))
	}
	return int(n)
}

var (
	MySQLPort    = Port("CDC_MYSQL_PORT", 13306)
	PostgresPort = Port("CDC_POSTGRES_PORT", 15432)
	MySQLAdmin   = fmt.Sprintf("root:rootpass@tcp(127.0.0.1:%d)/cdc_source?parseTime=true&charset=utf8mb4", MySQLPort)
	MySQLCDC     = fmt.Sprintf("cdc:cdcpass@tcp(127.0.0.1:%d)/cdc_source?parseTime=true&charset=utf8mb4", MySQLPort)
	Postgres     = fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=postgrespass dbname=cdc_target sslmode=disable", PostgresPort)
)
