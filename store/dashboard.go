package store

import (
	"math"
	"slices"
	"sort"
	"time"

	"gorm.io/gorm"
)

// Only this display-safe projection may reach the monitoring screen. In
// particular, batch connection names may contain hosts or user names.
type DashboardTask struct {
	JobID            string    `json:"job_id"`
	Kind             string    `json:"kind"`
	SourceType       string    `json:"source_type"`
	TargetType       string    `json:"target_type"`
	Status           string    `json:"status"`
	Stage            string    `json:"stage"`
	Outcome          string    `json:"outcome,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	BatchID          string    `json:"batch_id,omitempty"`
	Done             int       `json:"done"`
	Total            int       `json:"total"`
	CurrentTable     string    `json:"current_table,omitempty"`
	Rows             *int64    `json:"rows"`
	Bytes            *int64    `json:"bytes"`
	TotalRows        int64     `json:"total_rows"`
	LagSeconds       *int64    `json:"lag_seconds"`
	RowsPerSec       *float64  `json:"rows_per_sec"`
	BytesPerSec      *float64  `json:"bytes_per_sec"`
	RemainingSeconds *int64    `json:"remaining_seconds"`
}
type DashboardBatch struct {
	BatchID string `json:"batch_id"`
	Total   int    `json:"total"`
	Done    int    `json:"done"`
	Failed  int    `json:"failed"`
	Status  string `json:"status"`
	JobID   string `json:"job_id"`
}
type DashboardCopy struct {
	CopyID     string `json:"copy_id"`
	JobID      string `json:"job_id"`
	Kind       string `json:"kind"`
	Table      string `gorm:"column:table_name" json:"table"`
	DurationMS int64  `json:"duration_ms"`
	Rows       *int64 `gorm:"column:row_count" json:"rows"`
	Bytes      *int64 `gorm:"column:byte_count" json:"bytes"`
}
type Dashboard struct {
	Global        bool             `json:"global"`
	At            time.Time        `json:"at"`
	Today         int64            `json:"today"`
	TodayStatuses map[string]int64 `json:"today_statuses"`
	Targets       map[string]int64 `json:"targets"`
	Active        []DashboardTask  `json:"active"`
	Attention     []DashboardTask  `json:"attention"`
	Batches       []DashboardBatch `json:"batches"`
	Slow          []DashboardCopy  `json:"slow"`
	Largest       []DashboardCopy  `json:"largest"`
	MostRows      []DashboardCopy  `json:"most_rows"`
	Rows          int64            `json:"rows"`
	Bytes         int64            `json:"bytes"`
	HasMetrics    bool             `json:"has_metrics"`
}

type dashboardSource struct {
	model             any
	columns           string
	active, attention []string
	attentionOutcomes []string
}

var dashboardSources = []dashboardSource{
	{&DataMigrationJob{}, "'data' AS kind,src_db_type AS source_type,dst_db_type AS target_type,batch_id,outcome", []string{"running"}, []string{"failed"}, []string{DataMigrationOutcomeWarning}},
	{&IncrementalMigrationJob{}, "'incremental' AS kind,src_db_type AS source_type,dst_db_type AS target_type,phase AS stage,CASE WHEN caught_up THEN 0 WHEN last_event_at IS NOT NULL THEN lag_seconds END AS lag_seconds", incrementalStatusGroups["active"], incrementalStatusGroups["attention"], nil},
	{&AnalysisJob{}, "kind,source_type,target_type,stage,done,total,outcome", []string{"running"}, []string{"failed", "interrupted"}, []string{"blocked", "warning", "mismatch", "incomplete"}},
}

func (s dashboardSource) group(status, outcome string) string {
	switch {
	case slices.Contains(s.active, status):
		return "running"
	case slices.Contains(s.attention, status) || status == "done" && slices.Contains(s.attentionOutcomes, outcome):
		return "attention"
	case status == "aborted" || status == "cancelled":
		return "cancelled"
	default:
		return "completed"
	}
}
func (d *Dashboard) tasks(owner uint, admin bool, since time.Time) error {
	for _, s := range dashboardSources {
		scope := func() *gorm.DB { return metricScope(DB.Model(s.model), owner, admin) }
		target := "dst_db_type"
		outcome := "''"
		if _, ok := s.model.(*AnalysisJob); ok {
			target = "target_type"
		}
		if len(s.attentionOutcomes) > 0 {
			outcome = "outcome"
		}
		var groups []struct {
			Status, Outcome, Product string
			N                        int64
		}
		if err := scope().Where("created_at >= ?", since).Select("status," + outcome + " AS outcome," + target + " AS product, count(*) AS n").Group("status,2,3").Scan(&groups).Error; err != nil {
			return err
		}
		for _, g := range groups {
			d.Today += g.N
			d.TodayStatuses[s.group(g.Status, g.Outcome)] += g.N
			if g.Product != "" {
				d.Targets[g.Product] += g.N
			}
		}
		cols := "job_id,status,created_at," + s.columns
		var running, attention []DashboardTask
		if err := scope().Select(cols).Where("status IN ?", s.active).Scan(&running).Error; err != nil {
			return err
		}
		d.Active = append(d.Active, running...)
		q := scope().Select(cols).Where("status IN ?", s.attention)
		if len(s.attentionOutcomes) > 0 {
			q = scope().Select(cols).Where("(status IN ? OR (status = 'done' AND outcome IN ?))", s.attention, s.attentionOutcomes)
		}
		if err := q.Order("created_at desc").Limit(10).Scan(&attention).Error; err != nil {
			return err
		}
		d.Attention = append(d.Attention, attention...)
	}
	for _, tasks := range [][]DashboardTask{d.Active, d.Attention} {
		sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })
	}
	if len(d.Attention) > 10 {
		d.Attention = d.Attention[:10]
	}
	return nil
}

func (d *Dashboard) batches(owner uint, admin bool) error {
	// A batch is a container, not another migration. Completed batches may have
	// failed children, and a cancelled batch need not have started every child.
	b := metricScope(DB.Model(&BatchMigration{}), owner, admin).Select("batch_id,total,status,created_at").Order("created_at desc").Limit(10)
	children := metricScope(DB.Model(&DataMigrationJob{}), owner, admin).Select("job_id,batch_id,status,created_at").Where("batch_id <> ''")
	q := DB.Table("(?) AS b", b).Joins("LEFT JOIN (?) AS j ON j.batch_id = b.batch_id", children)
	return q.Select(`b.batch_id,b.total,b.status,
   sum(CASE WHEN j.status IN ('done','failed','cancelled') THEN 1 ELSE 0 END) AS done,
   sum(CASE WHEN j.status = 'failed' THEN 1 ELSE 0 END) AS failed,
   coalesce(max(CASE WHEN j.status = 'running' THEN j.job_id END),max(j.job_id),'') AS job_id`).
		Group("b.batch_id").Order("b.created_at desc").Scan(&d.Batches).Error
}

func LoadDashboard(owner uint, admin bool, now time.Time) (Dashboard, error) {
	d := Dashboard{Global: admin, At: now, TodayStatuses: map[string]int64{}, Targets: map[string]int64{}, Active: []DashboardTask{}, Attention: []DashboardTask{}, Batches: []DashboardBatch{}}
	since := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if err := d.tasks(owner, admin, since); err != nil {
		return d, err
	}
	if err := d.batches(owner, admin); err != nil {
		return d, err
	}
	if err := d.metrics(owner, admin, now); err != nil {
		return d, err
	}
	return d, nil
}

func (d *Dashboard) metrics(owner uint, admin bool, now time.Time) error {
	totals := func() *gorm.DB { return metricScope(DB.Model(&MetricTotal{}), owner, admin) }
	var global struct{ N, RowCount, ByteCount int64 }
	if err := totals().Select("count(*) AS n,coalesce(sum(row_count),0) AS row_count,coalesce(sum(byte_count),0) AS byte_count").Scan(&global).Error; err != nil {
		return err
	}
	d.HasMetrics = global.N > 0
	d.Rows, d.Bytes = global.RowCount, global.ByteCount
	// Rank all visible copies independently. Legacy rows with unknown counts
	// are eligible only for the duration list, while known zeroes rank normally.
	for _, rank := range []struct {
		column string
		result *[]DashboardCopy
	}{
		{"duration_ms", &d.Slow},
		{"byte_count", &d.Largest},
		{"row_count", &d.MostRows},
	} {
		// Filter by age so SQLite walks the ranking index rather than sorting
		// the entire retention window. Each index already ends in rowid.
		q := metricScope(DB.Model(&MetricCopy{}), owner, admin).
			Where("(? - updated_unix) BETWEEN 0 AND ?", now.Unix(), int64(copyRetention/time.Second)).
			Where(rank.column + " IS NOT NULL").Order(rank.column + " DESC, rowid DESC").Limit(10)
		if err := q.Find(rank.result).Error; err != nil {
			return err
		}
	}
	if len(d.Active) == 0 {
		return nil
	}
	ids := make([]string, 0, len(d.Active))
	for _, j := range d.Active {
		if j.Kind == "data" || j.Kind == "incremental" {
			ids = append(ids, j.JobID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var metrics []MetricTotal
	if err := totals().Omit("SlowJSON").Where("job_id IN ?", ids).Find(&metrics).Error; err != nil {
		return err
	}
	byJob := map[string]MetricTotal{}
	for _, s := range metrics {
		byJob[s.JobID] = s
	}
	var recent []MetricSample
	if err := metricScope(DB.Model(&MetricSample{}), owner, admin).Where("seconds = 5 AND bucket >= ? AND job_id IN ?", now.Unix()-65, ids).Order("bucket desc").Find(&recent).Error; err != nil {
		return err
	}
	byTime := map[string][]MetricSample{}
	for _, s := range recent {
		byTime[s.JobID] = append(byTime[s.JobID], s)
	}
	for i := range d.Active {
		t := &d.Active[i]
		s, ok := byJob[t.JobID]
		if !ok {
			continue
		}
		t.Rows, t.Bytes = &s.RowCount, &s.ByteCount
		bins := byTime[t.JobID]
		if len(bins) == 0 || s.UpdatedUnix < now.Unix()-12 {
			continue
		}
		t.Stage, t.CurrentTable, t.Done, t.Total, t.TotalRows = s.Stage, s.CurrentTable, s.Done, s.Total, s.TotalRows
		t.RowsPerSec = new(float64(bins[0].RowDelta) / 5)
		t.BytesPerSec = new(float64(bins[0].ByteDelta) / 5)
		if s.Stage == "data" && s.TotalRows > s.RowCount {
			var n, rows int64
			for _, p := range bins {
				if n >= 12 || bins[0].Bucket-p.Bucket != n*5 {
					break
				}
				n++
				rows += p.RowDelta
			}
			if n >= 2 && rows > 0 {
				t.RemainingSeconds = new(int64(math.Ceil(float64(s.TotalRows-s.RowCount) * float64(n*5) / float64(rows))))
			}
		}
	}
	return nil
}
