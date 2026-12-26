package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"dbgold/diff"
	"dbgold/middleware"
	"dbgold/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Metadata reads may run well beyond the synchronous endpoint's deadline. Bound
// both their lifetime and the number of pairs of database sessions in flight.
const schemaJobTimeout = 30 * time.Minute

type schemaJobBuilder func(context.Context, uint, *store.Connection, *store.Connection, schemaCompareRequest, time.Duration, func(string, int, int)) (*schemaCompareResponse, error)

type schemaJobManager struct {
	analysisModule
	build   schemaJobBuilder
	timeout time.Duration
	slots   chan struct{}
	active  sync.Map // job ID -> *schemaRun
}

type schemaRun struct {
	// Cancel and publish are mutually exclusive. After committing the report,
	// install the single-use plan before any reader checks its availability.
	mu       sync.Mutex
	finished bool
	cancel   context.CancelFunc
}

func RegisterSchemaCompareJobs(r *gin.RouterGroup) {
	m := &schemaJobManager{build: buildSchemaComparison, timeout: schemaJobTimeout, slots: make(chan struct{}, 4)}
	m.register(r)
}

func (m *schemaJobManager) register(r *gin.RouterGroup) {
	jobs := r.Group("/schema/compare/jobs")
	m.kind = store.SchemaCompareKind
	jobs.GET("", m.list)
	jobs.POST("", m.start)
	jobs.GET("/:jobID", m.detail)
	jobs.GET("/:jobID/tables/:index", schemaJobPart("table:", "index"))
	jobs.GET("/:jobID/changes/:changeID", schemaJobPart("change:", "changeID"))
	jobs.POST("/:jobID/cancel", m.cancel)
	jobs.POST("/:jobID/recheck", m.recheck)
}

func (m *schemaJobManager) start(c *gin.Context) {
	var req schemaCompareRequest
	if decodeSchemaCompare(c, &req) {
		m.submit(c, req, nil)
	}
}

func (m *schemaJobManager) recheck(c *gin.Context) {
	parent := m.owned(c)
	if parent == nil {
		return
	}
	if parent.Status == "running" {
		c.JSON(http.StatusConflict, gin.H{"error": "请等待当前任务结束"})
		return
	}
	var req schemaCompareRequest
	if err := json.Unmarshal([]byte(parent.ConfigJSON), &req); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "无法读取原比对配置，请新建任务"})
		return
	}
	m.submit(c, req, parent)
}

func (m *schemaJobManager) submit(c *gin.Context, req schemaCompareRequest, parent *store.AnalysisJob) {
	if err := validateSchemaCompareRequest(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	missingStatus := http.StatusNotFound
	if parent != nil {
		// The historical job is still accessible. A deleted connection
		// prevents a recheck, but must not clear the open report.
		missingStatus = http.StatusConflict
	}
	savedSrc, savedDst, ok := schemaCompareConnections(c, req, missingStatus)
	if !ok {
		return
	}
	if !diff.SupportsPair(savedSrc.DBType, savedDst.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "暂不支持该数据库结构比对组合"})
		return
	}
	src, dst, ok := selectedSchemaCompareConnections(c, savedSrc, savedDst, req)
	if !ok {
		return
	}
	if src.ID == dst.ID && src.Database == dst.Database && req.Source.Namespace == req.Target.Namespace {
		c.JSON(http.StatusBadRequest, gin.H{"error": errSchemaSameScope.Error()})
		return
	}
	config, err := json.Marshal(req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "结构比对配置无效"})
		return
	}
	job := store.AnalysisJob{
		Kind: store.SchemaCompareKind, JobID: uuid.NewString(), OwnerID: middleware.GetCurrentUserID(c),
		SourceName: src.Name, TargetName: dst.Name, SourceType: src.DBType, TargetType: dst.DBType,
		Endpoints: analysisEndpoints(src, dst), ConfigJSON: string(config), Status: "running", Stage: "等待比对",
	}
	if parent != nil {
		if parent.Endpoints != job.Endpoints {
			c.JSON(http.StatusConflict, gin.H{"error": "连接端点或登录账号已变更，请新建任务并确认范围"})
			return
		}
		job.ParentID = parent.JobID
	}
	if err := store.CreateAnalysisJob(&job); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存结构比对任务失败"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
	run := &schemaRun{cancel: cancel}
	m.active.Store(job.JobID, run)
	go m.run(withSchemaTrace(ctx, job.JobID), run, job, req, src, dst, schemaConnectionDigest(savedSrc), schemaConnectionDigest(savedDst))
	c.JSON(http.StatusAccepted, gin.H{"job_id": job.JobID})
}

func (m *schemaJobManager) cancel(c *gin.Context) {
	job := m.owned(c)
	if job == nil {
		return
	}
	if entry, ok := m.active.Load(job.JobID); ok && job.Status == "running" {
		run := entry.(*schemaRun)
		run.mu.Lock()
		defer run.mu.Unlock()
		if !run.finished {
			run.cancel()
			c.JSON(http.StatusOK, gin.H{"message": "正在取消任务"})
			return
		}
	}
	c.JSON(http.StatusConflict, gin.H{"error": "比对任务已结束"})
}

func (m *schemaJobManager) run(ctx context.Context, run *schemaRun, job store.AnalysisJob, req schemaCompareRequest, src, dst *store.Connection, srcConfig, dstConfig string) {
	defer m.active.Delete(job.JobID)
	defer run.cancel()
	var err error
	defer func() {
		if recover() != nil {
			err = errors.New("结构比对任务异常终止")
			slog.Error("schema comparison worker panic", "job_id", job.JobID)
		}
		if err != nil {
			run.mu.Lock()
			run.finished = true
			run.mu.Unlock()
			finishFailedSchemaJob(ctx, job.JobID, err, src, dst)
		}
	}()

	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		err = ctx.Err()
		return
	}
	notify, stop := schemaJobProgress(ctx, job.JobID)
	defer stop()
	notify("准备连接", 0, 0)
	var result *schemaCompareResponse
	result, err = m.build(ctx, job.OwnerID, src, dst, req, m.timeout, notify)
	if err != nil {
		return
	}
	result.sourceConfig, result.targetConfig = srcConfig, dstConfig
	notify("保存比对结果", 0, 0)
	preparing := time.Now()
	var details []store.SchemaComparisonDetail
	details, err = prepareSchemaJobReport(ctx, &job, result)
	if err != nil {
		return
	}
	saving := time.Now()
	run.mu.Lock()
	defer run.mu.Unlock()
	run.finished = true
	if err = ctx.Err(); err != nil {
		return
	}
	if err = store.FinishSchemaComparison(ctx, &job, details); err != nil {
		slog.Error("schema comparison report could not be saved", "job_id", job.JobID)
		err = errors.New("结构比对报告保存失败")
		return
	}
	schemaComparePlans.save(result.schemaComparePlan, time.Now())
	slog.InfoContext(ctx, "schema comparison report saved", "trace_id", job.JobID,
		"encode_elapsed", saving.Sub(preparing), "save_elapsed", time.Since(saving),
		"directory_bytes", len(job.ReportJSON), "detail_count", len(details))
}

// Progress must not make a metadata cursor wait on a busy SQLite writer.
func schemaJobProgress(ctx context.Context, id string) (func(string, int, int), func()) {
	type progress struct {
		stage       string
		done, total int
	}
	var latest atomic.Pointer[progress]
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		var last progress
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-tick.C:
				if p := latest.Load(); p != nil && *p != last {
					if store.UpdateRunningAnalysis(id, map[string]any{"stage": p.stage, "done": p.done, "total": p.total}) == nil {
						last = *p
					}
				}
			}
		}
	}()
	notify := func(stage string, done, total int) { latest.Store(&progress{stage, done, total}) }
	return notify, func() {
		close(stop)
		<-stopped
	}
}

func finishFailedSchemaJob(ctx context.Context, id string, err error, src, dst *store.Connection) {
	status, message := "failed", schemaCompareErrorText(err, src, dst)
	switch ctx.Err() {
	case context.Canceled:
		status, message = "cancelled", "任务已取消"
	case context.DeadlineExceeded:
		if !errors.Is(err, context.DeadlineExceeded) || err == context.DeadlineExceeded {
			message = "结构比对任务超时"
		}
	}
	fields := map[string]any{"status": status, "stage": "已结束", "summary": message, "outcome": "incomplete", "finished_at": time.Now()}
	for attempt := 0; attempt < 4; attempt++ {
		if store.UpdateRunningAnalysis(id, fields) == nil {
			return
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	slog.Error("schema comparison terminal status could not be saved", "job_id", id, "status", status)
}

func (m *schemaJobManager) detail(c *gin.Context) {
	job := m.owned(c)
	if job == nil {
		return
	}
	c.Header("Cache-Control", "no-store")
	response := struct {
		*store.AnalysisJob
		Config json.RawMessage  `json:"config"`
		Report *schemaJobReport `json:"report,omitempty"`
	}{AnalysisJob: job, Config: json.RawMessage(job.ConfigJSON)}
	if job.Status == "done" {
		var report schemaJobReport
		if err := json.Unmarshal([]byte(job.ReportJSON), &report); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "无法读取结构比对报告"})
			return
		}
		// The SQL commit can become visible just before the worker populates
		// the cache. Avoid reporting an expired preview in that window.
		if entry, ok := m.active.Load(job.JobID); ok {
			run := entry.(*schemaRun)
			run.mu.Lock()
			run.mu.Unlock()
		}
		owner := middleware.GetCurrentUserID(c)
		report.CanApply = owner == job.OwnerID && schemaComparePlans.get(report.PlanID, owner, time.Now(), false) != nil
		if !report.CanApply {
			report.PlanID = ""
		}
		response.Report = &report
	}
	c.JSON(http.StatusOK, response)
}

func schemaJobPart(prefix, param string) gin.HandlerFunc {
	return func(c *gin.Context) {
		part, err := store.SchemaComparisonDetailData(c.Param("jobID"), prefix+c.Param(param), middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "比对详情不存在或无权访问"})
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "application/json; charset=utf-8", part)
	}
}

type schemaJobReport struct {
	PlanID    string           `json:"plan_id"`
	ExpiresAt time.Time        `json:"expires_at"`
	CanApply  bool             `json:"can_apply"`
	Tables    []schemaJobTable `json:"tables"`
	Changes   []diff.Change    `json:"changes"`
}

type schemaJobTable struct {
	diff.TableComparison
	TableIndex  int      `json:"table_index"`
	SearchNames []string `json:"search_names"`
}

func prepareSchemaJobReport(ctx context.Context, job *store.AnalysisJob, result *schemaCompareResponse) ([]store.SchemaComparisonDetail, error) {
	report := schemaJobReport{PlanID: result.ID, Tables: make([]schemaJobTable, len(result.Tables)), Changes: make([]diff.Change, len(result.Changes))}
	rows := make([]store.SchemaComparisonDetail, 0, len(result.Tables)+len(result.Changes))
	add := func(key string, part any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(part)
		if err != nil {
			return errors.New("结构比对详情序列化失败")
		}
		rows = append(rows, store.SchemaComparisonDetail{JobID: job.JobID, Key: key, Data: data})
		return nil
	}
	for i, table := range result.Tables {
		if err := add(fmt.Sprintf("table:%d", i), table); err != nil {
			return nil, err
		}
		names := schemaSearchNames(table)
		table.Columns = []diff.ComparisonRow[diff.ColumnView]{}
		table.Keys = []diff.ComparisonRow[diff.KeyView]{}
		table.Properties = []diff.ComparisonRow[string]{}
		report.Tables[i] = schemaJobTable{table, i, names}
	}
	for i, change := range result.Changes {
		if err := add("change:"+change.ID, change); err != nil {
			return nil, err
		}
		change.Source, change.Expected, change.Target = nil, nil, nil
		report.Changes[i] = change
	}
	result.ExpiresAt = time.Now().Add(schemaCompareTTL)
	report.ExpiresAt = result.ExpiresAt
	data, err := json.Marshal(report)
	if err != nil {
		return nil, errors.New("结构比对报告序列化失败")
	}
	job.ReportJSON = string(data)
	job.Done, job.Total = len(result.Tables), len(result.Tables)
	job.Outcome = "passed"
	if len(result.Changes) > 0 {
		job.Outcome = "mismatch"
	}
	job.Summary = fmt.Sprintf("已比对 %d 张表，发现 %d 项差异", job.Total, len(result.Changes))
	return rows, nil
}

func schemaSearchNames(t diff.TableComparison) []string {
	names := []string{}
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	for _, col := range t.Columns {
		for _, c := range []*diff.ColumnView{col.Source, col.Expected, col.Target} {
			if c != nil {
				add(c.Name)
			}
		}
	}
	for _, key := range t.Keys {
		for _, k := range []*diff.KeyView{key.Source, key.Expected, key.Target} {
			if k != nil {
				add(k.Name)
			}
		}
	}
	return names
}
