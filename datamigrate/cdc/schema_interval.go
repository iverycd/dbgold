package cdc

import (
	"context"
	"fmt"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

// Scan raw events. Do not use current metadata to decode historical values
// or decompress a potentially enormous unsupported transaction.
func validateSchemaInterval(ctx context.Context, cfg Config, start, head Position) error {
	return validateSchemaIntervalWithProgress(ctx, cfg, start, head, nil)
}

func validateSchemaIntervalWithProgress(ctx context.Context, cfg Config, start, head Position, progress func(Position, Position)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if progress != nil {
		progress(start, head)
	}
	if start.GTID != "" {
		applied, err := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, start.GTID)
		if err != nil {
			return fmt.Errorf("GTID 格式错误: %w", err)
		}
		executed, err := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, head.GTID)
		if err != nil || !executed.Contain(applied) {
			return fmt.Errorf("历史 GTID 不属于当前源库已执行集合")
		}
		if executed.Equal(applied) {
			if progress != nil {
				progress(head, head)
			}
			return ctx.Err()
		}
		// GTID sets may contain holes. Find the first missing transaction,
		// then inspect *all* physical events, including previously applied DDL.
		physical, err := firstMissingGTID(ctx, cfg, applied)
		if err != nil {
			return err
		}
		start.File, start.Pos = physical.File, physical.Pos
	}
	scope := sourceDependencyScope(cfg.SourceDatabase, cfg.TableNames, cfg.SourceSchema.Dependencies)
	for _, t := range cfg.SourceSchema.Tables {
		if scope.selected[sourceTable{cfg.SourceDatabase, t.Name}] {
			scope.watchInboundDDL([]TableInfo{{InboundForeignKeys: t.InboundForeignKeys}})
		}
	}
	return scanSourceInterval(ctx, cfg, start, head, scope, false, progress)
}

func newIntervalSyncer(cfg Config) *replication.BinlogSyncer {
	return replication.NewBinlogSyncer(replication.BinlogSyncerConfig{
		Option:   replicationIdentity(cfg.SourceUUID),
		ServerID: cfg.ServerID, Flavor: "mysql", Host: cfg.SourceHost, Port: cfg.SourcePort, User: cfg.SourceUser, Password: cfg.SourcePassword,
		RawModeEnabled: true, VerifyChecksum: true, DisableRetrySync: true, ReadTimeout: 30 * time.Second, EventCacheCount: 16,
	})
}

func firstMissingGTID(ctx context.Context, cfg Config, applied gomysql.GTIDSet) (Position, error) {
	if cfg.ServerID == 0 {
		return Position{}, fmt.Errorf("核验历史 GTID 需要有效的复制 server_id")
	}
	syncer := newIntervalSyncer(cfg)
	defer syncer.Close()
	stream, err := syncer.StartSyncGTID(applied)
	if err != nil {
		return Position{}, fmt.Errorf("定位历史 GTID 失败: %w", err)
	}
	var p Position
	for {
		ev, err := stream.GetEvent(ctx)
		if err != nil {
			return Position{}, fmt.Errorf("无法确定历史 GTID 对应的物理位点: %w", err)
		}
		if rotate, ok := ev.Event.(*replication.RotateEvent); ok {
			p.File = string(rotate.NextLogName)
		}
		switch ev.Header.EventType {
		case replication.GTID_TAGGED_LOG_EVENT:
			return Position{}, unsupportedTaggedGTID(p, ev.Header.LogPos)
		case replication.GTID_EVENT:
			if p.File == "" || ev.Header.EventSize < replication.EventHeaderSize || ev.Header.LogPos < ev.Header.EventSize || ev.Header.LogPos-ev.Header.EventSize < 4 {
				return Position{}, fmt.Errorf("无法确定 GTID 历史起点的物理事务边界，请重新建立起点")
			}
			p.Pos = ev.Header.LogPos - ev.Header.EventSize
			return p, nil
		case replication.ROTATE_EVENT, replication.FORMAT_DESCRIPTION_EVENT, replication.PREVIOUS_GTIDS_EVENT, replication.STOP_EVENT,
			replication.HEARTBEAT_EVENT, replication.HEARTBEAT_LOG_EVENT_V2:
		default:
			return Position{}, fmt.Errorf("历史 GTID 起点前遇到无法确认边界的 %s（%s:%d）", ev.Header.EventType, p.File, ev.Header.LogPos)
		}
	}
}

func scanSourceInterval(ctx context.Context, cfg Config, start, head Position, scope sourceScope, cutover bool, progress func(Position, Position)) error {
	scanner, err := newIntervalScanner(start, head, scope, cutover)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !scanner.atHead() {
		if cfg.ServerID == 0 {
			return fmt.Errorf("核验源 binlog 区间需要有效的复制 server_id")
		}
		syncer := newIntervalSyncer(cfg)
		defer syncer.Close()
		stream, err := syncer.StartSync(gomysql.Position{Name: start.File, Pos: start.Pos})
		if err != nil {
			return fmt.Errorf("核验源 binlog 区间失败: %w", err)
		}
		last := time.Now()
		for !scanner.atHead() {
			if err := ctx.Err(); err != nil {
				return err
			}
			ev, err := stream.GetEvent(ctx)
			if err != nil {
				return fmt.Errorf("无法确认 binlog 区间完整性（%s:%d）: %w", scanner.pos.File, scanner.pos.Pos, err)
			}
			if err := scanner.consume(ev); err != nil {
				return fmt.Errorf("核验源 binlog 失败（%s:%d），原检查点保留: %w", scanner.pos.File, ev.Header.LogPos, err)
			}
			if progress != nil && time.Since(last) >= time.Second && !scanner.atHead() {
				progress(scanner.pos, head)
				last = time.Now()
			}
		}
	}
	if err := scanner.finish(); err != nil {
		return err
	}
	if progress != nil {
		progress(head, head)
	}
	return ctx.Err()
}

func sameBinlogFamily(a, b string) bool {
	ai, bi := strings.LastIndexByte(a, '.'), strings.LastIndexByte(b, '.')
	return ai > 0 && bi > 0 && a[:ai] == b[:bi]
}

func validPhysicalRange(a, b Position) bool {
	if a.File == "" || b.File == "" || a.Pos < 4 || b.Pos < 4 {
		return false
	}
	if a.File == b.File {
		return a.Pos <= b.Pos
	}
	from, ok1 := binlogIndex(a.File)
	to, ok2 := binlogIndex(b.File)
	return ok1 && ok2 && sameBinlogFamily(a.File, b.File) && from < to
}

type intervalScanner struct {
	pos, head         Position
	applied, executed gomysql.GTIDSet
	parser            *replication.BinlogParser
	tx                intervalTransactionState
}

func newIntervalScanner(start, head Position, scope sourceScope, cutover bool) (*intervalScanner, error) {
	if !validPhysicalRange(start, head) {
		return nil, fmt.Errorf("源 binlog 物理位点缺失、回退或文件前缀不一致（%s:%d → %s:%d）", start.File, start.Pos, head.File, head.Pos)
	}
	s := &intervalScanner{pos: start, head: head, tx: intervalTransactionState{scope: scope, cutover: cutover}, parser: replication.NewBinlogParser()}
	// Decode only table identifiers, column bitmaps and event framing.
	s.parser.SetRowsEventDecodeFunc(func(e *replication.RowsEvent, data []byte) error {
		n, err := e.DecodeHeader(data)
		if err == nil && (n >= len(data) || e.Table == nil) {
			return fmt.Errorf("行事件缺少数据或表映射")
		}
		return err
	})
	if start.GTID != "" || cutover && head.GTID != "" {
		var err error
		s.applied, err = gomysql.ParseGTIDSet(gomysql.MySQLFlavor, start.GTID)
		if err != nil {
			return nil, fmt.Errorf("源起点 GTID 格式错误: %w", err)
		}
		s.executed, err = gomysql.ParseGTIDSet(gomysql.MySQLFlavor, head.GTID)
		if err != nil || !s.executed.Contain(s.applied) {
			return nil, fmt.Errorf("源 GTID 集合回退或格式错误")
		}
	}
	return s, nil
}

func (s *intervalScanner) atHead() bool { return s.pos.File == s.head.File && s.pos.Pos == s.head.Pos }
func (s *intervalScanner) finish() error {
	if !s.atHead() || s.tx.open {
		return fmt.Errorf("核验区间终点不是完整事务边界，需重新建立起点")
	}
	if s.applied != nil && !s.applied.Equal(s.executed) {
		return fmt.Errorf("物理 binlog 事件未覆盖完整的源 GTID 区间")
	}
	return nil
}

func (s *intervalScanner) consume(ev *replication.BinlogEvent) error {
	h := ev.Header
	switch h.EventType {
	case replication.HEARTBEAT_EVENT, replication.HEARTBEAT_LOG_EVENT_V2:
		return nil // A heartbeat never proves progress.
	case replication.ROTATE_EVENT:
		r, ok := ev.Event.(*replication.RotateEvent)
		if !ok {
			return fmt.Errorf("无法识别的轮转事件")
		}
		file := string(r.NextLogName)
		if !realBinlogMetadata(h) {
			// StartSync announces the requested file before delivering its
			// events. A synthetic announcement cannot bridge a missing file.
			if file == s.pos.File && r.Position >= 4 && r.Position <= uint64(s.pos.Pos) {
				return nil
			}
			return fmt.Errorf("binlog 人工轮转无法证明文件连续性")
		}
		from, ok1 := binlogIndex(s.pos.File)
		to, ok2 := binlogIndex(file)
		next := Position{File: file, Pos: 4, GTID: s.pos.GTID}
		if s.tx.open || !ok1 || !ok2 || !sameBinlogFamily(s.pos.File, file) || to != from+1 || r.Position != 4 ||
			!contiguousEvent(s.pos, h) || !validPhysicalRange(next, s.head) {
			return fmt.Errorf("binlog 轮转跨越未完成事务、跳过文件或位点不连续")
		}
		s.pos = next
		return nil
	}
	if err := s.decode(ev); err != nil {
		return err
	}
	if h.EventType == replication.FORMAT_DESCRIPTION_EVENT && (h.LogPos == 0 || h.Flags&replication.LOG_EVENT_ARTIFICIAL_F != 0) {
		return nil
	}
	if !contiguousEvent(s.pos, h) || s.pos.File == s.head.File && h.LogPos > s.head.Pos {
		return fmt.Errorf("binlog 位点不连续或越过固定核验终点")
	}
	if s.applied != nil {
		switch h.EventType {
		case replication.GTID_TAGGED_LOG_EVENT:
			return unsupportedTaggedGTID(s.pos, h.LogPos)
		case replication.ANONYMOUS_GTID_EVENT:
			return fmt.Errorf("GTID 核验区间中出现匿名事务")
		case replication.GTID_EVENT:
			g, ok := ev.Event.(*replication.GTIDEvent)
			if !ok || len(g.SID) != 16 || g.GNO <= 0 {
				return fmt.Errorf("GTID 事件不完整")
			}
			if err := s.applied.Update(fmt.Sprintf("%s:%d", formatSID(g.SID), g.GNO)); err != nil {
				return err
			}
		}
	}
	if err := s.tx.consume(ev); err != nil {
		return err
	}
	s.pos.Pos = h.LogPos
	return nil
}

func contiguousEvent(previous Position, h *replication.EventHeader) bool {
	return h.EventSize >= replication.EventHeaderSize && uint64(previous.Pos)+uint64(h.EventSize) == uint64(h.LogPos)
}

// The wire parser runs in raw mode to avoid processing compressed payloads.
// Reuse go-mysql's own table-map and row-header decoder on selected events.
// EventError includes raw data, so only return the event type and position.
func (s *intervalScanner) decode(ev *replication.BinlogEvent) (err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("%s 事件内容不完整", ev.Header.EventType)
		}
	}()
	switch ev.Header.EventType {
	case replication.QUERY_EVENT:
		if raw, ok := ev.Event.(*replication.GenericEvent); ok {
			query := &replication.QueryEvent{}
			if err := query.Decode(raw.Data); err != nil {
				return fmt.Errorf("历史 QueryEvent 数据不完整")
			}
			ev.Event = query
		}
	case replication.FORMAT_DESCRIPTION_EVENT, replication.TABLE_MAP_EVENT, replication.GTID_EVENT, replication.ANONYMOUS_GTID_EVENT, replication.XID_EVENT,
		replication.WRITE_ROWS_EVENTv0, replication.WRITE_ROWS_EVENTv1, replication.WRITE_ROWS_EVENTv2,
		replication.UPDATE_ROWS_EVENTv0, replication.UPDATE_ROWS_EVENTv1, replication.UPDATE_ROWS_EVENTv2,
		replication.DELETE_ROWS_EVENTv0, replication.DELETE_ROWS_EVENTv1, replication.DELETE_ROWS_EVENTv2, replication.PARTIAL_UPDATE_ROWS_EVENT:
		if len(ev.RawData) > 0 {
			decoded, err := s.parser.Parse(ev.RawData)
			if err != nil {
				return fmt.Errorf("%s 事件内容或表映射不完整", ev.Header.EventType)
			}
			ev.Event = decoded.Event
		}
	}
	return nil
}

type intervalTransactionState struct {
	open, began, rows bool
	scope             sourceScope
	cutover           bool
	effects           transactionEffects
}

func (s *intervalTransactionState) close(rollback bool) error {
	if !s.open {
		return fmt.Errorf("起点位于事务内部，请使用提交后的位点")
	}
	if !rollback && s.effects.impact != nil {
		return s.effects.impact
	}
	s.open, s.began, s.rows = false, false, false
	s.effects = transactionEffects{}
	return nil
}

func (s *intervalTransactionState) consume(ev *replication.BinlogEvent) error {
	var table sourceTable
	if row, ok := ev.Event.(*replication.RowsEvent); ok && row.Table != nil {
		table = sourceTable{string(row.Table.Schema), string(row.Table.Table)}
	}
	if err := checkUnsupportedBinlogEvent(ev, Position{}, s.scope.selected[table]); err != nil {
		return err
	}
	switch ev.Header.EventType {
	case replication.GTID_EVENT, replication.ANONYMOUS_GTID_EVENT, replication.GTID_TAGGED_LOG_EVENT:
		if s.open {
			return fmt.Errorf("前一事务缺少提交事件")
		}
		s.open = true
	case replication.QUERY_EVENT:
		event, ok := ev.Event.(*replication.QueryEvent)
		if !ok {
			return fmt.Errorf("历史 QueryEvent 数据不完整")
		}
		q, err := classifyBinlogQuery(string(event.Query), string(event.Schema), s.scope)
		if err != nil {
			return err
		}
		switch q.kind {
		case queryBegin:
			if s.began || s.rows {
				return fmt.Errorf("前一事务缺少提交事件")
			}
			s.open, s.began = true, true
		case querySavepoint, queryRelease, queryRollbackTo:
			if !s.open {
				return fmt.Errorf("起点位于事务内部，请使用提交后的位点")
			}
			_, err := s.effects.savepoint(q, 0)
			return err
		case queryCommit, queryRollback:
			return s.close(q.kind == queryRollback)
		case queryDDL, queryOtherDDL:
			if s.rows || s.began {
				return fmt.Errorf("未完成的事务中出现 DDL")
			}
			if q.kind == queryDDL && (s.cutover || len(s.scope.watched) > 0) {
				if s.cutover {
					return fmt.Errorf("指定表或关联表在停写边界之后存在源 DDL，无法确认停写")
				}
				return fmt.Errorf("起点之后存在源 DDL，无法用当前结构解释历史 binlog，请重新建立全量或增量起点")
			}
			s.open = false
		}
	case replication.TABLE_MAP_EVENT, replication.WRITE_ROWS_EVENTv0, replication.WRITE_ROWS_EVENTv1, replication.WRITE_ROWS_EVENTv2,
		replication.UPDATE_ROWS_EVENTv0, replication.UPDATE_ROWS_EVENTv1, replication.UPDATE_ROWS_EVENTv2,
		replication.DELETE_ROWS_EVENTv0, replication.DELETE_ROWS_EVENTv1, replication.DELETE_ROWS_EVENTv2, replication.PARTIAL_UPDATE_ROWS_EVENT:
		if !s.open {
			return fmt.Errorf("起点位于事务内部，请使用提交后的位点")
		}
		s.rows = true
		if ev.Header.EventType != replication.TABLE_MAP_EVENT && len(s.scope.watched) > 0 {
			if table.Name == "" || table.Schema == "" {
				return fmt.Errorf("无法识别行事件所属源表")
			}
			if s.effects.impact == nil {
				s.effects.impact = s.scope.rowImpact(table, ev.Header.EventType, s.cutover)
			}
		}
	case replication.XID_EVENT:
		return s.close(false)
	case replication.FORMAT_DESCRIPTION_EVENT, replication.PREVIOUS_GTIDS_EVENT, replication.STOP_EVENT:
		if s.open {
			return fmt.Errorf("binlog 文件元数据跨越未完成事务")
		}
	}
	return nil
}
