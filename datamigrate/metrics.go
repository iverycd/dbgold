package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
)

// MetricSnapshot holds counters for one execution. A resumed CDC job starts a
// new execution. TotalRows stays zero until all source counts are known.
type MetricSnapshot struct {
	JobID                  string
	OwnerID                uint
	Kind                   string
	Stage                  string
	CurrentTable           string
	Done, Total            int
	Rows, Bytes, TotalRows int64
	Copies                 []TableCopy
	LagSeconds             *int64
}

// TableCopy is an absolute reading for one physical copy. Each publication
// includes active tables and those that finished since the previous sample.
type TableCopy struct {
	CopyID, Table           string
	DurationMS, Rows, Bytes int64
	UpdatedUnix             int64
}

var metricRuns = struct {
	sync.Mutex
	active map[string]*RunMetrics
	sink   func(MetricSnapshot, bool)
}{active: make(map[string]*RunMetrics)}

// SetMetricsSink installs the dashboard sampler. Callbacks for one execution
// are serialized and run without holding the lock needed by copy workers.
func SetMetricsSink(sink func(snapshot MetricSnapshot, final bool)) {
	metricRuns.Lock()
	metricRuns.sink = sink
	metricRuns.Unlock()
}

type metricContextKey struct{}

// RunMetrics belongs to the task context, independent of stream subscribers,
// repair attempts and the mutable report. No business rows are retained.
type RunMetrics struct {
	*metricState
	current *metricTable
}

// The root and its table-scoped contexts share counters and one lock, so
// each acknowledged batch appears in the task and table in the same sample.
type metricState struct {
	lastCDCProbe time.Time
	publishMu    sync.Mutex
	mu           sync.Mutex
	value        MetricSnapshot
	started      map[*metricTable]struct{}
	knownRows    int
	rowSum       int64
}

// A native migration can copy the same source into multiple physical
// tables (for example, an extra materialized-view history snapshot).
type metricTable struct {
	TableCopy
	start time.Time
}

func (t *metricTable) reading(now time.Time) TableCopy {
	c := t.TableCopy
	c.DurationMS = now.Sub(t.start).Milliseconds()
	c.UpdatedUnix = now.Unix()
	return c
}

// TrackMetrics returns a child context and an idempotent final sampler. Call
// the sampler before releasing ownership of the job, including on pause.
func TrackMetrics(ctx context.Context, id string, owner uint, kind string) (context.Context, func()) {
	metricRuns.Lock()
	defer metricRuns.Unlock()
	if id == "" || metricRuns.sink == nil || metricRuns.active[id] != nil {
		return ctx, func() {}
	}
	r := &RunMetrics{metricState: &metricState{
		value:   MetricSnapshot{JobID: id, OwnerID: owner, Kind: kind, Stage: "initializing"},
		started: make(map[*metricTable]struct{}),
	}}
	metricRuns.active[id] = r
	return context.WithValue(ctx, metricContextKey{}, r), func() { r.publish(true) }
}

func MetricsFromContext(ctx context.Context) *RunMetrics {
	r, _ := ctx.Value(metricContextKey{}).(*RunMetrics)
	return r
}

// EstimatedTransferBytes reads the committed total without consuming the
// completed table copies waiting for the dashboard sampler. Nil means untracked.
func (r *RunMetrics) EstimatedTransferBytes() *int64 {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return new(r.value.Bytes)
}

// SampleMetrics never reads a job log or contacts a source or target database.
func SampleMetrics() {
	metricRuns.Lock()
	runs := make([]*RunMetrics, 0, len(metricRuns.active))
	for _, r := range metricRuns.active {
		runs = append(runs, r)
	}
	metricRuns.Unlock()
	for _, r := range runs {
		r.publish(false)
	}
}

func (r *RunMetrics) publish(final bool) {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	metricRuns.Lock()
	if metricRuns.active[r.value.JobID] != r {
		metricRuns.Unlock()
		return
	}
	sink := metricRuns.sink
	metricRuns.Unlock()
	if sink != nil {
		sink(r.snapshot(), final)
	}
	if final {
		metricRuns.Lock()
		delete(metricRuns.active, r.value.JobID)
		metricRuns.Unlock()
	}
}

func (r *RunMetrics) snapshot() MetricSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.value
	if !r.lastCDCProbe.IsZero() && time.Since(r.lastCDCProbe) > 15*time.Second {
		s.LagSeconds = nil
	}
	// Hand off the completed readings once. A long-running CDC stream must
	// never refresh a finished snapshot table's last activity.
	r.value.Copies = nil
	if s.LagSeconds != nil {
		s.LagSeconds = new(*s.LagSeconds)
	}
	now := time.Now()
	var first time.Time
	for table := range r.started {
		name, start := table.Table, table.start
		if first.IsZero() || start.Before(first) || (start.Equal(first) && name < s.CurrentTable) {
			first, s.CurrentTable = start, name
		}
		if table.CopyID != "" {
			s.Copies = append(s.Copies, table.reading(now))
		}
	}
	return s
}

func (r *RunMetrics) SetStage(stage string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.value.Stage = stage
	r.mu.Unlock()
}

// plan sets a stage-local denominator. Schema and copy progress do not add up
// to a task percentage, and blocked tables are excluded from the copy plan.
func (r *RunMetrics) plan(stage string, tables int) {
	r.planWithRows(stage, tables, 0)
}

func (r *RunMetrics) planWithRows(stage string, tables int, rows int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.value.Stage, r.value.Done, r.value.Total = stage, 0, tables
	r.value.TotalRows, r.knownRows, r.rowSum = rows, 0, 0
	r.mu.Unlock()
}

func (m *Migrator) planSchemaMetrics(ctx context.Context, total int) {
	r := MetricsFromContext(ctx)
	if m.cfg.objectMode() || len(m.cfg.ViewNames) != 0 {
		r.SetStage("objects")
	} else if m.cfg.Content != "data_only" {
		r.plan("schema", total)
	}
}

// knownTableRows is called once per table, only for counts already obtained
// by the migration plan. A partial sum must never become a job denominator.
func (r *RunMetrics) knownTableRows(rows int64) {
	if r == nil || rows < 0 {
		return
	}
	r.mu.Lock()
	r.rowSum += rows
	r.knownRows++
	if r.knownRows == r.value.Total {
		r.value.TotalRows = r.rowSum
	}
	r.mu.Unlock()
}

func (r *RunMetrics) finishCounts(counts []TableRowCount) {
	if r == nil || len(counts) == 0 {
		return
	}
	var total int64
	for _, count := range counts {
		if !count.Match {
			return
		}
		total += count.Src
	}
	r.mu.Lock()
	if len(counts) == r.value.Total && total == r.value.Rows {
		r.value.TotalRows = total
	}
	r.mu.Unlock()
}

func planCopyMetrics[T any](ctx context.Context, tables []T, ready func(T) bool) {
	r := MetricsFromContext(ctx)
	if r == nil {
		return
	}
	var total int
	for _, t := range tables {
		if ready(t) {
			total++
		}
	}
	r.plan("data", total)
}

// Schema work contributes to progress but has no data-copy reading.
func (r *RunMetrics) table(name string) func() {
	if r == nil {
		return func() {}
	}
	return r.trackTable(&metricTable{TableCopy: TableCopy{Table: name}, start: time.Now()})
}

// Bind the copy to its workers, not to the task's display name. Tables can
// run concurrently, and partition writers may use a different target name.
func startTableCopy(ctx context.Context, name string) (context.Context, func()) {
	r := MetricsFromContext(ctx)
	if r == nil {
		return ctx, func() {}
	}
	t := &metricTable{TableCopy: TableCopy{CopyID: uuid.NewString(), Table: name}, start: time.Now()}
	child := &RunMetrics{metricState: r.metricState, current: t}
	return context.WithValue(ctx, metricContextKey{}, child), r.trackTable(t)
}

func (r *RunMetrics) trackTable(table *metricTable) func() {
	r.mu.Lock()
	r.started[table] = struct{}{}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, ok := r.started[table]; ok {
			delete(r.started, table)
			r.value.Done++
			if table.CopyID != "" {
				r.value.Copies = append(r.value.Copies, table.reading(time.Now()))
			}
		}
	}
}

// EstimateRowBytes measures business values, excluding SQL, protocol and
// storage overhead. Never invoke driver methods (LOBs can perform I/O).
func EstimateRowBytes(row []any) int64 {
	var n int64
	for _, val := range row {
		n += estimateValueBytes(val, 8)
	}
	return n
}

func estimateValueBytes(value any, fallback int64) int64 {
	switch v := value.(type) {
	case nil:
		return 0
	case string:
		return int64(len(v))
	case []byte:
		return int64(len(v))
	case sql.RawBytes:
		return int64(len(v))
	case json.RawMessage:
		return int64(len(v))
	case bool, uint8, int8:
		return 1
	case int16, uint16:
		return 2
	case int32, uint32, float32:
		return 4
	case int, uint, int64, uint64, float64, time.Time:
		return 8
	case [16]byte:
		return 16
	default:
		return fallback
	}
}

func (r *RunMetrics) committed(rows [][]any) {
	if r == nil {
		return
	}
	var size int64
	for _, row := range rows {
		size += EstimateRowBytes(row)
	}
	r.add(int64(len(rows)), size)
}

func (r *RunMetrics) add(count, size int64) {
	if r == nil || count <= 0 {
		return
	}
	r.mu.Lock()
	r.value.Rows += count
	r.value.Bytes += size
	if r.current != nil {
		r.current.Rows += count
		r.current.Bytes += size
	}
	r.mu.Unlock()
}

// BeginCDC keeps snapshot totals for this execution but removes the finite
// table/row denominator once the continuous change stream starts.
func (r *RunMetrics) BeginCDC() {
	r.plan("initializing", 0)
}

// CDCCommit is called after both the changes and the checkpoint commit.
func (r *RunMetrics) CDCCommit(table string, count, size int64) {
	if r == nil || count <= 0 {
		return
	}
	r.mu.Lock()
	r.value.Rows += count
	r.value.Bytes += size
	r.value.CurrentTable = table
	r.mu.Unlock()
}

// CDCProgress publishes stage and lag from the same watermark. A missing
// timestamp alone does not imply zero lag.
func (r *RunMetrics) CDCProgress(phase string, caughtUp bool, lag int64, lastEvent time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.value.Stage = phase
	r.lastCDCProbe = time.Now()
	if !caughtUp && (lastEvent.IsZero() || lag < 0) {
		r.value.LagSeconds = nil
	} else {
		if caughtUp {
			lag = 0
		}
		if r.value.LagSeconds == nil {
			r.value.LagSeconds = new(int64)
		}
		*r.value.LagSeconds = lag
	}
	r.mu.Unlock()
}
