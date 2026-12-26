package handler

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/diff"
	"dbgold/internal/pgschema"
	"dbgold/middleware"
	"dbgold/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	schemaCompareTTL      = 10 * time.Minute
	schemaCompareTimeout  = 90 * time.Second
	schemaApplyTimeout    = 180 * time.Second
	schemaCompareMaxPlans = 128
)

type schemaCompareEndpoint struct {
	ConnectionID uint   `json:"connection_id"`
	Catalog      string `json:"catalog,omitempty"`
	Namespace    string `json:"namespace"`
}

type schemaCompareRequest struct {
	Source       schemaCompareEndpoint `json:"source"`
	Target       schemaCompareEndpoint `json:"target"`
	Tables       []string              `json:"tables,omitempty"`
	PreserveCase bool                  `json:"preserve_case,omitempty"`
	CharInLength bool                  `json:"char_in_length,omitempty"`
	UseNvarchar2 bool                  `json:"use_nvarchar2,omitempty"`
}

type schemaComparePlan struct {
	ID           string        `json:"plan_id"`
	ExpiresAt    time.Time     `json:"expires_at"`
	Changes      []diff.Change `json:"changes"`
	owner        uint
	request      schemaCompareRequest
	sourceConfig string
	targetConfig string
	sourceDigest string
	targetDigest string
	targetScope  string
	targetSchema string
}

// Table definitions are only needed by the viewer, not by the cached DDL plan.
type schemaCompareResponse struct {
	*schemaComparePlan
	Tables []diff.TableComparison `json:"tables"`
}

type schemaComparePlanCache struct {
	mu    sync.Mutex
	plans map[string]*schemaComparePlan
}

var schemaComparePlans = schemaComparePlanCache{plans: make(map[string]*schemaComparePlan)}

func (s *schemaComparePlanCache) save(plan *schemaComparePlan, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest *schemaComparePlan
	for id, current := range s.plans {
		if !now.Before(current.ExpiresAt) {
			delete(s.plans, id)
		} else if oldest == nil || current.ExpiresAt.Before(oldest.ExpiresAt) {
			oldest = current
		}
	}
	if len(s.plans) >= schemaCompareMaxPlans && oldest != nil {
		delete(s.plans, oldest.ID)
	}
	s.plans[plan.ID] = plan
}

func (s *schemaComparePlanCache) get(id string, owner uint, now time.Time, claim bool) *schemaComparePlan {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.plans[id]
	if p == nil || p.owner != owner {
		return nil
	}
	if !now.Before(p.ExpiresAt) {
		delete(s.plans, id)
		return nil
	}
	if claim {
		delete(s.plans, id)
	}
	return p
}

func GetSchemaComparePairs(c *gin.Context) {
	c.JSON(http.StatusOK, diff.SupportedPairs())
}

func decodeSchemaCompare(c *gin.Context, request any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(request); err != nil || dec.Decode(new(any)) != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "结构比对请求格式无效"})
		return false
	}
	return true
}

func validSchemaObjectName(value string) bool {
	return value != "" && !strings.ContainsRune(value, 0)
}

func validateSchemaCompareRequest(req *schemaCompareRequest) error {
	for _, endpoint := range []schemaCompareEndpoint{req.Source, req.Target} {
		if endpoint.ConnectionID == 0 || !validSchemaObjectName(endpoint.Namespace) || strings.ContainsRune(endpoint.Catalog, 0) {
			return errors.New("请选择源库和目标库连接及数据库 / Schema")
		}
	}
	for _, table := range req.Tables {
		if !validSchemaObjectName(table) {
			return errors.New("表名不能为空")
		}
	}
	slices.Sort(req.Tables)
	req.Tables = slices.Compact(req.Tables)
	if len(req.Tables) == 0 {
		req.Tables = nil
	}
	return nil
}

func ownedSchemaCompareConnections(c *gin.Context, req schemaCompareRequest) (*store.Connection, *store.Connection, bool) {
	return schemaCompareConnections(c, req, http.StatusNotFound)
}

func schemaCompareConnections(c *gin.Context, req schemaCompareRequest, missingStatus int) (*store.Connection, *store.Connection, bool) {
	owner, admin := middleware.GetCurrentUserID(c), middleware.IsAdmin(c)
	src, err := store.GetConnectionOwned(req.Source.ConnectionID, owner, admin)
	if err != nil {
		c.JSON(missingStatus, gin.H{"error": "源库连接不存在或无权访问"})
		return nil, nil, false
	}
	dst, err := store.GetConnectionOwned(req.Target.ConnectionID, owner, admin)
	if err != nil {
		c.JSON(missingStatus, gin.H{"error": "目标库连接不存在或无权访问"})
		return nil, nil, false
	}
	return src, dst, true
}

func schemaCompareNamespaceAllowed(product, namespace string) bool {
	lower := strings.ToLower(namespace)
	switch product {
	case "mysql":
		return !slices.Contains([]string{"mysql", "information_schema", "performance_schema", "sys"}, lower)
	case "dameng":
		return !slices.Contains([]string{"sys", "sysauditor", "syssso"}, lower)
	default:
		return !pgschema.IsHidden(namespace) && !strings.HasPrefix(lower, "pg_") && lower != "information_schema"
	}
}

// Keep the same exclusions for picker results and manually entered names.
func selectableStructureNamespace(product, namespace string) bool {
	if !validSchemaObjectName(namespace) || !schemaCompareNamespaceAllowed(product, namespace) {
		return false
	}
	switch product {
	case "dameng":
		return !slices.Contains([]string{"sysdba", "sysdbo", "ctisys", "sysusers"}, strings.ToLower(namespace))
	case "mysql":
		return true
	default:
		return source.IsPGFamily(product) && !pgschema.IsSystem(namespace)
	}
}

// The stored connection is kept intact for the preview's configuration checks.
func resolveSchemaCompareEndpoint(conn *store.Connection, ep schemaCompareEndpoint) (*store.Connection, error) {
	if !selectableStructureNamespace(conn.DBType, ep.Namespace) {
		return nil, fmt.Errorf("请选择业务数据库 / Schema，无法使用「%s」", ep.Namespace)
	}
	switch conn.DBType {
	case "mysql":
		if ep.Catalog != "" && ep.Catalog != ep.Namespace {
			return nil, errors.New("数据库与选择的范围不一致")
		}
		// Older requests placed the selected MySQL database in namespace only.
		ep.Catalog = ep.Namespace
	case "dameng":
		if ep.Catalog != "" && ep.Catalog != conn.Database {
			return nil, errors.New("达梦实例由连接确定，请选择 Schema")
		}
	}
	return queryCatalogConnection(conn, ep.Catalog)
}

func selectedSchemaCompareConnections(c *gin.Context, savedSrc, savedDst *store.Connection, req schemaCompareRequest) (*store.Connection, *store.Connection, bool) {
	src, err := resolveSchemaCompareEndpoint(savedSrc, req.Source)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "源库：" + err.Error()})
		return nil, nil, false
	}
	dst, err := resolveSchemaCompareEndpoint(savedDst, req.Target)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标库：" + err.Error()})
		return nil, nil, false
	}
	return src, dst, true
}

// Validate an exact name without requiring permission to list every database.
// In particular, a missing schema must not look like an empty target.
func checkSchemaCompareAccess(ctx context.Context, db *sql.DB, conn *store.Connection, namespace string) error {
	var name string
	var err error
	switch conn.DBType {
	case "mysql":
		err = db.QueryRowContext(ctx, `SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE BINARY SCHEMA_NAME=BINARY ?`, namespace).Scan(&name)
	case "dameng":
		err = db.QueryRowContext(ctx, `SELECT NAME FROM SYS.SYSOBJECTS WHERE TYPE$='SCH' AND NAME=?`, namespace).Scan(&name)
	default:
		var database string
		err = db.QueryRowContext(ctx, `SELECT current_database(), n.nspname
			FROM pg_database d, pg_namespace n
			WHERE d.datname=current_database() AND NOT d.datistemplate AND d.datallowconn
			  AND has_database_privilege(current_user, d.datname, 'CONNECT')
			  AND n.nspname=$1 AND has_schema_privilege(n.oid, 'USAGE')`, namespace).Scan(&database, &name)
		if err == nil && conn.Database != "" && database != conn.Database {
			return fmt.Errorf("实际连接的数据库「%s」与选择的数据库「%s」不一致", database, conn.Database)
		}
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && name != namespace) {
		return errors.New("所选数据库或 Schema 不存在或无权访问")
	}
	return err
}

type schemaCatalogTimeout struct {
	message string
	cause   error
}

func (e *schemaCatalogTimeout) Error() string { return e.message }
func (e *schemaCatalogTimeout) Unwrap() error { return e.cause }

func schemaCatalogReadError(role, product, namespace string, limit time.Duration, err error) error {
	stage, ok := errors.AsType[*diff.CatalogStageError](err)
	if !ok || !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("读取%s结构: %w", role, err)
	}
	if product == "mysql" {
		product = "MySQL"
	}
	return &schemaCatalogTimeout{
		message: fmt.Sprintf("%s %s「%s」在「%s」阶段超时。本次请求的总时限为 %d 秒。", role, product, namespace, stage.Stage, int(limit.Seconds())),
		cause:   err,
	}
}

type schemaTraceKey struct{}

func withSchemaTrace(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, schemaTraceKey{}, id)
}

func readSchemaCompareCatalogs(ctx context.Context, src, dst *sql.DB, srcConn, dstConn *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (diff.Catalog, diff.Catalog, error) {
	trace, _ := ctx.Value(schemaTraceKey{}).(string)
	endpoint := func(role string, db *sql.DB, conn *store.Connection, namespace string) diff.CatalogEndpoint {
		return diff.CatalogEndpoint{
			DB: db, Product: conn.DBType, Namespace: namespace,
			Check: func(ctx context.Context) error {
				if progress != nil {
					progress(role+" · 确认访问范围", 0, 0)
				}
				// PG also needs to verify the effective database and USAGE.
				if source.IsPGFamily(conn.DBType) {
					if err := checkSchemaCompareAccess(ctx, db, conn, namespace); err != nil {
						return fmt.Errorf("无法访问%s「%s / %s」: %w", role, conn.Database, namespace, err)
					}
				}
				return nil
			},
			Observe: func(event diff.CatalogEvent) {
				if !event.Done {
					if progress != nil {
						progress(role+" · "+event.Stage, 0, 0)
					}
					return
				}
				var remaining time.Duration
				if event.Rows > 0 {
					remaining = event.Elapsed - event.FirstRow
				}
				// Don't log query text, default values, comments or driver errors.
				slog.InfoContext(ctx, "schema catalog query", "trace_id", trace, "side", role, "product", conn.DBType,
					"stage", event.Stage, "rows", event.Rows, "first_row", event.FirstRow,
					"after_first_row", remaining, "elapsed", event.Elapsed, "failed", event.Failed, "failure", event.Failure)
			},
			OnError: func(err error) error {
				return schemaCatalogReadError(role, conn.DBType, namespace, limit, err)
			},
		}
	}
	return diff.ReadComparisonCatalogs(ctx, endpoint("源库", src, srcConn, req.Source.Namespace), endpoint("目标库", dst, dstConn, req.Target.Namespace), req.options())
}

func (req schemaCompareRequest) options() diff.Options {
	return diff.Options{Tables: req.Tables, PreserveCase: req.PreserveCase, CharInLength: req.CharInLength, UseNvarchar2: req.UseNvarchar2}
}

func discardSchemaCompareSession(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func schemaCompareError(c *gin.Context, err error, conns ...*store.Connection) {
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	c.JSON(status, gin.H{"error": schemaCompareErrorText(err, conns...)})
}

func schemaCompareErrorText(err error, conns ...*store.Connection) string {
	message := err.Error()
	for _, conn := range conns {
		if conn == nil {
			continue
		}
		// Some drivers quote the full DSN, others quote a URL-encoded password.
		for _, secret := range []string{buildDSN(conn), url.QueryEscape(conn.Password), url.PathEscape(conn.Password), conn.Password} {
			if secret != "" {
				message = strings.ReplaceAll(message, secret, "***")
			}
		}
	}
	return message
}

func schemaCompareScope(conn *store.Connection, catalog diff.Catalog) string {
	selected := *conn
	namespace := catalog.Namespace
	if conn.DBType == "mysql" {
		if catalog.CaseMode != 0 {
			namespace = strings.ToLower(namespace)
		}
		selected.Database = namespace
	} else if conn.DBType == "dameng" {
		// The DM connection's Database field is a saved owner, not a DSN
		// database. The selected owner alone determines the target scope.
		selected.Database = ""
	}
	return migrationScope(&selected, namespace)
}

func schemaConnectionDigest(conn *store.Connection) string {
	return repair.Hash([]any{conn.ID, conn.OwnerID, conn.DBType, conn.Host, conn.Port, conn.Database, conn.Username, conn.Password})
}

func CompareTableSchemas(c *gin.Context) {
	var req schemaCompareRequest
	if !decodeSchemaCompare(c, &req) {
		return
	}
	if err := validateSchemaCompareRequest(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	savedSrc, savedDst, ok := ownedSchemaCompareConnections(c, req)
	if !ok {
		return
	}
	if !diff.SupportsPair(savedSrc.DBType, savedDst.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "暂不支持该数据库结构比对组合"})
		return
	}
	srcConn, dstConn, ok := selectedSchemaCompareConnections(c, savedSrc, savedDst, req)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), schemaCompareTimeout)
	defer cancel()
	result, err := buildSchemaComparison(ctx, middleware.GetCurrentUserID(c), srcConn, dstConn, req, schemaCompareTimeout, nil)
	if errors.Is(err, errSchemaSameScope) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		schemaCompareError(c, err, srcConn, dstConn)
		return
	}
	result.sourceConfig, result.targetConfig = schemaConnectionDigest(savedSrc), schemaConnectionDigest(savedDst)
	schemaComparePlans.save(result.schemaComparePlan, time.Now())
	c.JSON(http.StatusOK, result)
}

var errSchemaSameScope = errors.New("源库和目标库必须为不同的数据库 / Schema")

// The caller binds the original connection snapshots and publishes the plan
// only after a successful response (or a durable background report).
func buildSchemaComparison(ctx context.Context, owner uint, srcConn, dstConn *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (*schemaCompareResponse, error) {
	id := uuid.NewString()
	trace, _ := ctx.Value(schemaTraceKey{}).(string)
	if trace == "" {
		trace = id
		ctx = withSchemaTrace(ctx, trace)
	}
	start := time.Now()
	src, err := openQueryDB(srcConn)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, err := openQueryDB(dstConn)
	if err != nil {
		return nil, err
	}
	defer dst.Close()
	sourceCatalog, targetCatalog, err := readSchemaCompareCatalogs(ctx, src, dst, srcConn, dstConn, req, limit, progress)
	if err != nil {
		return nil, err
	}
	targetScope := schemaCompareScope(dstConn, targetCatalog)
	if schemaCompareScope(srcConn, sourceCatalog) == targetScope {
		return nil, errSchemaSameScope
	}
	options := req.options()
	if dstConn.DBType == "mysql" {
		options.MySQLColumnComment = func(table, column, comment string) (string, error) {
			conn, err := dst.Conn(ctx)
			if err != nil {
				return "", err
			}
			defer discardSchemaCompareSession(conn)
			statement, _, err := inspectSchemaMySQLColumnComment(ctx, conn, targetCatalog.Namespace, table, column, comment)
			return statement, err
		}
	}
	loaded := time.Now()
	report := func(done, total int) {
		if progress != nil {
			progress("生成结构差异", done, total)
		}
	}
	report(0, 0)
	changes, tables, err := diff.BuildComparisonContext(ctx, sourceCatalog, targetCatalog, options, report)
	if err != nil {
		return nil, err
	}
	numberSchemaExecutionOrder(changes)
	plan := &schemaComparePlan{
		ID: id, Changes: changes, owner: owner, request: req,
		sourceDigest: repair.Hash(sourceCatalog), targetDigest: repair.Hash(targetCatalog),
		targetScope: targetScope, targetSchema: targetCatalog.Namespace,
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	plan.ExpiresAt = now.Add(schemaCompareTTL)
	slog.InfoContext(ctx, "schema comparison prepared", "trace_id", trace, "catalog_elapsed", loaded.Sub(start),
		"plan_elapsed", now.Sub(loaded), "tables", len(tables), "changes", len(changes))
	return &schemaCompareResponse{schemaComparePlan: plan, Tables: tables}, nil
}

func numberSchemaExecutionOrder(changes []diff.Change) {
	indexes := make(map[string]int, len(changes))
	for i, change := range changes {
		indexes[change.ID] = i
	}
	order := 0
	for _, group := range groupSchemaChanges(changes) {
		for _, change := range group.changes {
			if change.Status == diff.Applicable {
				order++
				changes[indexes[change.ID]].ExecutionOrder = order
			}
		}
	}
}

func inspectSchemaMySQLColumnComment(ctx context.Context, conn *sql.Conn, namespace, table, column, comment string) (string, string, error) {
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode='', sql_quote_show_create=1"); err != nil {
		return "", "", err
	}
	return target.InspectMySQLColumnComment(ctx, conn, namespace, table, column, comment)
}

func logSchemaCompareResult(plan *schemaComparePlan, result schemaApplyResult) {
	slog.Info("schema change outcome", "plan_id", plan.ID, "owner_id", plan.owner,
		"target_connection_id", plan.request.Target.ConnectionID, "target_namespace", plan.request.Target.Namespace,
		"change_id", result.ID, "table", result.Table, "object", result.Object, "kind", result.Kind, "status", result.Status)
}
