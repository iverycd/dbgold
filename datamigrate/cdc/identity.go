package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/go-mysql-org/go-mysql/client"
)

type identityReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readIdentity(ctx context.Context, db identityReader) (string, error) {
	var id string
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.server_uuid").Scan(&id); err != nil {
		return "", fmt.Errorf("读取 MySQL 实例标识失败: %w", err)
	}
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("MySQL 实例标识为空")
	}
	return id, nil
}

func CheckSourceIdentity(ctx context.Context, db identityReader, expected string) error {
	if expected == "" {
		return nil
	} // unmanaged callers or historical GTID checkpoints
	actual, err := readIdentity(ctx, db)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("源实例 UUID 已变化，不能直接续读，请确认日志连续性并重新核对基线")
	}
	return nil
}

// A server selected by a load balancer for COM_BINLOG_DUMP can differ from
// the SQL connection used to check the start. Verify on the actual wire.
func replicationIdentity(expected string) func(*client.Conn) error {
	if expected == "" {
		return nil
	}
	return func(c *client.Conn) error {
		res, err := c.Execute("SELECT @@GLOBAL.server_uuid")
		if err != nil {
			return err
		}
		defer res.Close()
		actual, err := res.GetString(0, 0)
		if err != nil {
			return err
		}
		if !strings.EqualFold(expected, actual) {
			return fmt.Errorf("复制连接的源实例 UUID 与任务不符，拒绝读取日志")
		}
		return nil
	}
}

// Bootstrap historically transferred tables and sequences to a role named
// after the schema. Schemas need not have a matching role. In that case
// leave both objects owned by their creator, including PostgreSQL's public.
func BootstrapChangeOwner(ctx context.Context, cfg Config) (bool, error) {
	if cfg.TargetDBType == "dameng" {
		return false, nil
	}
	db, err := openTargetDB(cfg)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var exists bool
	err = db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname=$1)", cfg.TargetSchema).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("核对目标 Schema 同名角色失败: %w", err)
	}
	return exists, nil
}

// Column names can change between preflight and the consistent snapshot.
// Recheck the authoritative snapshot before creating or replacing any table.
func ValidateBootstrapNames(ctx context.Context, cfg Config, snapshot SourceSchemaSnapshot) error {
	tables, err := snapshot.TableInfos(cfg.SourceDatabase, nil)
	if err != nil {
		return err
	}
	db, err := openTargetDB(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	limit, err := targetIdentifierLimit(ctx, db, cfg)
	if err != nil {
		return err
	}
	var issues []string
	if cfg.TargetDBType == "dameng" {
		// Per-table unsupported names remain ordinary bootstrap failures.
		issues = validateDamengNameCollisions(cfg, tables)
	} else {
		issues = validateTargetNames(cfg, tables, limit)
	}
	if len(issues) > 0 {
		return fmt.Errorf("快照表或列映射存在冲突: %s", strings.Join(issues, "、"))
	}
	return nil
}
