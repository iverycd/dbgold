package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
)

type sourceLogStatus struct {
	position       Position
	doDB, ignoreDB string
	filtersKnown   bool
}

// ReadSourcePosition reads the physical and logical positions in a single
// source statement, including both source-side database filters.
func ReadSourcePosition(ctx context.Context, db *sql.DB) (Position, string, string, error) {
	status, err := readSourceLogStatus(ctx, db)
	return status.position, status.doDB, status.ignoreDB, err
}

func readSourceLogStatus(ctx context.Context, db *sql.DB) (sourceLogStatus, error) {
	var status sourceLogStatus
	rows, err := source.QueryMySQLBinlogStatus(ctx, db)
	if err != nil {
		return status, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return status, err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return status, err
		}
		return status, fmt.Errorf("binlog 状态为空")
	}
	vals := make([]sql.NullString, len(cols))
	args := make([]any, len(cols))
	for i := range vals {
		args[i] = &vals[i]
	}
	if err := rows.Scan(args...); err != nil {
		return status, err
	}
	var haveDo, haveIgnore bool
	for i, col := range cols {
		switch strings.ToLower(col) {
		case "file":
			status.position.File = vals[i].String
		case "position":
			pos, err := strconv.ParseUint(vals[i].String, 10, 32)
			if err != nil {
				return sourceLogStatus{}, fmt.Errorf("binlog 文件位置无效: %w", err)
			}
			status.position.Pos = uint32(pos)
		case "executed_gtid_set":
			status.position.GTID = strings.TrimSpace(vals[i].String)
		case "binlog_do_db":
			status.doDB, haveDo = vals[i].String, vals[i].Valid
		case "binlog_ignore_db":
			status.ignoreDB, haveIgnore = vals[i].String, vals[i].Valid
		}
	}
	if status.position.File == "" || status.position.Pos < 4 {
		return sourceLogStatus{}, fmt.Errorf("binlog 文件或位置不可用")
	}
	status.filtersKnown = haveDo && haveIgnore
	return status, rows.Close()
}

func (s sourceLogStatus) requireUnfiltered() error {
	if !s.filtersKnown || s.doDB != "" || s.ignoreDB != "" {
		return fmt.Errorf("源 binlog 过滤条件非空或不可见（Binlog_Do_DB、Binlog_Ignore_DB），无法保证指定表及其关联 DDL、级联变更完整可见")
	}
	return nil
}
