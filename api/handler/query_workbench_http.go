package handler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func CreateQueryWorksheet(c *gin.Context) {
	var req struct {
		ConnectionID uint    `json:"connection_id" binding:"required"`
		TargetToken  *string `json:"target_token"`
		Catalog      string  `json:"catalog"`
		Namespace    string  `json:"namespace"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	conn, ok := ownedQueryConnection(c, req.ConnectionID)
	if !ok {
		return
	}
	// Older clients do not supply the token. A supplied snapshot must still
	// match before opening a driver connection, including fixed services.
	token := queryTargetToken(conn)
	if req.TargetToken != nil && (*req.TargetToken != token || !matchesQueryCatalog(conn, req.Catalog, req.Namespace)) {
		c.JSON(409, gin.H{"code": "target_changed", "error": "查询目标已变更，请重新核对连接、数据库和 Schema"})
		return
	}
	selected, err := queryCatalogConnection(conn, req.Catalog)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	m := queryWorkbench
	if m == nil {
		c.JSON(503, gin.H{"error": "查询工作台未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), queryTimeout)
	defer cancel()
	backend, err := m.open(ctx, selected, req.Namespace)
	if errors.Is(err, errWorksheetSchemaChanged) {
		c.JSON(409, gin.H{"code": "target_changed", "error": err.Error()})
		return
	}
	if err != nil {
		writeQueryGatewayError(c, err)
		return
	}
	catalog, namespace := queryAuditContext(selected, req.Namespace)
	s := &queryWorksheet{
		owner: middleware.GetCurrentUserID(c), connection: *conn, targetToken: &token,
		catalog: catalog, namespace: namespace,
		backend: backend, lastUse: time.Now(), transaction: "idle", requests: make(map[string]struct{}),
	}
	id := uuid.NewString()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		backend.close()
		c.JSON(503, gin.H{"error": "查询工作台正在关闭"})
		return
	}
	m.sessions[id] = s
	m.mu.Unlock()
	c.JSON(201, gin.H{"id": id})
}

func findWorksheet(c *gin.Context) (*queryWorksheet, bool) {
	m := queryWorkbench
	if m != nil {
		m.mu.Lock()
		s := m.sessions[c.Param("sid")]
		m.mu.Unlock()
		if s != nil && s.owner == middleware.GetCurrentUserID(c) {
			return s, true
		}
	}
	c.JSON(404, gin.H{"error": "查询会话不存在或已过期"})
	return nil, false
}

func DeleteQueryWorksheet(c *gin.Context) {
	s, ok := findWorksheet(c)
	if !ok {
		return
	}
	m := queryWorkbench
	m.mu.Lock()
	if _, ok = m.sessions[c.Param("sid")]; ok {
		delete(m.sessions, c.Param("sid"))
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
	}
	m.mu.Unlock()
	if ok {
		s.dispose()
	}
	c.Status(204)
}

type worksheetRequest struct {
	SQL              string `json:"sql" binding:"required"`
	Mode             string `json:"mode" binding:"required"`
	Cursor           int    `json:"cursor"`
	RequestID        string `json:"request_id" binding:"required"`
	Confirmed        bool   `json:"confirmed"`
	ConfirmationText string `json:"confirmation_text"`
}

func validWorksheetRequestID(id string) bool {
	return len(id) <= 128 && strings.TrimSpace(id) != ""
}

func (s *queryWorksheet) matchesConnection(latest *store.Connection) bool {
	return store.SameConnectionExecution(latest, &s.connection) &&
		latest.Name == s.connection.Name && latest.Env == s.connection.Env
}

// GetWorksheetRequest recovers a lost submission receipt. It never submits
// SQL or renews the session. A miss means only that the request has not yet
// been accepted; a later submission must still use the original request ID.
func GetWorksheetRequest(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	s, ok := findWorksheet(c)
	if !ok {
		return
	}
	id := c.Query("request_id")
	if !validWorksheetRequestID(id) {
		c.JSON(400, gin.H{"error": "无效的执行请求标识"})
		return
	}
	s.mu.Lock()
	e := s.current
	_, accepted := s.requests[id]
	closed := s.closed || s.expired(time.Now())
	unavailable := s.lost || e != nil && (e.status == "running" || e.status == "unknown")
	s.mu.Unlock()
	switch {
	case closed:
		c.JSON(410, gin.H{"error": "查询会话已关闭或已过期"})
	case e != nil && e.requestID == id:
		c.JSON(200, gin.H{"state": "accepted", "execution_id": e.id})
	case accepted:
		c.JSON(200, gin.H{"state": "replaced"})
	case unavailable:
		c.JSON(200, gin.H{"state": "unavailable"})
	default:
		latest, err := store.GetConnectionOwned(s.connection.ID, s.owner, middleware.IsAdmin(c))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(404, gin.H{"error": "连接不存在或无权使用"})
			return
		}
		if err != nil {
			c.JSON(500, gin.H{"error": "暂时无法核实连接配置，请再次检查"})
			return
		}
		if !s.matchesConnection(latest) {
			c.JSON(200, gin.H{"state": "unavailable"})
			return
		}
		c.JSON(200, gin.H{"state": "not_found"})
	}
}

func confirmWorksheet(c *gin.Context, s *queryWorksheet, batches []queryBatch, req worksheetRequest) bool {
	risk, kind := "readonly", ""
	for _, b := range batches {
		if b.RiskLevel == "dangerous" {
			risk, kind = b.RiskLevel, b.StatementType
			break
		}
		if b.RiskLevel == "write" {
			risk, kind = b.RiskLevel, b.StatementType
		}
	}
	if risk == "readonly" {
		return true
	}
	mode := "click"
	if risk == "dangerous" && isProductionEnvironment(s.connection.Env) {
		mode = "type_connection_name"
	}
	if req.Confirmed && (mode != "type_connection_name" || req.ConfirmationText == s.connection.Name) {
		return true
	}
	preview := req.SQL
	if req.Mode == "current" {
		preview = batches[0].text
	}
	c.JSON(409, gin.H{
		"error": "该操作需要确认后执行", "code": "confirmation_required", "risk_level": risk,
		"confirmation_mode": mode, "statement_type": kind, "connection_name": s.connection.Name,
		"preview_sql": preview, "first_line": batches[0].line, "end_line": batches[len(batches)-1].endLine,
	})
	return false
}

func StartWorksheetExecution(c *gin.Context) {
	s, ok := findWorksheet(c)
	if !ok {
		return
	}
	m := queryWorkbench
	var req worksheetRequest
	// Escaped JSON can be six times the size of the SQL payload.
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 6*m.maxBytes+8192)
	if err := c.ShouldBindJSON(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			c.JSON(413, gin.H{"error": "SQL 超过脚本大小上限"})
		} else {
			c.JSON(400, gin.H{"error": err.Error()})
		}
		return
	}
	if int64(len(req.SQL)) > m.maxBytes {
		c.JSON(413, gin.H{"error": fmt.Sprintf("SQL 长度超过上限 %d 字节", m.maxBytes)})
		return
	}
	if !validWorksheetRequestID(req.RequestID) {
		c.JSON(400, gin.H{"error": "无效的执行请求标识"})
		return
	}
	// Do not reuse an open session after a connection is reassigned or its
	// credentials or production designation change.
	latest, ok := ownedQueryConnection(c, s.connection.ID)
	if !ok {
		return
	}
	if !s.matchesConnection(latest) {
		c.JSON(409, gin.H{"code": "target_changed", "error": "连接配置已变更，请关闭当前会话后重新连接"})
		return
	}
	batches, err := queryBatches(req.SQL, s.connection.DBType, req.Mode, req.Cursor)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.expired(time.Now()) {
		c.JSON(410, gin.H{"error": "查询会话已关闭"})
		return
	}
	intent := worksheetIntent{sqlHash: sha256.Sum256([]byte(req.SQL)), mode: req.Mode, cursor: req.Cursor}
	if e := s.current; e != nil && e.requestID == req.RequestID {
		if e.intent != intent {
			c.JSON(409, gin.H{"error": "执行请求标识已被另一条 SQL 使用"})
			return
		}
		c.JSON(202, gin.H{"id": e.id})
		return
	}
	if s.lost {
		c.JSON(410, gin.H{"error": "数据库会话已断开，请重新连接"})
		return
	}
	if _, ok = s.requests[req.RequestID]; ok {
		c.JSON(409, gin.H{"error": "此请求已经执行，结果已被替换"})
		return
	}
	if s.current != nil && s.current.status == "running" {
		c.JSON(409, gin.H{"error": "当前标签正在执行 SQL"})
		return
	}
	if !confirmWorksheet(c, s, batches, req) {
		return
	}
	dir, err := os.MkdirTemp(m.dir, "execution-")
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if s.current != nil {
		removeExecutionFiles(s.current.dir)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &worksheetExecution{intent: intent, id: uuid.NewString(), requestID: req.RequestID, dir: dir, status: "running", cancel: cancel, done: make(chan struct{}), steps: []*worksheetStep{}}
	s.current = e
	s.requests[req.RequestID] = struct{}{}
	s.lastUse = time.Now()
	go m.run(ctx, s, e, batches, req.Confirmed, c.ClientIP())
	c.JSON(202, gin.H{"id": e.id})
}

// The caller holds the session lock until it has copied/encoded the response.
// Replacement, expiry and cleanup cannot race a page read.
func lockCurrentExecution(c *gin.Context) (*queryWorksheet, *worksheetExecution, bool) {
	s, ok := findWorksheet(c)
	if !ok {
		return nil, nil, false
	}
	s.mu.Lock()
	e := s.current
	if s.closed || e == nil || e.id != c.Param("eid") {
		s.mu.Unlock()
		c.JSON(404, gin.H{"error": "当前执行结果不存在或已释放"})
		return nil, nil, false
	}
	return s, e, true
}
func GetWorksheetExecution(c *gin.Context) {
	s, e, ok := lockCurrentExecution(c)
	if !ok {
		return
	}
	steps := make([]worksheetStep, len(e.steps))
	for i, step := range e.steps {
		steps[i] = *step
		steps[i].Results = make([]*worksheetResult, len(step.Results))
		for j, original := range step.Results {
			r := *original
			if r.spool != nil {
				r.ReadCount = int(r.spool.received.Load())
				r.RowCount = r.spool.length()
			}
			steps[i].Results[j] = &r
		}
	}
	body := gin.H{
		"id": e.id, "status": e.status, "transaction": s.transaction, "session_lost": s.lost,
		"target_uncertain": s.targetToken == nil, "steps": steps, "expires_at": s.lastUse.Add(worksheetIdle),
	}
	s.mu.Unlock()
	c.Header("Cache-Control", "no-store")
	c.JSON(200, body)
}
func CancelWorksheetExecution(c *gin.Context) {
	s, e, ok := lockCurrentExecution(c)
	if !ok {
		return
	}
	e.cancel()
	s.mu.Unlock()
	c.Status(202)
}
func GetWorksheetPage(c *gin.Context) {
	offset, err1 := strconv.Atoi(c.DefaultQuery("offset", "0"))
	limit, err2 := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if err1 != nil || err2 != nil || offset < 0 || limit < 1 || limit > 1000 {
		c.JSON(400, gin.H{"error": "offset 必须非负，limit 应为 1 到 1000"})
		return
	}
	s, e, ok := lockCurrentExecution(c)
	if !ok {
		return
	}
	for _, step := range e.steps {
		for _, r := range step.Results {
			if r.ID == c.Param("rid") && r.spool != nil {
				rows, count, err := r.spool.page(offset, limit)
				complete := r.Complete
				s.lastUse = time.Now()
				s.mu.Unlock()
				if err != nil {
					c.JSON(500, gin.H{"error": err.Error(), "row_count": count})
					return
				}
				c.Header("Cache-Control", "no-store")
				c.JSON(200, gin.H{"rows": rows, "row_count": count, "complete": complete})
				return
			}
		}
	}
	s.mu.Unlock()
	c.JSON(404, gin.H{"error": "结果集不存在"})
}
