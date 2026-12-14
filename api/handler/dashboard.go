package handler

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"dbgold/datamigrate"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

// The sampler receives immutable execution counters, including one last
// callback for tasks that finish between ticks. Never write SQLite on a
// migration worker. After a resume the first delta starts at zero again.
type metricSampler struct {
	mu       sync.Mutex
	previous map[string]struct{ rows, bytes int64 }
	pending  []store.MetricUpdate
}

func (s *metricSampler) collect(p datamigrate.MetricSnapshot, final bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.previous == nil {
		s.previous = make(map[string]struct{ rows, bytes int64 })
	}
	old := s.previous[p.JobID]
	total := store.MetricTotal{JobID: p.JobID, OwnerID: p.OwnerID, Kind: p.Kind, Stage: p.Stage, CurrentTable: p.CurrentTable,
		Done: p.Done, Total: p.Total, TotalRows: p.TotalRows, UpdatedUnix: time.Now().Unix(),
		RowCount: max(0, p.Rows-old.rows), ByteCount: max(0, p.Bytes-old.bytes)}
	if len(p.Slow) > 0 {
		raw, _ := json.Marshal(p.Slow)
		total.SlowJSON = string(raw)
		total.LongestMS = p.Slow[0].DurationMS
	}
	s.pending = append(s.pending, store.MetricUpdate{MetricTotal: total, LagSeconds: p.LagSeconds})
	if final {
		delete(s.previous, p.JobID)
	} else {
		s.previous[p.JobID] = struct{ rows, bytes int64 }{p.Rows, p.Bytes}
	}
}

func (s *metricSampler) flush() {
	s.mu.Lock()
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	if err := store.SaveMetricUpdates(pending); err != nil {
		slog.Warn("could not persist dashboard samples", "error", err)
		s.mu.Lock()
		// Bound the backlog during a persistent SQLite outage.
		if len(pending)+len(s.pending) <= 10000 {
			s.pending = append(pending, s.pending...)
		} else {
			slog.Warn("dashboard sample backlog full", "dropped", len(pending))
		}
		s.mu.Unlock()
	}
}

func StartDashboard() func() {
	s := new(metricSampler)
	datamigrate.SetMetricsSink(s.collect)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		sample := time.NewTicker(5 * time.Second)
		compact := time.NewTicker(time.Minute)
		defer sample.Stop()
		defer compact.Stop()
		cleanup := func() {
			if err := store.CompactMetrics(time.Now()); err != nil {
				slog.Warn("dashboard compaction failed", "error", err)
			}
		}
		cleanup()
		for {
			select {
			case <-sample.C:
				datamigrate.SampleMetrics()
				s.flush()
			case <-compact.C:
				cleanup()
			case <-stop:
				datamigrate.SampleMetrics()
				datamigrate.SetMetricsSink(nil)
				s.flush()
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}

func GetMigrationDashboard(c *gin.Context) {
	d, err := store.LoadDashboard(middleware.GetCurrentUserID(c), middleware.IsAdmin(c), time.Now())
	if err != nil {
		c.JSON(500, gin.H{"error": "加载监控统计失败"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, d)
}

func GetMigrationTrends(c *gin.Context) {
	windows := map[string]struct{ seconds, step int64 }{
		"1m": {60, 5}, "5m": {300, 5},
		"1h": {3600, 5}, "24h": {86400, 60}, "7d": {7 * 86400, 600}, "30d": {30 * 86400, 3600},
	}
	window, ok := windows[c.DefaultQuery("range", "1h")]
	if !ok {
		c.JSON(400, gin.H{"error": "时间范围支持 1m、5m、1h、24h、7d、30d"})
		return
	}
	end := time.Now().Unix()
	start := end - window.seconds
	owner, admin, id := middleware.GetCurrentUserID(c), middleware.IsAdmin(c), c.Query("job_id")
	points, err := store.MetricTrend(owner, admin, id, start, end, window.step)
	var task *store.TaskTransfer
	if err == nil && id != "" {
		task, err = store.LoadTaskTransfer(owner, admin, id)
	}
	if err != nil {
		c.JSON(500, gin.H{"error": "加载历史趋势失败"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"from": start, "to": end, "step": window.step, "points": points, "task": task})
}
