package handler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"dbgold/store"
	xugudriver "gitee.com/XuguDB/go-xugu-driver"
	"github.com/google/uuid"
)

var queryWorkbench *queryWorkspaces

const worksheetIdle = 30 * time.Minute

type queryWorkspaces struct {
	mu       sync.Mutex
	sessions map[string]*queryWorksheet
	dir      string
	maxBytes int64
	timeout  time.Duration
	stop     chan struct{}
	closed   bool
	open     func(context.Context, *store.Connection, string) (worksheetBackend, error)
	audit    func(*store.QueryAudit)
}

type queryWorksheet struct {
	closeBackend sync.Once
	mu           sync.Mutex
	owner        uint
	connection   store.Connection
	targetToken  *string
	catalog      string
	namespace    string
	backend      worksheetBackend
	lastUse      time.Time
	closed, lost bool
	transaction  string
	current      *worksheetExecution
	// Only identifiers survive replacement, so retrying a superseded HTTP
	// request can never submit its SQL a second time on this connection.
	requests map[string]struct{}
}

type worksheetIntent struct {
	sqlHash [32]byte
	mode    string
	cursor  int
}

type worksheetExecution struct {
	intent                     worksheetIntent
	id, requestID, dir, status string
	cancel                     context.CancelFunc
	done                       chan struct{}
	steps                      []*worksheetStep
}

type worksheetStep struct {
	Line          int                `json:"line"`
	EndLine       int                `json:"end_line"`
	StatementType string             `json:"statement_type"`
	Status        string             `json:"status"`
	Error         string             `json:"error,omitempty"`
	DurationMS    int64              `json:"duration_ms"`
	Results       []*worksheetResult `json:"results"`
}
type worksheetResult struct {
	ID           string              `json:"id"`
	Kind         string              `json:"kind"`
	Columns      []queryResultColumn `json:"columns"`
	ReadCount    int                 `json:"read_count"`
	RowCount     int                 `json:"row_count"`
	AffectedRows int64               `json:"affected_rows"`
	Complete     bool                `json:"complete"`
	spool        *querySpool
}

// Only remove our own execution directories. The listener is already bound,
// making the cache unique to this service instance and SQLite database.
func StartQueryWorkspaces(sqlitePath, address string, maxBytes int64, timeout time.Duration) (func(), error) {
	key := sha256.Sum256([]byte(address))
	root := filepath.Join(filepath.Dir(sqlitePath), fmt.Sprintf(".%s-query-%x", filepath.Base(sqlitePath), key[:6]))
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	st, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("查询临时目录无效: %s", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "execution-") {
			if err = os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	m := &queryWorkspaces{
		dir: root, sessions: make(map[string]*queryWorksheet),
		maxBytes: maxBytes, timeout: timeout, stop: make(chan struct{}),
		open: openWorksheet, audit: persistQueryAudit,
	}
	queryWorkbench = m
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case now := <-t.C:
				m.expire(now)
			}
		}
	}()
	return m.shutdown, nil
}

func (s *queryWorksheet) expired(now time.Time) bool {
	return (s.current == nil || s.current.status != "running") && now.Sub(s.lastUse) >= worksheetIdle
}

func (m *queryWorkspaces) expire(now time.Time) {
	m.mu.Lock()
	var expired []*queryWorksheet
	for id, s := range m.sessions {
		s.mu.Lock()
		if s.expired(now) {
			delete(m.sessions, id)
			s.closed = true
			expired = append(expired, s)
		}
		s.mu.Unlock()
	}
	m.mu.Unlock()
	for _, s := range expired {
		s.dispose()
	}
}
func (m *queryWorkspaces) shutdown() {
	m.mu.Lock()
	m.closed = true
	close(m.stop)
	sessions := m.sessions
	m.sessions = nil
	m.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		s.closed = true
		if s.current != nil {
			s.current.cancel()
		}
		s.mu.Unlock()
	}
	for _, s := range sessions {
		s.dispose()
	}
}
func (s *queryWorksheet) dispose() {
	s.mu.Lock()
	e := s.current
	if e != nil {
		e.cancel()
	}
	s.mu.Unlock()
	if e != nil {
		<-e.done
		removeExecutionFiles(e.dir)
	}
	s.closeBackend.Do(s.backend.close)
}
func removeExecutionFiles(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		slog.Error("清理查询临时结果失败", "error", err)
	}
}

// A statement may already have taken effect when its output cannot be read
// or stored. Preserve that distinction for writes and RETURNING results.
type worksheetOutputError struct{ err error }

func (e *worksheetOutputError) Error() string {
	return fmt.Sprintf("临时结果读取或写入失败: %v", e.err)
}
func (e *worksheetOutputError) Unwrap() error { return e.err }
func resultOutputError(err error) error {
	if err == nil {
		return nil
	}
	return &worksheetOutputError{err: err}
}

type stepOutput struct {
	session   *queryWorksheet
	execution *worksheetExecution
	step      *worksheetStep
	active    *worksheetResult
}

func (o *stepOutput) finish(complete bool) error {
	if o.active == nil {
		return nil
	}
	r := o.active
	o.active = nil
	err := r.spool.finish()
	o.session.mu.Lock()
	r.ReadCount = int(r.spool.received.Load())
	r.RowCount = r.spool.length()
	r.Complete = complete && err == nil
	o.session.mu.Unlock()
	return resultOutputError(err)
}
func (o *stepOutput) columns(names, types []string) error {
	if err := o.finish(true); err != nil {
		return err
	}
	spool, err := newQuerySpool(o.execution.dir)
	if err != nil {
		return resultOutputError(err)
	}
	r := &worksheetResult{ID: uuid.NewString(), Kind: "rows", Columns: make([]queryResultColumn, len(names)), spool: spool}
	for i, name := range names {
		r.Columns[i].Name = name
		if i < len(types) {
			r.Columns[i].Type = types[i]
		}
	}
	o.active = r
	o.session.mu.Lock()
	o.step.Results = append(o.step.Results, r)
	o.session.mu.Unlock()
	return nil
}
func (o *stepOutput) row(values []any) error {
	if o.active == nil || len(values) != len(o.active.Columns) {
		return resultOutputError(fmt.Errorf("结果列数与元数据不匹配"))
	}
	for i := range values {
		values[i] = normalizeQueryValue(values[i], o.active.Columns[i].Type)
	}
	return resultOutputError(o.active.spool.append(values))
}
func (o *stepOutput) command(affected int64) error {
	if err := o.finish(true); err != nil {
		return err
	}
	r := &worksheetResult{ID: uuid.NewString(), Kind: "command", AffectedRows: affected, Complete: true, Columns: []queryResultColumn{}}
	o.session.mu.Lock()
	o.step.Results = append(o.step.Results, r)
	o.session.mu.Unlock()
	return nil
}

func (m *queryWorkspaces) run(ctx context.Context, s *queryWorksheet, e *worksheetExecution, batches []queryBatch, confirmed bool, ip string) {
	if s.connection.DBType == "xugu" {
		ctx = xugudriver.WithWorksheetTempDir(ctx, e.dir)
	}
	defer close(e.done)
	defer e.cancel()
	status := "success"
	for _, b := range batches {
		if ctx.Err() != nil {
			status = "cancelled"
			break
		}
		started := time.Now()
		step := &worksheetStep{Line: b.line, EndLine: b.endLine, StatementType: b.StatementType, Status: "running", Results: []*worksheetResult{}}
		s.mu.Lock()
		e.steps = append(e.steps, step)
		s.mu.Unlock()
		out := &stepOutput{session: s, execution: e, step: step}
		stepCtx, cancel := context.WithTimeout(ctx, m.timeout)
		err := s.backend.execute(stepCtx, b, out)
		dbErr := err
		finishErr := out.finish(err == nil)
		if err == nil {
			err = finishErr
		}
		interrupted := stepCtx.Err() != nil
		cancel()
		lost := dbErr != nil && (lostWorksheet(dbErr) || interrupted)
		if err != nil {
			status = "failed"
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				status = "cancelled"
			}
			var outputErr *worksheetOutputError
			if errors.As(err, &outputErr) && b.RiskLevel != "readonly" {
				if dbErr == nil {
					err = fmt.Errorf("数据库已完成执行，%w", err)
				} else {
					status = "unknown"
					err = fmt.Errorf("SQL 已发送，写入结果待核实。%w", err)
				}
			}
			if lost && b.RiskLevel != "readonly" {
				status = "unknown"
			}
		}
		s.mu.Lock()
		s.transaction = s.backend.transaction()
		if lost {
			s.lost = true
			s.transaction = "unknown"
		}
		step.Status = status
		step.DurationMS = time.Since(started).Milliseconds()
		if err != nil {
			step.Error = err.Error()
		}
		if changesQueryTarget(b.words) {
			s.targetToken = nil
		}
		a := &store.QueryAudit{
			OwnerID: s.owner, ConnectionID: s.connection.ID, ConnectionName: s.connection.Name,
			DBType: s.connection.DBType, TargetToken: s.targetToken, Catalog: s.catalog, Namespace: s.namespace, SQLText: b.text,
			StatementType: b.StatementType, RiskLevel: b.RiskLevel, Confirmed: confirmed,
			Status: status, DurationMS: step.DurationMS, CreatedAt: started,
			ClientIP: ip, ErrorText: truncateQueryError(step.Error),
		}
		for _, r := range step.Results {
			a.RowCount += int64(r.RowCount)
			if r.AffectedRows >= 0 {
				a.AffectedRows += r.AffectedRows
			}
			if !r.Complete {
				a.Truncated = true
			}
		}
		s.mu.Unlock()
		m.audit(a)
		if lost {
			s.closeBackend.Do(s.backend.close)
		}
		if err != nil {
			break
		}
	}
	s.mu.Lock()
	e.status = status
	s.lastUse = time.Now()
	s.mu.Unlock()
}
