package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"dbgold/datamigrate/repair"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"
)

type analysisWork struct {
	Source, Target *store.Connection
	Config         any
	Run            func(context.Context, func(stage string, done, total int)) (analysisResult, error)
}
type analysisResult struct {
	Report           any
	Outcome, Summary string
}

type analysisModule struct {
	kind    string
	prepare func(json.RawMessage, uint, bool, *store.AnalysisJob) (analysisWork, error)
	excel   func(*store.AnalysisJob) (*excelize.File, error)
}

func RegisterAnalysisRoutes(r *gin.RouterGroup) {
	r.GET("/data-compare/tables", DataCompareTables)
	r.GET("/data-compare/from-migration/:jobID", DataCompareFromMigration)
	for _, module := range []analysisModule{
		{"data-compare", prepareDataCompare, dataCompareExcel},
		{"assessment", prepareAssessment, assessmentExcel},
	} {
		jobs := r.Group("/" + module.kind + "/jobs")
		jobs.GET("", module.list)
		jobs.POST("", module.start)
		jobs.GET("/:jobID", module.detail)
		jobs.POST("/:jobID/cancel", module.cancel)
		jobs.POST("/:jobID/recheck", module.recheck)
		jobs.GET("/:jobID/export", module.export)
		if module.kind == "assessment" {
			jobs.GET("/:jobID/comparison", module.compareAssessment)
			jobs.POST("/:jobID/export", module.exportAssessment)
		}
	}
}

var analysisJobs sync.Map // job id -> context.CancelFunc
var analysisStatuses = map[string]struct{}{"running": {}, "done": {}, "failed": {}, "cancelled": {}, "interrupted": {}}

func (m analysisModule) list(c *gin.Context) {
	f, err := parseJobListFilter(c, analysisStatuses, false)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	page, err := store.QueryAnalysisJobs(m.kind, middleware.GetCurrentUserID(c), middleware.IsAdmin(c), f)
	if err != nil {
		c.JSON(500, gin.H{"error": "读取任务列表失败"})
		return
	}
	c.JSON(200, page)
}

func (m analysisModule) owned(c *gin.Context) *store.AnalysisJob {
	j, err := store.GetAnalysisJob(m.kind, c.Param("jobID"), middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(404, gin.H{"error": "任务不存在或无权访问"})
		return nil
	}
	return j
}
func (m analysisModule) detail(c *gin.Context) {
	j := m.owned(c)
	if j == nil {
		return
	}
	c.Header("Cache-Control", "no-store")
	if m.kind == "assessment" && c.Query("for_migration") == "true" {
		if j.Status != "done" {
			c.JSON(http.StatusConflict, gin.H{"error": "请先完成评估"})
			return
		}
		// Validate the immutable configuration without running the assessment.
		work, err := prepareAssessment(nil, middleware.GetCurrentUserID(c), middleware.IsAdmin(c), j)
		if err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if j.Endpoints != "" && j.Endpoints != analysisEndpoints(work.Source, work.Target) {
			c.JSON(http.StatusConflict, gin.H{"error": "连接端点或登录账号已变更，请重新评估"})
			return
		}
	}
	c.JSON(200, struct {
		*store.AnalysisJob
		Config json.RawMessage `json:"config"`
		Report json.RawMessage `json:"report,omitempty"`
	}{j, json.RawMessage(j.ConfigJSON), json.RawMessage(j.ReportJSON)})
}

func (m analysisModule) start(c *gin.Context) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 8<<20))
	if err != nil || !json.Valid(raw) {
		c.JSON(400, gin.H{"error": "请提交有效的任务配置（最大 8 MiB）"})
		return
	}
	m.submit(c, raw, nil)
}
func (m analysisModule) recheck(c *gin.Context) {
	j := m.owned(c)
	if j == nil {
		return
	}
	if j.Status == "running" {
		c.JSON(409, gin.H{"error": "请等待当前任务结束"})
		return
	}
	m.submit(c, nil, j)
}

func analysisEndpoints(src, dst *store.Connection) string {
	scope := func(c *store.Connection) any {
		return []any{c.ID, connectionFingerprint(c), c.MongoSeeds, c.MongoAuthSource, c.MongoReplicaSet, c.MongoTLS}
	}
	return repair.Hash([]any{scope(src), scope(dst)})
}
func (m analysisModule) submit(c *gin.Context, raw json.RawMessage, parent *store.AnalysisJob) {
	owner := middleware.GetCurrentUserID(c)
	w, err := m.prepare(raw, owner, middleware.IsAdmin(c), parent)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	cfg, err := json.Marshal(w.Config)
	if err != nil {
		c.JSON(500, gin.H{"error": "配置保存失败"})
		return
	}
	j := store.AnalysisJob{Kind: m.kind, JobID: uuid.NewString(), OwnerID: owner,
		SourceName: w.Source.Name, TargetName: w.Target.Name, SourceType: w.Source.DBType, TargetType: w.Target.DBType,
		Endpoints: analysisEndpoints(w.Source, w.Target), ConfigJSON: string(cfg), Status: "running", Stage: "准备连接"}
	if parent != nil {
		if parent.Endpoints != "" && j.Endpoints != parent.Endpoints {
			c.JSON(409, gin.H{"error": "连接端点或登录账号已变更，请新建任务并确认范围"})
			return
		}
		j.ParentID = parent.JobID
	}
	if err = store.CreateAnalysisJob(&j); err != nil {
		c.JSON(500, gin.H{"error": "创建任务失败"})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	analysisJobs.Store(j.JobID, cancel)
	go func() {
		defer analysisJobs.Delete(j.JobID)
		defer cancel()
		runAnalysis(ctx, j.JobID, w)
	}()
	c.JSON(http.StatusAccepted, gin.H{"job_id": j.JobID})
}

func analysisError(err error, w analysisWork) string {
	msg := err.Error()
	for _, c := range []*store.Connection{w.Source, w.Target} {
		if c == nil || c.Password == "" {
			continue
		}
		for _, v := range []string{url.QueryEscape(c.Password), url.PathEscape(c.Password), c.Password} {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	return msg
}

// The work outlives the initiating HTTP request. Save the result and terminal
// state together, so a viewer can never see "done" before its report is ready.
func runAnalysis(ctx context.Context, id string, w analysisWork) {
	var result analysisResult
	var err error
	var last time.Time
	var mu sync.Mutex
	var done, total int
	status := "done"
	defer func() {
		if recover() != nil {
			err = errors.New("分析任务异常终止")
			slog.Error("analysis worker panic", "job_id", id)
		}
		var report []byte
		if result.Report != nil {
			b, e := json.Marshal(result.Report)
			if e != nil {
				err = errors.New("报告序列化失败")
			} else {
				report = b
			}
		}
		if err != nil {
			status, result.Outcome, result.Summary = "failed", "incomplete", analysisError(err, w)
		}
		if ctx.Err() != nil {
			status, result.Outcome, result.Summary = "cancelled", "incomplete", "任务已取消"
		}
		fields := map[string]any{"status": status, "outcome": result.Outcome, "summary": result.Summary, "stage": "已结束",
			"done": done, "total": total, "report_json": string(report), "finished_at": time.Now()}
		for attempt := 0; attempt < 4; attempt++ {
			if e := store.UpdateRunningAnalysis(id, fields); e == nil {
				return
			}
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
		}
		slog.Error("analysis report could not be saved", "job_id", id)
		_ = store.UpdateRunningAnalysis(id, map[string]any{"status": "failed", "summary": "报告保存失败", "finished_at": time.Now()})
	}()
	result, err = w.Run(ctx, func(stage string, n, all int) {
		mu.Lock()
		defer mu.Unlock()
		done, total = n, all
		if time.Since(last) < time.Second {
			return
		}
		last = time.Now()
		_ = store.UpdateRunningAnalysis(id, map[string]any{"stage": stage, "done": n, "total": all})
	})
}

func (m analysisModule) cancel(c *gin.Context) {
	j := m.owned(c)
	if j == nil {
		return
	}
	cancel, ok := analysisJobs.Load(j.JobID)
	if !ok || j.Status != "running" {
		c.JSON(409, gin.H{"error": "任务已结束"})
		return
	}
	cancel.(context.CancelFunc)()
	c.JSON(200, gin.H{"message": "正在取消任务"})
}

func (m analysisModule) export(c *gin.Context) {
	j := m.owned(c)
	if j == nil {
		return
	}
	if j.Status == "running" || j.ReportJSON == "" {
		c.JSON(409, gin.H{"error": "尚无可导出报告"})
		return
	}
	file, err := m.excel(j)
	sendAnalysisExcel(c, m.kind+"-"+j.JobID, file, err)
}

func sendAnalysisExcel(c *gin.Context, filename string, file *excelize.File, err error) {
	if err != nil {
		c.JSON(500, gin.H{"error": "报告生成失败"})
		return
	}
	defer file.Close()
	buf, err := file.WriteToBuffer()
	if err != nil {
		c.JSON(500, gin.H{"error": "导出文件失败"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", "attachment; filename="+filename+".xlsx")
	c.Data(200, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", buf.Bytes())
}
