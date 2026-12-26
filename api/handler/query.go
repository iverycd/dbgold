package handler

import (
	"context"
	"database/sql"
	"dbgold/middleware"
	"dbgold/store"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var queryTimeout = 30 * time.Second
var queryMaxRows = 1000

func SetQueryConfig(timeoutSeconds, maxRows int) {
	if timeoutSeconds > 0 {
		queryTimeout = time.Duration(timeoutSeconds) * time.Second
	}
	if maxRows > 0 {
		queryMaxRows = maxRows
	}
}

type executeQueryRequest struct {
	ConnectionID     uint   `json:"connection_id" binding:"required"`
	Namespace        string `json:"namespace"`
	SQL              string `json:"sql" binding:"required"`
	Confirmed        bool   `json:"confirmed"`
	ConfirmationText string `json:"confirmation_text"`
}

type queryResultColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func ownedQueryConnection(c *gin.Context, id uint) (*store.Connection, bool) {
	conn, err := store.GetConnectionOwned(id, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// The worksheet itself can still be open and must remain closable.
		c.JSON(http.StatusNotFound, gin.H{"code": "target_unavailable", "error": "连接不存在或无权使用"})
		return nil, false
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "暂时无法读取连接配置，请稍后重试"})
		return nil, false
	}
	if _, supported := queryEngineCapabilities(conn.DBType); !supported {
		c.JSON(http.StatusBadRequest, gin.H{"code": "target_unavailable", "error": fmt.Sprintf("查询中心暂不支持 %s", conn.DBType)})
		return nil, false
	}
	return conn, true
}

func queryConnectionFromParam(c *gin.Context) (*store.Connection, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return nil, false
	}
	return ownedQueryConnection(c, uint(id))
}

func ExecuteQuery(c *gin.Context) {
	var req executeQueryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	conn, ok := ownedQueryConnection(c, req.ConnectionID)
	if !ok {
		return
	}
	analysis, err := analyzeQuerySQL(req.SQL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	confirmationMode := ""
	if analysis.RiskLevel == "write" {
		confirmationMode = "click"
	}
	if analysis.RiskLevel == "dangerous" {
		confirmationMode = "click"
		if isProductionEnvironment(conn.Env) {
			confirmationMode = "type_connection_name"
		}
	}
	if confirmationMode != "" && (!req.Confirmed || (confirmationMode == "type_connection_name" && req.ConfirmationText != conn.Name)) {
		c.JSON(http.StatusConflict, gin.H{
			"error":             "该语句需要确认后执行",
			"code":              "confirmation_required",
			"risk_level":        analysis.RiskLevel,
			"confirmation_mode": confirmationMode,
			"statement_type":    analysis.StatementType,
			"connection_name":   conn.Name,
		})
		return
	}

	started := time.Now()
	token := queryTargetToken(conn)
	catalog, namespace := queryAuditContext(conn, req.Namespace)
	audit := &store.QueryAudit{
		OwnerID: middleware.GetCurrentUserID(c), ConnectionID: conn.ID, ConnectionName: conn.Name,
		DBType: conn.DBType, TargetToken: &token, Catalog: catalog, Namespace: namespace, SQLText: req.SQL,
		StatementType: analysis.StatementType, RiskLevel: analysis.RiskLevel,
		Confirmed: req.Confirmed, Status: "failed", ClientIP: c.ClientIP(), CreatedAt: started,
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), queryTimeout)
	defer cancel()
	if conn.DBType == "oscar" {
		executeLegacyOscar(c, ctx, conn, req, analysis, audit, started)
		return
	}
	db, err := openQueryDB(conn)
	if err != nil {
		finishQueryError(c, audit, started, err)
		return
	}
	defer db.Close()
	dbConn, err := db.Conn(ctx)
	if err != nil {
		finishQueryError(c, audit, started, err)
		return
	}
	defer dbConn.Close()
	if err = setQueryNamespace(ctx, dbConn, conn.DBType, req.Namespace); err != nil {
		finishQueryError(c, audit, started, err)
		return
	}

	if analysis.ReturnsRows {
		rows, queryErr := dbConn.QueryContext(ctx, req.SQL)
		if queryErr != nil {
			finishQueryError(c, audit, started, queryErr)
			return
		}
		defer rows.Close()
		columns, values, truncated, scanErr := scanQueryRows(rows, queryMaxRows)
		if scanErr != nil {
			finishQueryError(c, audit, started, scanErr)
			return
		}
		audit.Status, audit.RowCount, audit.Truncated = "success", int64(len(values)), truncated
		audit.DurationMS = time.Since(started).Milliseconds()
		persistQueryAudit(audit)
		c.JSON(http.StatusOK, gin.H{
			"kind": "rows", "columns": columns, "rows": values,
			"row_count": len(values), "truncated": truncated,
			"duration_ms": audit.DurationMS, "audit_id": audit.ID,
		})
		return
	}

	result, execErr := dbConn.ExecContext(ctx, req.SQL)
	if execErr != nil {
		finishQueryError(c, audit, started, execErr)
		return
	}
	affected, _ := result.RowsAffected()
	audit.Status, audit.AffectedRows = "success", affected
	audit.DurationMS = time.Since(started).Milliseconds()
	persistQueryAudit(audit)
	c.JSON(http.StatusOK, gin.H{
		"kind": "command", "affected_rows": affected,
		"duration_ms": audit.DurationMS, "audit_id": audit.ID,
	})
}

func scanQueryRows(rows *sql.Rows, maxRows int) ([]queryResultColumn, [][]any, bool, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, false, err
	}
	columns := make([]queryResultColumn, len(names))
	for i, name := range names {
		columns[i] = queryResultColumn{Name: name, Type: types[i].DatabaseTypeName()}
	}
	result := make([][]any, 0)
	truncated := false
	for rows.Next() {
		values := make([]any, len(names))
		pointers := make([]any, len(names))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err = rows.Scan(pointers...); err != nil {
			return nil, nil, false, err
		}
		if len(result) >= maxRows {
			truncated = true
			break
		}
		for i := range values {
			values[i] = normalizeQueryValue(values[i], types[i].DatabaseTypeName())
		}
		result = append(result, values)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, false, err
	}
	return columns, result, truncated, nil
}

func normalizeQueryValue(value any, databaseType string) any {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case time.Time:
		return v.Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return strconv.FormatFloat(v, 'g', -1, 64)
		}
		return v
	case int64:
		if v > 9007199254740991 || v < -9007199254740991 {
			return strconv.FormatInt(v, 10)
		}
		return v
	case uint64:
		if v > 9007199254740991 {
			return strconv.FormatUint(v, 10)
		}
		return v
	case []byte:
		typ := strings.ToUpper(databaseType)
		binary := strings.Contains(typ, "BLOB") || strings.Contains(typ, "BINARY") || typ == "BYTEA" || !utf8.Valid(v)
		if binary {
			return "base64:" + base64.StdEncoding.EncodeToString(v)
		}
		return string(v)
	default:
		return value
	}
}

func finishQueryError(c *gin.Context, audit *store.QueryAudit, started time.Time, err error) {
	audit.DurationMS = time.Since(started).Milliseconds()
	audit.ErrorText = truncateQueryError(err.Error())
	persistQueryAudit(audit)
	status := http.StatusUnprocessableEntity
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	if errors.Is(err, context.Canceled) {
		status = 499
	}
	c.JSON(status, gin.H{"error": err.Error(), "audit_id": audit.ID})
}

func persistQueryAudit(audit *store.QueryAudit) {
	if err := store.CreateQueryAudit(audit); err != nil {
		slog.Error("failed to persist query audit", "err", err)
	}
}

func truncateQueryError(message string) string {
	const max = 4000
	if len(message) <= max {
		return message
	}
	return message[:max]
}

func writeQueryGatewayError(c *gin.Context, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	c.JSON(status, gin.H{"error": err.Error()})
}

func ListQueryHistory(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if limit < 1 || limit > 100 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be between 1 and 100"})
		return
	}
	connectionID, err := strconv.ParseUint(c.DefaultQuery("connection_id", "0"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid connection_id"})
		return
	}
	beforeID, err := strconv.ParseUint(c.DefaultQuery("before_id", "0"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid before_id"})
		return
	}
	allOwners := c.Query("scope") == "all" && middleware.IsAdmin(c)
	list, err := store.ListQueryAudits(store.QueryAuditFilter{
		OwnerID: middleware.GetCurrentUserID(c), AllOwners: allOwners,
		ConnectionID: uint(connectionID), Status: c.Query("status"),
		BeforeID: beforeID, Limit: limit,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}
