package cdc

import (
	"context"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

var ErrDDLPause = errors.New("source DDL requires manual acknowledgement")
var ErrCutoverReady = errors.New("cutover boundary reached")
var ErrBootstrapReview = errors.New("bootstrap exclusions require manual review")

type Runner struct {
	cfg   Config
	hooks Hooks
}

func NewRunner(cfg Config, hooks Hooks) *Runner { return &Runner{cfg: cfg, hooks: hooks} }

func transientConnection(err error) bool {
	if errors.Is(err, ErrUnresolvedTargetCommit) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, gomysql.ErrBadConn)
}

// Reopen the source stream from the committed target transaction rather
// than letting the protocol library retain partial transactions across reconnects.
func (r *Runner) Run(ctx context.Context) error {
	runner := *r
	var totals Stats
	attempts := 0
	for {
		before := totals.Position
		err := runner.stream(ctx, &totals)
		if err == nil || ctx.Err() != nil || !runner.cfg.ManagedCheckpoint || !transientConnection(err) || totals.Position == (Position{}) {
			return err
		}
		if totals.Position != before {
			attempts = 0
		}
		if attempts >= 8 {
			return fmt.Errorf("连接重试已达上限，保留目标检查点: %w", err)
		}
		attempts++
		runner.cfg.RequireExistingCheckpoint = true
		totals.ReconnectCount++
		datamigrate.MetricsFromContext(ctx).CDCProgress("reconnecting", false, -1, time.Time{})
		totals.BufferedBytes = 0
		totals.CaughtUp = false
		totals.LagSeconds = -1
		if r.hooks.Stats != nil {
			r.hooks.Stats(totals)
		}
		if r.hooks.Status != nil {
			r.hooks.Status("reconnecting", "reconnecting", "连接中断，正在核对目标检查点并重连")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second << min(attempts-1, 4)):
		}
	}
}

func (r *Runner) stream(ctx context.Context, accumulated *Stats) error {
	limit, err := transactionLimit(r.cfg)
	if err != nil {
		return err
	}

	metrics := datamigrate.MetricsFromContext(ctx)
	metrics.BeginCDC()
	if r.hooks.Status != nil && accumulated.ReconnectCount == 0 {
		r.hooks.Status("initializing", "initializing", "")
	}
	src, err := OpenSource(r.cfg.SourceDSN)
	if err != nil {
		return err
	}
	defer src.Close()
	openApplier := newTargetApplier
	if r.cfg.ManagedCheckpoint || r.cfg.RequireExistingCheckpoint {
		openApplier = newExistingTargetApplier
	}
	applier, err := openApplier(ctx, r.cfg)
	if err != nil {
		return err
	}
	defer applier.Close()
	record, recordExists, err := applier.LoadBootstrapRecord(ctx)
	if err != nil {
		return err
	}
	if r.cfg.RequireExistingCheckpoint && !recordExists {
		return fmt.Errorf("目标检查点缺失，不能安全恢复；请核对目标数据并重新建立起点")
	}
	start := r.cfg.Start
	if recordExists {
		if record.State != "completed" {
			return fmt.Errorf("目标检查点状态为 %s，不能启动 CDC", record.State)
		}
		start = record.Position
	}
	if start.GTID == "" && (start.File == "" || start.Pos < 4) {
		return fmt.Errorf("缺少有效的 CDC 起始位点")
	}
	if r.cfg.ManagedCheckpoint {
		if err = checkTargetSchemaOwner(ctx, applier); err != nil {
			return err
		}
		if err = ValidatePositionAvailable(ctx, r.cfg, start); err != nil {
			return fmt.Errorf("目标检查点对应的源位点不可读取: %w", err)
		}
	}
	var tables []TableInfo
	snapshot, names := r.cfg.SourceSchema, r.cfg.TableNames
	if recordExists {
		snapshot, names = record.SourceSchema, record.EffectiveTables
	}
	if recordExists || r.cfg.ManagedCheckpoint || snapshot.Version != 0 || r.cfg.TargetDBType == "dameng" {
		tables, err = snapshot.TableInfos(r.cfg.SourceDatabase, names)
	} else {
		// Low-level callers without a durable task can supply their own baseline.
		tables, err = LoadConfiguredTables(ctx, src, r.cfg)
		if err == nil && !recordExists {
			snapshot, err = NewSourceSchema(r.cfg.SourceDatabase, tables)
		}
	}
	if err != nil {
		return err
	}
	byName := tableMap(tables)
	if spatial, ok := applier.(interface {
		PrepareSpatial(context.Context, []TableInfo) error
	}); ok {
		if err = spatial.PrepareSpatial(ctx, tables); err != nil {
			return err
		}
	}
	if err = applier.CheckBusinessTriggers(ctx, tables); err != nil {
		return err
	}
	if recordExists {
		if record.LocatorStrategyVersion != LocatorStrategyVersion {
			return fmt.Errorf("CDC 定位策略版本不兼容: checkpoint=%d current=%d", record.LocatorStrategyVersion, LocatorStrategyVersion)
		}
		if err = ApplyLocatorStrategies(tables, record.LocatorStrategies); err != nil {
			return err
		}
	} else {
		if r.cfg.LocatorStrategyVersion != LocatorStrategyVersion {
			return fmt.Errorf("任务缺少当前版本的 CDC 定位策略")
		}
		if err = ApplyLocatorStrategies(tables, r.cfg.LocatorStrategies); err != nil {
			return err
		}
	}
	if err = validateFrozenTarget(ctx, applier, tables); err != nil {
		return err
	}
	if !recordExists {
		record = BootstrapRecord{SourceSchema: snapshot, State: "completed", Position: start, EffectiveTables: tableNames(tables), ExcludedTables: r.cfg.ScopeExclusions,
			ManifestHash: r.cfg.ScopeManifestHash, LocatorStrategyVersion: LocatorStrategyVersion, LocatorStrategies: r.cfg.LocatorStrategies}
		if record.ManifestHash == "" {
			record.ManifestHash = HashBootstrapManifest(record)
		}
		if r.cfg.ManagedCheckpoint {
			err = initializeTargetCheckpoint(ctx, applier, record)
		} else {
			err = applier.SaveBootstrapRecord(ctx, record)
		}
		if err != nil {
			return fmt.Errorf("保存 CDC 定位策略失败: %w", err)
		}
	}

	setApplierForeignKeyScope(applier, tables)

	cfg := replication.BinlogSyncerConfig{ServerID: r.cfg.ServerID, Flavor: "mysql", Host: r.cfg.SourceHost, Port: r.cfg.SourcePort,
		User: r.cfg.SourceUser, Password: r.cfg.SourcePassword, ParseTime: false, HeartbeatPeriod: 2 * time.Second, ReadTimeout: 60 * time.Second,
		Option: replicationIdentity(r.cfg.SourceUUID), DisableRetrySync: true, VerifyChecksum: true, EventCacheCount: 1, Logger: slog.Default()}
	{
		// TIMESTAMP is stored as UTC in binlog. The source SQL session, not
		// this process's local zone, decides its wall-clock target value.
		cfg.TimestampStringLocation = time.UTC
		cfg.UseFloatWithTrailingZero = true
		cfg.RowsEventDecodeFunc = func(event *replication.RowsEvent, data []byte) error {
			_, err := event.DecodeHeader(data)
			if err != nil {
				return err
			}
			if string(event.Table.Schema) != r.cfg.SourceDatabase || byName[string(event.Table.Table)] == nil {
				event.Rows = nil
				event.SkippedColumns = nil
				return nil
			}
			return decodeDamengRowsEvent(event, data)
		}
	}
	state := newTransactionState(r.cfg, tables, start)
	if err = state.loadDependencies(ctx, src, snapshot, r.cfg); err != nil {
		return err
	}
	syncer := replication.NewBinlogSyncer(cfg)
	defer syncer.Close()
	var streamer *replication.BinlogStreamer
	if start.GTID != "" {
		set, e := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, start.GTID)
		if e != nil {
			return fmt.Errorf("GTID 格式错误: %w", e)
		}
		streamer, err = syncer.StartSyncGTID(set)
	} else {
		streamer, err = syncer.StartSync(gomysql.Position{Name: start.File, Pos: start.Pos})
	}
	if err != nil {
		return err
	}
	applied := start
	totals := *accumulated
	totals.Position = start
	defer func() { *accumulated = totals }()
	head := Position{}
	lastHeadCheck := time.Time{}
	eventCtx := ctx
	gracefulStop := false
	lastStatsPublish := time.Time{}
	lastStatus := ""
	emitStatus := func(status, phase, summary string) {
		metrics.CDCProgress(phase, totals.CaughtUp, totals.LagSeconds, totals.LastEventAt)
		if r.hooks.Status != nil && status != lastStatus {
			r.hooks.Status(status, phase, summary)
			lastStatus = status
		}
	}
	emitStats := func(force bool) {
		if r.hooks.Stats != nil && (force || lastStatsPublish.IsZero() || time.Since(lastStatsPublish) >= time.Second) {
			r.hooks.Stats(totals)
			lastStatsPublish = time.Now()
		}
	}
	publish := func(eventTime time.Time, force bool) error {
		if !eventTime.IsZero() {
			totals.LastEventAt = eventTime
		}
		if force || time.Since(lastHeadCheck) >= time.Second {
			latest, e := CurrentPosition(eventCtx, src)
			if e != nil {
				return e
			}
			head, lastHeadCheck = latest, time.Now()
		}
		totals.LastProbeAt = lastHeadCheck
		totals.Position, totals.SourceHead = applied, head
		totals.CaughtUp = PositionReached(applied, head)
		if totals.CaughtUp {
			totals.LagSeconds = 0
		} else if totals.LastEventAt.IsZero() {
			totals.LagSeconds = -1
		} else {
			totals.LagSeconds = max(0, int64(time.Since(totals.LastEventAt).Seconds()))
		}
		boundary, cuttingOver, refresh := Registry.publication(r.cfg.JobID)
		if refresh {
			lastStatus = ""
		}
		if cuttingOver {
			reached := PositionReached(applied, boundary)
			emitStats(force || gracefulStop || reached)
			emitStatus("cutting_over", "cutting_over", "正在追赶切换边界")
			if reached {
				return ErrCutoverReady
			}
		} else {
			emitStats(force || gracefulStop)
			if totals.CaughtUp {
				emitStatus("running", "running", "已追平，持续同步中")
			} else {
				emitStatus("catching_up", "catching_up", "正在追赶源库增量")
			}
		}
		return nil
	}
	var graceCancel context.CancelFunc
	// Publish a real source watermark before waiting for the first event. This
	// also marks an idle source as caught up instead of waiting indefinitely.
	if latest, e := CurrentPosition(ctx, src); e != nil {
		return e
	} else {
		head = latest
		lastHeadCheck = time.Now()
	}
	if err := publish(time.Time{}, false); err != nil {
		return err
	}
	apply := func() (Stats, error) {
		if len(state.Changes) > 0 {
			var e error
			state.Changes, e = normalizeDamengTimestamps(eventCtx, src, state.Changes)
			if e != nil {
				return Stats{}, e
			}
			state.Changes, e = normalizeDamengJSON(eventCtx, src, state.Changes)
			if e != nil {
				return Stats{}, e
			}
		}
		if r.cfg.ManagedCheckpoint {
			return applyExistingCheckpoint(eventCtx, applier, state.Changes, applied, state.Position, snapshot.Hash)
		}
		return applier.Apply(eventCtx, state.Changes, state.Position)
	}
	commit := func(eventTime time.Time, metadataOnly bool) error {
		unlock := Registry.LockApply(r.cfg.JobID)
		if boundary, ok := Registry.CutoverBoundary(r.cfg.JobID); ok {
			if PositionReached(applied, boundary) {
				unlock()
				return ErrCutoverReady
			}
			if !PositionReached(boundary, state.Position) {
				unlock()
				return fmt.Errorf("事务跨过已登记的切换边界，请取消并重新准备切换")
			}
		}
		stats, advanced, e := state.applyPending(applied, metrics, apply)
		unlock()
		totals.BufferedBytes = 0
		if e != nil {
			var conflict *RowConflictError
			if errors.As(e, &conflict) && r.hooks.RowConflict != nil {
				r.hooks.RowConflict(RowConflict{Table: conflict.Table, Action: conflict.Action, Position: state.Position, Error: conflict.Error(), BeforeHash: conflict.BeforeHash})
			}
			totals.Position, totals.SourceHead = applied, head
			emitStats(true)
			return e
		}
		if advanced {
			if metadataOnly {
				stats.LastEventAt = totals.LastEventAt
			}
			totals = addStats(totals, stats)
			applied = state.Position
			totals.LastCommitAt = time.Now()
		}
		if err := publish(eventTime, metadataOnly); err != nil {
			totals.Position, totals.SourceHead = applied, head
			emitStats(true)
			return err
		}
		if gracefulStop {
			return ctx.Err()
		}
		return nil
	}
	wait, cancelWait := Registry.eventWait(eventCtx, r.cfg.JobID)
	defer func() { cancelWait() }()
	for {
		if boundary, ok := Registry.CutoverBoundary(r.cfg.JobID); ok && PositionReached(applied, boundary) {
			emitStats(true)
			return ErrCutoverReady
		}
		ev, err := streamer.GetEvent(wait)
		if err != nil && errors.Is(err, context.Canceled) && eventCtx.Err() == nil && wait.Err() != nil {
			cancelWait()
			wait, cancelWait = Registry.eventWait(eventCtx, r.cfg.JobID)
			if err := publish(time.Time{}, true); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			if ctx.Err() != nil && !gracefulStop && len(state.Changes) > 0 {
				// Pause/stop only after the source transaction currently buffered is
				// atomically applied. A timeout still leaves the previous checkpoint
				// valid, so a later resume safely replays the transaction.
				eventCtx, graceCancel = context.WithTimeout(context.Background(), 5*time.Minute)
				defer graceCancel()
				gracefulStop = true
				cancelWait()
				wait, cancelWait = Registry.eventWait(eventCtx, r.cfg.JobID)
				continue
			}
			if ctx.Err() != nil {
				totals.Position, totals.SourceHead = applied, head
				emitStats(true)
				return ctx.Err()
			}
			totals.Position, totals.SourceHead = applied, head
			emitStats(true)
			return err
		}
		if boundary, ok := Registry.CutoverBoundary(r.cfg.JobID); ok && PositionReached(applied, boundary) {
			emitStats(true)
			return ErrCutoverReady
		}
		buffered := len(state.Changes)
		outcome, consumeErr := state.Consume(ev)
		if len(state.Changes) < buffered {
			buffered = 0
			totals.BufferedBytes = 0
		}
		totals.BufferedBytes += bufferedChangeBytes(state.Changes[buffered:])
		totals.PeakBufferedBytes = max(totals.PeakBufferedBytes, totals.BufferedBytes)
		if consumeErr == nil && totals.BufferedBytes > limit {
			consumeErr = fmt.Errorf("单事务缓冲估算 %d 字节超过上限 %d，未提交本事务，请核对 DBGOLD_CDC_MAX_TRANSACTION_BYTES 后恢复", totals.BufferedBytes, limit)
		}
		if consumeErr != nil {
			totals.Position, totals.SourceHead = applied, head
			emitStats(true)
			return consumeErr
		}
		if outcome.DDL != "" {
			totals.Position, totals.SourceHead = applied, head
			emitStats(true)
			if r.hooks.DDL != nil {
				r.hooks.DDL(outcome.DDL, state.Position)
			}
			return ErrDDLPause
		}
		if outcome.MetadataProgress {
			if err := commit(time.Time{}, true); err != nil {
				return err
			}
		} else if outcome.Commit {
			if err := commit(outcome.Time, false); err != nil {
				return err
			}
		}
		if time.Since(lastHeadCheck) >= time.Second {
			if err := publish(time.Time{}, true); err != nil {
				totals.Position, totals.SourceHead = applied, head
				emitStats(true)
				return err
			}
		}
	}
}

// applyPending gates both counters and writes on the same target checkpoint.
// A reconnect can replay the last GTID, including INSERTs into no-PK tables.
func (s *transactionState) applyPending(applied Position, metrics *datamigrate.RunMetrics, apply func() (Stats, error)) (Stats, bool, error) {
	if PositionReached(applied, s.Position) {
		s.Changes = nil
		return Stats{}, false, nil
	}
	stats, err := apply()
	if err != nil {
		return Stats{}, false, err
	}
	recordCommittedChanges(metrics, s.Changes, stats)
	s.Changes = nil
	return stats, true, nil
}

func recordCommittedChanges(metrics *datamigrate.RunMetrics, changes []Change, stats Stats) {
	count := stats.Inserts + stats.Updates + stats.Deletes
	if metrics == nil || count == 0 {
		return
	}
	var size int64
	var table string
	for _, ch := range changes {
		row := ch.After
		if ch.Action == "delete" {
			row = ch.Before
		}
		size += datamigrate.EstimateRowBytes(row)
		if ch.Table != nil {
			table = ch.Table.Name
		}
	}
	metrics.CDCCommit(table, count, size)
}

func tableNames(tables []TableInfo) []string {
	result := make([]string, len(tables))
	for i := range tables {
		result[i] = tables[i].Name
	}
	return result
}

// PositionReached reports whether applied includes the requested GTID set or
// has reached/passed the requested file position.
func PositionReached(applied, requested Position) bool {
	if requested.GTID != "" && applied.GTID != "" {
		a, e1 := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, applied.GTID)
		b, e2 := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, requested.GTID)
		return e1 == nil && e2 == nil && a.Contain(b)
	}
	if requested.File == "" {
		return requested.GTID == "" && requested.Pos == 0
	}
	if applied.File == requested.File {
		return applied.Pos >= requested.Pos
	}
	ai, aok := binlogIndex(applied.File)
	bi, bok := binlogIndex(requested.File)
	return aok && bok && sameBinlogFamily(applied.File, requested.File) && ai > bi
}

func PositionEquivalent(a, b Position) bool {
	if a.File != "" && b.File != "" && (a.File != b.File || a.Pos != b.Pos) {
		return false
	}
	if a.GTID != "" && b.GTID != "" {
		as, e1 := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, a.GTID)
		bs, e2 := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, b.GTID)
		return e1 == nil && e2 == nil && as.Equal(bs)
	}
	if a.File == "" || b.File == "" {
		return false
	}
	return a.File == b.File && a.Pos == b.Pos
}

func binlogIndex(file string) (uint64, bool) {
	i := strings.LastIndex(file, ".")
	if i < 0 {
		return 0, false
	}
	n, e := strconv.ParseUint(file[i+1:], 10, 64)
	return n, e == nil
}

func formatSID(sid []byte) string {
	h := hex.EncodeToString(sid)
	if len(h) != 32 {
		return h
	}
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
func mergeGTID(set, one string) string {
	if one == "" {
		return set
	}
	if set == "" {
		return one
	}
	g, e := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, set)
	if e != nil {
		return set
	}
	if e = g.Update(one); e != nil {
		return set
	}
	return g.String()
}
func addStats(a, b Stats) Stats {
	a.Inserts += b.Inserts
	a.Updates += b.Updates
	a.Deletes += b.Deletes
	a.Skipped += b.Skipped
	a.Warnings += b.Warnings
	a.Position = b.Position
	a.LastEventAt = b.LastEventAt
	return a
}

func AcknowledgeDDL(ctx context.Context, cfg Config, p Position) error {
	_, err := AcknowledgeDDLRecord(ctx, cfg, p)
	return err
}

func SaveTargetCheckpoint(ctx context.Context, cfg Config, p Position) error {
	a, e := newTargetApplier(ctx, cfg)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.SaveCheckpoint(ctx, p)
}

func LoadTargetCheckpoint(ctx context.Context, cfg Config) (Position, bool, error) {
	openApplier := newTargetApplier
	if cfg.ManagedCheckpoint {
		openApplier = newExistingTargetApplier
	}
	a, e := openApplier(ctx, cfg)
	if e != nil {
		return Position{}, false, e
	}
	defer a.Close()
	return a.LoadCheckpoint(ctx)
}

func SaveTargetBootstrapRecord(ctx context.Context, cfg Config, record BootstrapRecord) error {
	a, e := openBootstrapTargetForUpdate(ctx, cfg)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.SaveBootstrapRecord(ctx, record)
}

func LoadTargetBootstrapRecord(ctx context.Context, cfg Config) (BootstrapRecord, bool, error) {
	openApplier := newTargetApplier
	if cfg.ManagedCheckpoint {
		openApplier = newExistingTargetApplier
	}
	a, e := openApplier(ctx, cfg)
	if e != nil {
		return BootstrapRecord{}, false, e
	}
	defer a.Close()
	return a.LoadBootstrapRecord(ctx)
}

func FinalizeTargetBootstrap(ctx context.Context, cfg Config, record BootstrapRecord) error {
	a, e := openBootstrapTargetForUpdate(ctx, cfg)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.FinalizeBootstrap(ctx, record)
}

func AbortTargetBootstrap(ctx context.Context, cfg Config) error {
	a, e := openBootstrapTargetForUpdate(ctx, cfg)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.MarkBootstrapAborted(ctx)
}

func openBootstrapTargetForUpdate(ctx context.Context, cfg Config) (targetApplier, error) {
	if !cfg.ManagedCheckpoint {
		return newTargetApplier(ctx, cfg)
	}
	a, err := newExistingTargetApplier(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err = checkTargetSchemaOwner(ctx, a); err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

func SyncSequences(ctx context.Context, cfg Config) error {
	src, e := OpenSource(cfg.SourceDSN)
	if e != nil {
		return e
	}
	defer src.Close()
	tables, e := LoadConfiguredTables(ctx, src, cfg)
	if e != nil {
		return e
	}
	a, e := newTargetApplier(ctx, cfg)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.SyncSequences(ctx, tables)
}
