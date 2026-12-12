package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"sync"
	"time"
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
	Slow                   []SlowTable
	LagSeconds             *int64
}

type SlowTable struct {
	Table      string `json:"table"`
	DurationMS int64  `json:"duration_ms"`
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
	publishMu sync.Mutex
	mu        sync.Mutex
	value     MetricSnapshot
	started   map[*metricTable]struct{}
	knownRows int
	rowSum    int64
}

// A native migration can copy the same source into multiple physical
// tables (for example, an extra materialized-view history snapshot).
type metricTable struct {
	name  string
	start time.Time
}

// TrackMetrics returns a child context and an idempotent final sampler. Call
// the sampler before releasing ownership of the job, including on pause.
func TrackMetrics(ctx context.Context, id string, owner uint, kind string) (context.Context, func()) {
	metricRuns.Lock()
	defer metricRuns.Unlock()
	if id == "" || metricRuns.sink == nil || metricRuns.active[id] != nil {
		return ctx, func() {}
	}
	r := &RunMetrics{
		value:   MetricSnapshot{JobID: id, OwnerID: owner, Kind: kind, Stage: "initializing"},
		started: make(map[*metricTable]struct{}),
	}
	metricRuns.active[id] = r
	return context.WithValue(ctx, metricContextKey{}, r), func() { r.publish(true) }
}

func MetricsFromContext(ctx context.Context) *RunMetrics {
	r, _ := ctx.Value(metricContextKey{}).(*RunMetrics)
	return r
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
	s.Slow = slices.Clone(s.Slow)
	if s.LagSeconds != nil {
		s.LagSeconds = new(*s.LagSeconds)
	}
	now := time.Now()
	var first time.Time
	for table := range r.started {
		name, start := table.name, table.start
		if first.IsZero() || start.Before(first) || (start.Equal(first) && name < s.CurrentTable) {
			first, s.CurrentTable = start, name
		}
		if s.Stage == "data" {
			s.addSlow(name, now.Sub(start))
		}
	}
	return s
}

func (s *MetricSnapshot) addSlow(name string, elapsed time.Duration) {
	ms := elapsed.Milliseconds()
	index := 0
	for index < len(s.Slow) && (s.Slow[index].DurationMS > ms || s.Slow[index].DurationMS == ms && s.Slow[index].Table < name) {
		index++
	}
	if index < 10 {
		if len(s.Slow) < 10 {
			s.Slow = append(s.Slow, SlowTable{})
		}
		copy(s.Slow[index+1:], s.Slow[index:])
		s.Slow[index] = SlowTable{Table: name, DurationMS: ms}
	}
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

func (r *RunMetrics) table(name string) func() {
	if r == nil {
		return func() {}
	}
	r.mu.Lock()
	table := &metricTable{name, time.Now()}
	r.started[table] = struct{}{}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, ok := r.started[table]; ok {
			delete(r.started, table)
			r.value.Done++
			if r.value.Stage == "data" {
				r.value.addSlow(name, time.Since(table.start))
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
	if !caughtUp && lastEvent.IsZero() {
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
