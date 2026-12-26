package cdc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"

	"dbgold/datamigrate/target"
	"dbgold/datamigrate/valueconv"
	_ "github.com/lib/pq"
)

var ErrRowConflict = errors.New("target row conflict")

type RowConflictError struct {
	Table      string
	Action     string
	BeforeHash string
	Reason     string
}

func (e *RowConflictError) Error() string {
	return fmt.Sprintf("表 %s %s 行定位冲突: %s", e.Table, e.Action, e.Reason)
}
func (e *RowConflictError) Unwrap() error { return ErrRowConflict }

type PostgresApplier struct {
	db               *sql.DB
	cfg              Config
	schema           string
	jobID            string
	lower            bool
	conv             *valueconv.PostgresValueConverter
	spatialCaps      *target.PGSpatialCapabilities
	spatialTables    map[string]bool
	checkpointGuard  *targetCheckpointGuard
	foreignKeyTables map[string]*TableInfo
	checkEmptyText   func(string, string) error
}

func NewPostgresApplier(ctx context.Context, dsn, schema, jobID string, lower bool) (*PostgresApplier, error) {
	return newPostgresApplier(ctx, Config{TargetDSN: dsn, TargetSchema: schema, JobID: jobID, LowerCaseNames: lower})
}

func newPostgresApplier(ctx context.Context, cfg Config) (*PostgresApplier, error) {
	db, err := openTargetDB(cfg)
	if err != nil {
		return nil, err
	}
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	a := &PostgresApplier{db: db, cfg: cfg, schema: cfg.TargetSchema, jobID: cfg.JobID, lower: cfg.LowerCaseNames, conv: valueconv.NewPostgres()}
	if cfg.RequireExistingCheckpoint {
		return a, nil
	}
	if err = a.ensureCheckpoint(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return a, nil
}

func (a *PostgresApplier) Close() error { return a.db.Close() }

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func (a *PostgresApplier) name(s string) string {
	if a.lower {
		return strings.ToLower(s)
	}
	return s
}
func (a *PostgresApplier) qualified(table string) string {
	return quoteIdent(a.schema) + "." + quoteIdent(a.name(table))
}
func (a *PostgresApplier) checkpointTable() string {
	return quoteIdent(a.schema) + "." + quoteIdent(CheckpointTableName)
}

func (a *PostgresApplier) ensureCheckpoint(ctx context.Context) error {
	if _, err := a.db.ExecContext(ctx, a.checkpointDDL(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			job_id text PRIMARY KEY, binlog_file text NOT NULL DEFAULT '', binlog_position bigint NOT NULL DEFAULT 4,
			gtid text NOT NULL DEFAULT '', bootstrap_state text NOT NULL DEFAULT 'completed',
			effective_tables text NOT NULL DEFAULT '[]', excluded_tables text NOT NULL DEFAULT '[]',
			manifest_hash text NOT NULL DEFAULT '', failed_objects text NOT NULL DEFAULT '[]',
			failure_report_version integer NOT NULL DEFAULT 0, locator_strategy_version integer NOT NULL DEFAULT 0,
			locator_strategies text NOT NULL DEFAULT '[]',
            source_schema_version integer NOT NULL DEFAULT 0, source_schema text NOT NULL DEFAULT '', source_schema_hash text NOT NULL DEFAULT '',
            ack_ddl_file text NOT NULL DEFAULT '', ack_ddl_position bigint NOT NULL DEFAULT 0, ack_ddl_gtid text NOT NULL DEFAULT '',
            updated_at timestamptz NOT NULL DEFAULT now())`, a.checkpointTable()))); err != nil {
		return err
	}
	for _, statement := range []string{
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS bootstrap_state text NOT NULL DEFAULT 'completed'`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS effective_tables text NOT NULL DEFAULT '[]'`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS excluded_tables text NOT NULL DEFAULT '[]'`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS manifest_hash text NOT NULL DEFAULT ''`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS failed_objects text NOT NULL DEFAULT '[]'`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS failure_report_version integer NOT NULL DEFAULT 0`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS locator_strategy_version integer NOT NULL DEFAULT 0`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS locator_strategies text NOT NULL DEFAULT '[]'`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS source_schema_version integer NOT NULL DEFAULT 0`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS source_schema text NOT NULL DEFAULT ''`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS source_schema_hash text NOT NULL DEFAULT ''`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS ack_ddl_file text NOT NULL DEFAULT ''`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS ack_ddl_position bigint NOT NULL DEFAULT 0`, a.checkpointTable()),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS ack_ddl_gtid text NOT NULL DEFAULT ''`, a.checkpointTable()),
	} {
		if _, err := a.db.ExecContext(ctx, a.checkpointDDL(statement)); err != nil {
			return err
		}
	}
	return nil
}

func (a *PostgresApplier) LoadCheckpoint(ctx context.Context) (Position, bool, error) {
	record, exists, err := a.LoadBootstrapRecord(ctx)
	if err != nil || !exists {
		return Position{}, exists, err
	}
	if record.State != "completed" {
		return Position{}, false, fmt.Errorf("checkpoint bootstrap 状态不是 completed: %s", record.State)
	}
	return record.Position, true, nil
}

func (a *PostgresApplier) LoadBootstrapRecord(ctx context.Context) (BootstrapRecord, bool, error) {
	var record BootstrapRecord
	var n int64
	var effectiveJSON, excludedJSON, failedObjectsJSON, locatorStrategiesJSON, schemaJSON, schemaHash string
	var schemaVersion int
	err := a.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT binlog_file, binlog_position, gtid, bootstrap_state,
		effective_tables, excluded_tables, manifest_hash, failed_objects, failure_report_version,
		locator_strategy_version, locator_strategies, source_schema_version, source_schema, source_schema_hash
		FROM %s WHERE job_id=$1`, a.checkpointTable()), a.jobID).
		Scan(&record.Position.File, &n, &record.Position.GTID, &record.State, &effectiveJSON, &excludedJSON, &record.ManifestHash,
			&failedObjectsJSON, &record.FailureReportVersion, &record.LocatorStrategyVersion, &locatorStrategiesJSON, &schemaVersion, &schemaJSON, &schemaHash)
	if err == sql.ErrNoRows {
		return BootstrapRecord{}, false, nil
	}
	if err != nil {
		return BootstrapRecord{}, false, err
	}
	if n < 0 || n > math.MaxUint32 {
		return record, false, fmt.Errorf("无效的 PG 系列检查点 binlog position: %d", n)
	}
	record.Position.Pos = uint32(n)
	a.decodePosition(&record.Position)
	record.ManifestHash = a.checkpointValue(record.ManifestHash)
	schemaHash = a.checkpointValue(schemaHash)
	schemaJSON = a.checkpointValue(schemaJSON)
	if schemaJSON != "" {
		if err = json.Unmarshal([]byte(schemaJSON), &record.SourceSchema); err != nil {
			return record, false, fmt.Errorf("解析 checkpoint 源结构快照: %w", err)
		}
	}
	if record.SourceSchema.Version != schemaVersion || record.SourceSchema.Hash != schemaHash {
		return record, false, fmt.Errorf("PG 系列 CDC 源结构快照版本或摘要不一致")
	}
	if err = json.Unmarshal([]byte(effectiveJSON), &record.EffectiveTables); err != nil {
		return BootstrapRecord{}, false, fmt.Errorf("解析 checkpoint effective_tables 失败: %w", err)
	}
	if err = json.Unmarshal([]byte(excludedJSON), &record.ExcludedTables); err != nil {
		return BootstrapRecord{}, false, fmt.Errorf("解析 checkpoint excluded_tables 失败: %w", err)
	}
	if err = json.Unmarshal([]byte(failedObjectsJSON), &record.FailedObjects); err != nil {
		return BootstrapRecord{}, false, fmt.Errorf("解析 checkpoint failed_objects 失败: %w", err)
	}
	if err = json.Unmarshal([]byte(locatorStrategiesJSON), &record.LocatorStrategies); err != nil {
		return BootstrapRecord{}, false, fmt.Errorf("解析 checkpoint locator_strategies 失败: %w", err)
	}
	return record, true, nil
}

func (a *PostgresApplier) SaveBootstrapRecord(ctx context.Context, record BootstrapRecord) error {
	if a.cfg.ManagedCheckpoint {
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = checkpointStoreFor(a).requireOwner(ctx, tx, true); err != nil {
			return err
		}
		if err = a.writeBootstrapRecord(ctx, tx, record, false); err != nil {
			return err
		}
		return tx.Commit()
	}
	if a.cfg.TargetDBType == "gaussdb" {
		return a.saveGaussBootstrap(ctx, record)
	}
	return a.writeBootstrapRecord(ctx, a.db, record, false)
}

func (a *PostgresApplier) writeBootstrapRecord(ctx context.Context, exec checkpointExecutor, record BootstrapRecord, insertOnly bool) error {
	values := []any{a.jobID, a.checkpointText(record.Position.File), record.Position.Pos, a.checkpointText(record.Position.GTID), record.State}
	for _, metadata := range []any{record.EffectiveTables, record.ExcludedTables, record.FailedObjects, record.LocatorStrategies, record.SourceSchema} {
		payload, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		values = append(values, string(payload))
	}
	values = append(values, a.checkpointText(record.ManifestHash), record.FailureReportVersion, record.LocatorStrategyVersion, record.SourceSchema.Version, a.checkpointText(record.SourceSchema.Hash))
	statement := fmt.Sprintf(`INSERT INTO %s AS cp(job_id,binlog_file,binlog_position,gtid,bootstrap_state,effective_tables,excluded_tables,failed_objects,
        locator_strategies,source_schema,manifest_hash,failure_report_version,locator_strategy_version,source_schema_version,source_schema_hash,updated_at)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,now())`, a.checkpointTable())
	if a.cfg.TargetDBType == "gaussdb" {
		// Supply explicit acknowledgement defaults for tables created by older versions.
		statement = strings.Replace(statement, "source_schema_hash,updated_at)", "source_schema_hash,ack_ddl_file,ack_ddl_gtid,updated_at)", 1)
		statement = strings.Replace(statement, "$15,now())", "$15,' ',' ',now())", 1)
	}
	if !insertOnly && (a.cfg.ManagedCheckpoint || a.cfg.TargetDBType == "gaussdb") {
		statement = fmt.Sprintf(`UPDATE %s SET bootstrap_state=$5,effective_tables=$6,excluded_tables=$7,failed_objects=$8,
            locator_strategies=$9,source_schema=$10,manifest_hash=$11,failure_report_version=$12,
            locator_strategy_version=$13,source_schema_version=$14,source_schema_hash=$15,updated_at=now()
            WHERE job_id=$1 AND binlog_file=$2 AND binlog_position=$3 AND gtid=$4
              AND (bootstrap_state='snapshot_in_progress' OR (bootstrap_state='review_pending' AND manifest_hash=$11))`, a.checkpointTable())
	} else if !insertOnly {
		statement += ` ON CONFLICT(job_id) DO UPDATE SET
            bootstrap_state=EXCLUDED.bootstrap_state,effective_tables=EXCLUDED.effective_tables,excluded_tables=EXCLUDED.excluded_tables,
            manifest_hash=EXCLUDED.manifest_hash,failed_objects=EXCLUDED.failed_objects,failure_report_version=EXCLUDED.failure_report_version,
            locator_strategy_version=EXCLUDED.locator_strategy_version,locator_strategies=EXCLUDED.locator_strategies,
            source_schema_version=EXCLUDED.source_schema_version,source_schema=EXCLUDED.source_schema,source_schema_hash=EXCLUDED.source_schema_hash,
            updated_at=now() WHERE cp.bootstrap_state IN ('snapshot_in_progress','review_pending')
              AND cp.binlog_file=EXCLUDED.binlog_file AND cp.binlog_position=EXCLUDED.binlog_position AND cp.gtid=EXCLUDED.gtid`
	}
	result, err := exec.ExecContext(ctx, statement, values...)
	if err != nil {
		return err
	}
	return requireCheckpointWrite(result)
}

func (a *PostgresApplier) FinalizeBootstrap(ctx context.Context, record BootstrapRecord) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if a.cfg.ManagedCheckpoint {
		if err = checkpointStoreFor(a).requireOwner(ctx, tx, true); err != nil {
			return err
		}
	}
	var state, manifest string
	var storedPosition Position
	err = tx.QueryRowContext(ctx, `SELECT bootstrap_state,binlog_file,binlog_position,gtid,manifest_hash FROM `+a.checkpointTable()+` WHERE job_id=$1 FOR UPDATE`, a.jobID).
		Scan(&state, &storedPosition.File, &storedPosition.Pos, &storedPosition.GTID, &manifest)
	if err != nil {
		return err
	}
	a.decodePosition(&storedPosition)
	if state == "completed" && a.checkpointValue(manifest) == record.ManifestHash {
		return nil
	}
	if record.ManifestHash != HashBootstrapManifest(record) || (state != "snapshot_in_progress" && a.checkpointValue(manifest) != record.ManifestHash) || (state == "snapshot_in_progress" && len(record.ExcludedTables) > 0) {
		return fmt.Errorf("bootstrap 审阅清单已变化或未冻结，拒绝清理目标对象")
	}
	if (state != "snapshot_in_progress" && state != "review_pending") || !sameStoredPosition(storedPosition, record.Position) {
		return fmt.Errorf("bootstrap checkpoint 已变化或状态不可确认")
	}
	if err = a.cleanupBootstrap(ctx, tx, record); err != nil {
		return err
	}
	effectiveJSON, err := json.Marshal(record.EffectiveTables)
	if err != nil {
		return err
	}
	excludedJSON, err := json.Marshal(record.ExcludedTables)
	if err != nil {
		return err
	}
	failedObjectsJSON, err := json.Marshal(record.FailedObjects)
	if err != nil {
		return err
	}
	locatorStrategiesJSON, err := json.Marshal(record.LocatorStrategies)
	if err != nil {
		return err
	}
	schemaJSON, err := json.Marshal(record.SourceSchema)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET bootstrap_state='completed',
		effective_tables=$2,excluded_tables=$3,manifest_hash=$4,failed_objects=$5,failure_report_version=$6,
		locator_strategy_version=$7,locator_strategies=$8,source_schema_version=$9,source_schema=$10,source_schema_hash=$11,updated_at=now()
		WHERE job_id=$1 AND bootstrap_state IN ('snapshot_in_progress','review_pending','completed')`, a.checkpointTable()),
		a.jobID, string(effectiveJSON), string(excludedJSON), record.ManifestHash, string(failedObjectsJSON), record.FailureReportVersion,
		record.LocatorStrategyVersion, string(locatorStrategiesJSON), record.SourceSchema.Version, string(schemaJSON), a.checkpointText(record.SourceSchema.Hash))
	if err != nil {
		return err
	}
	if err = requireCheckpointWrite(result); err != nil {
		return err
	}
	return tx.Commit()
}

// Only the post-CREATE identity recorded by this snapshot can authorize
// removal. Never drop referencing constraints: they may predate this task or
// have been added while the operator was reviewing the failed tables.
func (a *PostgresApplier) cleanupBootstrap(ctx context.Context, tx *sql.Tx, record BootstrapRecord) error {
	effective := map[string]bool{CheckpointTableName: true}
	for _, t := range record.EffectiveTables {
		effective[a.name(t)] = true
	}
	seen := map[string]int64{}
	var candidates []string
	for _, issue := range record.ExcludedTables {
		name := a.name(issue.Table)
		if effective[name] {
			return fmt.Errorf("排除表 %s 与有效表或检查点冲突", name)
		}
		if !ownsBootstrapTable(issue) || issue.ObjectID <= 0 {
			continue
		}
		if id, exists := seen[name]; exists {
			if id != issue.ObjectID {
				return fmt.Errorf("排除表 %s 的对象身份不一致", name)
			}
			continue
		}
		seen[name] = issue.ObjectID
		// Lock first; a concurrently replaced relation must be re-identified
		// under the same transaction lock used for the non-cascading DROP.
		q := a.qualified(issue.Table)
		if _, err := tx.ExecContext(ctx, "LOCK TABLE ONLY "+q+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return fmt.Errorf("锁定排除表 %s 失败: %w", issue.Table, err)
		}
		var actual int64
		if err := tx.QueryRowContext(ctx, postgresObjectIDSQL, a.schema, name).Scan(&actual); err != nil {
			return fmt.Errorf("核实排除表 %s 身份失败: %w", issue.Table, err)
		}
		if actual != issue.ObjectID {
			return fmt.Errorf("清理对象 %s 已被替换，拒绝删除", q)
		}
		candidates = append(candidates, q)
	}
	if len(candidates) > 0 {
		if _, err := tx.ExecContext(ctx, "DROP TABLE "+strings.Join(candidates, ",")); err != nil {
			return fmt.Errorf("清理被排除表 %s 失败: %w", strings.Join(candidates, ","), err)
		}
	}
	return nil
}

func (a *PostgresApplier) MarkBootstrapAborted(ctx context.Context) error {
	result, err := a.db.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET bootstrap_state='aborted',updated_at=now()
		WHERE job_id=$1 AND bootstrap_state!='completed'`, a.checkpointTable()), a.jobID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return fmt.Errorf("bootstrap checkpoint 不存在或已完成")
	}
	return nil
}

func (a *PostgresApplier) SaveCheckpoint(ctx context.Context, p Position) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = a.saveCheckpointTx(ctx, tx, p); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *PostgresApplier) saveCheckpointTx(ctx context.Context, tx *sql.Tx, p Position) error {
	// Initialization is separate. A managed replay may never recreate a
	// missing checkpoint or advance an unfinished review.
	if a.cfg.ManagedCheckpoint || a.checkpointGuard != nil || a.cfg.TargetDBType == "gaussdb" {
		result, err := tx.ExecContext(ctx, `UPDATE `+a.checkpointTable()+` SET binlog_file=$1,binlog_position=$2,gtid=$3,updated_at=now() WHERE job_id=$4 AND bootstrap_state='completed'`, a.checkpointText(p.File), p.Pos, a.checkpointText(p.GTID), a.jobID)
		if err != nil {
			return err
		}
		if a.cfg.ManagedCheckpoint || a.checkpointGuard != nil {
			return requireCheckpointWrite(result)
		}
		if n, e := result.RowsAffected(); e != nil || n != 0 {
			return requireCheckpointWrite(result)
		}
		result, err = tx.ExecContext(ctx, `INSERT INTO `+a.checkpointTable()+` (job_id,binlog_file,binlog_position,gtid) VALUES ($1,$2,$3,$4)`, a.jobID, a.checkpointText(p.File), p.Pos, a.checkpointText(p.GTID))
		if err != nil {
			return err
		}
		return requireCheckpointWrite(result)
	}
	result, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s AS cp(job_id,binlog_file,binlog_position,gtid,updated_at)
		VALUES($1,$2,$3,$4,now()) ON CONFLICT(job_id) DO UPDATE SET binlog_file=EXCLUDED.binlog_file,
		binlog_position=EXCLUDED.binlog_position,gtid=EXCLUDED.gtid,updated_at=now() WHERE cp.bootstrap_state='completed'`, a.checkpointTable()), a.jobID, p.File, p.Pos, p.GTID)
	if err != nil {
		return err
	}
	return requireCheckpointWrite(result)
}

func (a *PostgresApplier) Apply(ctx context.Context, changes []Change, p Position) (Stats, error) {
	ctx, finishTrace := traceTargetApply(ctx, a.cfg.TargetDBType, len(changes))
	defer finishTrace()
	if err := a.prepareSpatialChanges(ctx, changes); err != nil {
		return Stats{}, err
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return Stats{}, err
	}
	defer tx.Rollback()
	if a.checkpointGuard != nil {
		if err = lockTargetCheckpoint(ctx, tx, a, *a.checkpointGuard); err != nil {
			return Stats{}, err
		}
	}
	foreignKeys := pgForeignKeyChecks{
		rules: make(map[string][]postgresForeignKey), lockedChildren: make(map[string]bool), visited: make(map[pgForeignKeyVisit]bool),
	}
	var batchTables map[string]bool
	if a.cfg.ManagedCheckpoint && a.cfg.TargetDBType == "postgres" && len(changes) > 1 && os.Getenv("DBGOLD_CDC_PG_BATCH") == "1" {
		batchTables = make(map[string]bool)
	}
	if err = a.checkTransactionTriggers(ctx, tx, changes, batchTables, &foreignKeys); err != nil {
		return Stats{}, err
	}
	if err = a.checkTransactionSpatialColumns(ctx, tx, changes); err != nil {
		return Stats{}, err
	}
	if a.cfg.TargetDBType == "gaussdb" {
		// The probe and its result are valid only for this transaction.
		local := *a
		a = &local
		a.checkEmptyText = func(table, column string) error {
			a.checkEmptyText = nil
			return target.CheckGaussMySQLEmptyText(ctx, tx, table, column)
		}
	}
	var stats Stats
	var dml checkpointExecutor = tx
	var prepared *transactionStatements
	if len(changes) > 1 && os.Getenv("DBGOLD_CDC_PG_PREPARE") == "1" {
		prepared = newTransactionStatements(tx)
		defer prepared.Close()
		dml = prepared
	}
	for i := 0; i < len(changes); {
		ch := changes[i]
		if ch.Table == nil {
			return Stats{}, fmt.Errorf("CDC 变更缺少表元数据")
		}
		if batchTables != nil && batchTables[ch.Table.Name] && ch.Action == "insert" {
			if n := postgresInsertPrefix(changes[i:]); n > 1 {
				if err = a.insertBatch(ctx, dml, changes[i:i+n]); err != nil {
					return Stats{}, fmt.Errorf("apply insert %s 第 %d–%d 条变更: %w", ch.Table.Name, i+1, i+n, pgWriteValueError(ch.Table, err))
				}
				stats.Inserts += int64(n)
				i += n
				continue
			}
		}
		i++
		if err = a.checkForeignKeyActions(ctx, tx, ch, &foreignKeys); err != nil {
			return Stats{}, err
		}
		switch ch.Action {
		case "insert":
			if err = a.insert(ctx, dml, ch.Table, ch.After); err == nil {
				stats.Inserts++
			}
		case "update":
			if ch.Table.LocatorStrategy == LocatorFullRow {
				err = a.updateFullRow(ctx, dml, ch.Table, ch.Before, ch.After)
			} else if locatorChanged(ch.Table, ch.Before, ch.After) {
				err = a.updateByLocator(ctx, dml, ch.Table, ch.Before, ch.After)
			} else {
				err = a.insert(ctx, dml, ch.Table, ch.After)
			}
			if err == nil {
				stats.Updates++
			}
		case "delete":
			if ch.Table.LocatorStrategy == LocatorFullRow {
				err = a.deleteFullRow(ctx, dml, ch.Table, ch.Before)
			} else {
				err = a.deleteByLocator(ctx, dml, ch.Table, ch.Before)
				if errors.Is(err, errDeletedAlready) {
					stats.Warnings++
					err = nil
				}
			}
			if err == nil {
				stats.Deletes++
			}
		default:
			err = fmt.Errorf("未知 CDC 操作: %s", ch.Action)
		}
		if err != nil {
			return Stats{}, fmt.Errorf("apply %s %s: %w", ch.Action, ch.Table.Name, pgWriteValueError(ch.Table, err))
		}
	}
	if prepared != nil {
		if err = prepared.Close(); err != nil {
			return Stats{}, err
		}
	}
	if err = a.saveCheckpointTx(ctx, tx, p); err != nil {
		return Stats{}, err
	}
	return commitApplied(tx, stats, p)
}

func pgWriteValueError(table *TableInfo, err error) error {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		switch state.SQLState() {
		case "22001", "22003":
			if columns := cdcBinlogValueColumns(table); len(columns) != 0 {
				return fmt.Errorf("目标列容量不足，请检查 %s: %w", strings.Join(columns, ", "), err)
			}
		}
	}
	return err
}

func (a *PostgresApplier) updateByLocator(ctx context.Context, tx checkpointExecutor, t *TableInfo, before, after []any) error {
	if len(before) != len(t.Columns) || len(after) != len(t.Columns) {
		return fmt.Errorf("列数不匹配: before=%d after=%d metadata=%d", len(before), len(after), len(t.Columns))
	}
	indexes, err := locatorColumnIndexes(t)
	if err != nil {
		return err
	}
	values := make([]any, len(t.Columns)+len(indexes))
	sets := make([]string, len(t.Columns))
	for i, column := range t.Columns {
		sets[i] = quoteIdent(a.name(column)) + fmt.Sprintf("=$%d", i+1)
		values[i], err = a.convertValue(t, i, after[i])
		if err != nil {
			return err
		}
	}
	where := make([]string, len(indexes))
	for i, index := range indexes {
		parameter := len(t.Columns) + i
		where[i] = quoteIdent(a.name(t.Columns[index])) + fmt.Sprintf("=$%d", parameter+1)
		values[parameter], err = a.convertValue(t, index, before[index])
		if err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE "+a.qualified(t.Name)+" SET "+strings.Join(sets, ",")+" WHERE "+strings.Join(where, " AND "), values...)
	if err != nil {
		return err
	}
	return requireOneFullRow(t, "update", before, result)
}

func locatorChanged(t *TableInfo, before, after []any) bool {
	for _, column := range t.LocatorColumns {
		i := columnIndex(t, column)
		if i < 0 || i >= len(before) || i >= len(after) || !reflect.DeepEqual(before[i], after[i]) {
			return true
		}
	}
	return false
}

func (a *PostgresApplier) insert(ctx context.Context, tx checkpointExecutor, t *TableInfo, row []any) error {
	if len(row) != len(t.Columns) {
		return fmt.Errorf("列数不匹配: event=%d metadata=%d", len(row), len(t.Columns))
	}
	cols := make([]string, len(t.Columns))
	marks := make([]string, len(t.Columns))
	vals := make([]any, len(row))
	for i, c := range t.Columns {
		cols[i] = quoteIdent(a.name(c))
		marks[i] = fmt.Sprintf("$%d", i+1)
		var err error
		vals[i], err = a.convertValue(t, i, row[i])
		if err != nil {
			return err
		}
	}
	sqlText := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", a.qualified(t.Name), strings.Join(cols, ","), strings.Join(marks, ","))
	if t.LocatorStrategy == LocatorPrimaryKey || t.LocatorStrategy == LocatorUniqueKey {
		locatorIndexes, err := locatorColumnIndexes(t)
		if err != nil {
			return err
		}
		if a.cfg.TargetDBType == "gaussdb" {
			return a.gaussUpsert(ctx, tx, t, sqlText, cols, vals, locatorIndexes)
		}
		pk := make([]string, len(locatorIndexes))
		set := make([]string, 0, len(t.Columns))
		pkSet := map[int]bool{}
		for i, p := range locatorIndexes {
			pk[i] = quoteIdent(a.name(t.Columns[p]))
			pkSet[p] = true
		}
		for i, c := range t.Columns {
			if !pkSet[i] {
				q := quoteIdent(a.name(c))
				set = append(set, q+"=EXCLUDED."+q)
			}
		}
		if len(set) == 0 {
			sqlText += " ON CONFLICT (" + strings.Join(pk, ",") + ") DO NOTHING"
		} else {
			sqlText += " ON CONFLICT (" + strings.Join(pk, ",") + ") DO UPDATE SET " + strings.Join(set, ",")
		}
	}
	_, err := tx.ExecContext(ctx, sqlText, vals...)
	return err
}

func (a *PostgresApplier) deleteByLocator(ctx context.Context, tx checkpointExecutor, t *TableInfo, row []any) error {
	indexes, err := locatorColumnIndexes(t)
	if err != nil {
		return err
	}
	where := make([]string, len(indexes))
	vals := make([]any, len(indexes))
	for i, p := range indexes {
		where[i] = quoteIdent(a.name(t.Columns[p])) + fmt.Sprintf("=$%d", i+1)
		if p >= len(row) {
			return fmt.Errorf("表 %s CDC 定位行列数不足", t.Name)
		}
		vals[i], err = a.convertValue(t, p, row[p])
		if err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM "+a.qualified(t.Name)+" WHERE "+strings.Join(where, " AND "), vals...)
	if err != nil {
		return err
	}
	return checkKeyedDelete(t, row, result)
}

func locatorColumnIndexes(t *TableInfo) ([]int, error) {
	indexes := make([]int, 0, len(t.LocatorColumns))
	for _, column := range t.LocatorColumns {
		index := columnIndex(t, column)
		if index < 0 {
			return nil, fmt.Errorf("定位列不存在: %s", column)
		}
		indexes = append(indexes, index)
	}
	if len(indexes) == 0 {
		return nil, fmt.Errorf("表 %s 没有定位列", t.Name)
	}
	return indexes, nil
}

func columnIndex(t *TableInfo, column string) int {
	for i, name := range t.Columns {
		if name == column {
			return i
		}
	}
	return -1
}

func (a *PostgresApplier) updateFullRow(ctx context.Context, tx checkpointExecutor, t *TableInfo, before, after []any) error {
	if len(before) != len(t.Columns) || len(after) != len(t.Columns) {
		return fmt.Errorf("列数不匹配: before=%d after=%d metadata=%d", len(before), len(after), len(t.Columns))
	}
	set := make([]string, len(t.Columns))
	where := make([]string, len(t.Columns))
	values := make([]any, 0, len(t.Columns)*2)
	for i, column := range t.Columns {
		set[i] = quoteIdent(a.name(column)) + fmt.Sprintf("=$%d", i+1)
		value, err := a.convertValue(t, i, after[i])
		if err != nil {
			return err
		}
		values = append(values, value)
	}
	for i := range t.Columns {
		parameter := len(t.Columns) + i + 1
		predicate, err := a.fullRowPredicate(t, i, parameter)
		if err != nil {
			return err
		}
		where[i] = predicate
		value, err := a.convertValue(t, i, before[i])
		if err != nil {
			return err
		}
		values = append(values, value)
	}
	statement := fmt.Sprintf("UPDATE %s SET %s WHERE (tableoid,ctid)=(SELECT tableoid,ctid FROM %s WHERE %s LIMIT 1 FOR UPDATE)",
		a.qualified(t.Name), strings.Join(set, ","), a.qualified(t.Name), strings.Join(where, " AND "))
	result, err := tx.ExecContext(ctx, statement, values...)
	if err != nil {
		return err
	}
	return requireOneFullRow(t, "update", before, result)
}

func (a *PostgresApplier) deleteFullRow(ctx context.Context, tx checkpointExecutor, t *TableInfo, before []any) error {
	if len(before) != len(t.Columns) {
		return fmt.Errorf("列数不匹配: before=%d metadata=%d", len(before), len(t.Columns))
	}
	where := make([]string, len(t.Columns))
	values := make([]any, len(t.Columns))
	for i := range t.Columns {
		predicate, err := a.fullRowPredicate(t, i, i+1)
		if err != nil {
			return err
		}
		where[i] = predicate
		values[i], err = a.convertValue(t, i, before[i])
		if err != nil {
			return err
		}
	}
	statement := fmt.Sprintf("DELETE FROM %s WHERE (tableoid,ctid)=(SELECT tableoid,ctid FROM %s WHERE %s LIMIT 1 FOR UPDATE)",
		a.qualified(t.Name), a.qualified(t.Name), strings.Join(where, " AND "))
	result, err := tx.ExecContext(ctx, statement, values...)
	if err != nil {
		return err
	}
	return requireOneFullRow(t, "delete", before, result)
}

// A missing keyed delete is idempotent, but it can also signal drift. The
// enclosing Apply counts the warning only if the transaction commits.
var errDeletedAlready = errors.New("按键删除未命中目标行")

func checkKeyedDelete(t *TableInfo, before []any, result sql.Result) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("核实按键删除影响行数失败: %w", err)
	}
	if affected == 0 {
		return errDeletedAlready
	}
	return requireOneFullRow(t, "delete", before, damengRowsAffected(affected))
}

func requireOneFullRow(t *TableInfo, action string, before []any, result sql.Result) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 1 {
		return nil
	}
	payload, _ := json.Marshal(before)
	hash := sha256.Sum256(payload)
	return &RowConflictError{Table: t.Name, Action: action, BeforeHash: fmt.Sprintf("%x", hash[:]), Reason: fmt.Sprintf("期望影响 1 行，实际影响 %d 行", affected)}
}

const sequenceCatalogQuery = `SELECT EXISTS (
	SELECT 1
	FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind = 'S'
)`

func qualifiedIdent(schema, object string) string {
	if schema == "" {
		return quoteIdent(object)
	}
	return quoteIdent(schema) + "." + quoteIdent(object)
}

func (a *PostgresApplier) sequenceCandidate(t *TableInfo, columnIndex int) (string, string) {
	table := a.name(t.Name)
	column := a.name(t.Columns[columnIndex])
	return "seq_" + table + "_" + column, column
}

// resolveSequence first asks the database for a sequence owned by the column.
// Older migrations did not create OWNED BY dependencies, so a catalog lookup by
// the migration naming convention remains necessary for backwards compatibility.
func (a *PostgresApplier) resolveSequence(ctx context.Context, t *TableInfo, columnIndex int) (string, error) {
	candidate, column := a.sequenceCandidate(t, columnIndex)
	targetTable := qualifiedIdent(a.schema, a.name(t.Name))
	qualifiedCandidate := qualifiedIdent(a.schema, candidate)

	var ownedSequence sql.NullString
	ownedErr := a.db.QueryRowContext(ctx, `SELECT pg_get_serial_sequence($1,$2)`, targetTable, column).Scan(&ownedSequence)
	if ownedErr == nil && ownedSequence.Valid && ownedSequence.String != "" {
		return ownedSequence.String, nil
	}

	var exists bool
	if err := a.db.QueryRowContext(ctx, sequenceCatalogQuery, a.schema, candidate).Scan(&exists); err != nil {
		if ownedErr != nil {
			return "", fmt.Errorf("查询自增列序列失败 [%s.%s，候选 %s]: pg_get_serial_sequence: %v; 系统目录查询: %w",
				t.Name, t.Columns[columnIndex], qualifiedCandidate, ownedErr, err)
		}
		return "", fmt.Errorf("查询自增列序列失败 [%s.%s，候选 %s]: 系统目录查询: %w",
			t.Name, t.Columns[columnIndex], qualifiedCandidate, err)
	}
	if !exists {
		return "", fmt.Errorf("未找到自增列对应序列 [%s.%s]: 目标 schema=%s，候选序列=%s",
			t.Name, t.Columns[columnIndex], quoteIdent(a.schema), qualifiedCandidate)
	}
	return qualifiedCandidate, nil
}
