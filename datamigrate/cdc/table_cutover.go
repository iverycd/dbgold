package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// TableCutoverDependencies lists external ancestors which can change the
// effective tables via cascades. They are guards only, never migration targets.
func TableCutoverDependencies(ctx context.Context, cfg Config) ([]string, error) {
	scope, _, err := tableCutoverScope(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var result []string
	for table := range scope.unsafe {
		if !scope.selected[table] {
			result = append(result, table.String())
		}
	}
	slices.Sort(result)
	return result, nil
}

// VerifyTableCutover is read-only. The caller must first drain source writers
// and keep them stopped until traffic switches. No log scan can prove absence
// of changes made with sql_log_bin=0, or changes *after* the returned head.
// The returned watermark is not an apply checkpoint. Call again from the last
// verified watermark before final confirmation, with the applier stopped.
func VerifyTableCutover(ctx context.Context, cfg Config, boundary Position) (Position, error) {
	if boundary.File == "" || boundary.Pos < 4 {
		return Position{}, fmt.Errorf("指定表停写核验需要完整的源 binlog 文件和物理位点")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	scope, head, err := tableCutoverScope(ctx, cfg)
	if err != nil {
		return Position{}, err
	}
	if err := scanSourceInterval(ctx, cfg, boundary, head, scope, true, nil); err != nil {
		return Position{}, err
	}
	return head, nil
}

func tableCutoverScope(ctx context.Context, cfg Config) (sourceScope, Position, error) {
	if err := ctx.Err(); err != nil {
		return sourceScope{}, Position{}, err
	}
	if len(cfg.TableNames) == 0 {
		return sourceScope{}, Position{}, fmt.Errorf("指定表停写核验缺少冻结的有效表清单")
	}
	snapshot, err := cfg.SourceSchema.Select(cfg.SourceDatabase, cfg.TableNames)
	if err != nil {
		return sourceScope{}, Position{}, err
	}
	db, err := sql.Open("mysql", cfg.SourceDSN)
	if err != nil {
		return sourceScope{}, Position{}, err
	}
	defer db.Close()
	return readTableCutoverScope(ctx, db, cfg, snapshot)
}

func readTableCutoverScope(ctx context.Context, db *sql.DB, cfg Config, snapshot SourceSchemaSnapshot) (sourceScope, Position, error) {
	if err := CheckSourceIdentity(ctx, db, cfg.SourceUUID); err != nil {
		return sourceScope{}, Position{}, err
	}
	var enabled, format, image, gtidMode string
	if err := db.QueryRowContext(ctx, `SELECT @@GLOBAL.log_bin,@@GLOBAL.binlog_format,@@GLOBAL.binlog_row_image,@@GLOBAL.gtid_mode`).Scan(&enabled, &format, &image, &gtidMode); err != nil {
		return sourceScope{}, Position{}, fmt.Errorf("读取源 binlog 可见性配置失败: %w", err)
	}
	if !(enabled == "1" || strings.EqualFold(enabled, "ON")) || !strings.EqualFold(format, "ROW") || !strings.EqualFold(image, "FULL") ||
		!(strings.EqualFold(gtidMode, "ON") || strings.EqualFold(gtidMode, "OFF")) {
		return sourceScope{}, Position{}, fmt.Errorf("指定表停写核验要求源 binlog 开启、ROW、FULL 且 GTID 模式稳定")
	}
	deps, err := readSourceDependencies(ctx, db, cfg.SourceDatabase, cfg.TableNames)
	if err != nil {
		return sourceScope{}, Position{}, err
	}
	current := snapshot.withDependencies(deps)
	if snapshot.DependenciesKnown && !slices.Equal(snapshot.Dependencies, current.Dependencies) {
		return sourceScope{}, Position{}, fmt.Errorf("源外键级联依赖与冻结快照不一致，无法确认指定表停写")
	}
	scope := sourceDependencyScope(cfg.SourceDatabase, cfg.TableNames, current.Dependencies)
	for _, t := range snapshot.Tables {
		scope.watchInboundDDL([]TableInfo{{InboundForeignKeys: t.InboundForeignKeys}})
	}
	// Capture the head AFTER reading metadata so intervening DDL is scanned.
	status, err := readSourceLogStatus(ctx, db)
	if err != nil {
		return sourceScope{}, Position{}, err
	}
	if err := status.requireUnfiltered(); err != nil {
		return sourceScope{}, Position{}, err
	}
	return scope, status.position, ctx.Err()
}
