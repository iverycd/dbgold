// api/handler/datamigration.go
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SupportedPair 表示一个支持的迁移组合
type SupportedPair struct {
	SupportsAssessment       bool   `json:"supports_assessment"`
	SupportsCheckConstraints bool   `json:"supports_check_constraints"`
	Source                   string `json:"source"`
	Target                   string `json:"target"`
	SupportsTriggers         bool   `json:"supports_triggers"`
	SupportsRoutines         bool   `json:"supports_routines,omitempty"`
	SupportsFullSchema       bool   `json:"supports_full_schema"`
	SupportsViewMigration    bool   `json:"supports_view_migration"`
}

// supportedPairs 列出后端已实现的迁移组合，新增实现时在此追加
var supportedPairs = withPGFamilyPairs([]SupportedPair{
	{Source: "mysql", Target: "mongodb"},
	{Source: "oracle", Target: "mongodb"},
	{Source: "sqlserver", Target: "mongodb"},
	{Source: "dameng", Target: "mongodb"},
	{Source: "oscar", Target: "mongodb"},
	{Source: "postgres", Target: "mongodb"},
	{Source: "gaussdb", Target: "mongodb"},
	{Source: "highgo", Target: "mongodb"},
	{Source: "vastbase", Target: "mongodb"},
	{Source: "gbase", Target: "mongodb"},
	{Source: "seabox", Target: "mongodb"},
	{Source: "kingbase", Target: "mongodb"},

	{Source: "dameng", Target: "oracle"},
	{Source: "dameng", Target: "sqlserver"},
	{Source: "sqlserver", Target: "oracle"},
	{Source: "dameng", Target: "dameng", SupportsFullSchema: true},
	{Source: "oracle", Target: "dameng"},
	{Source: "sqlserver", Target: "dameng"},
	{Source: "mysql", Target: "sqlserver"},
	{Source: "oracle", Target: "sqlserver"},
	{Source: "postgres", Target: "sqlserver"},
	{Source: "gaussdb", Target: "sqlserver"},
	{Source: "highgo", Target: "sqlserver"},
	{Source: "vastbase", Target: "sqlserver"},
	{Source: "gbase", Target: "sqlserver"},
	{Source: "seabox", Target: "sqlserver"},
	{Source: "kingbase", Target: "sqlserver"},
	{Source: "mysql", Target: "oracle"},
	{Source: "postgres", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "gaussdb", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "highgo", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "vastbase", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "gbase", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "seabox", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "kingbase", Target: "oracle", SupportsCheckConstraints: true},
	{Source: "postgres", Target: "mysql"},
	{Source: "gaussdb", Target: "mysql"},
	{Source: "highgo", Target: "mysql"},
	{Source: "vastbase", Target: "mysql"},
	{Source: "gbase", Target: "mysql"},
	{Source: "seabox", Target: "mysql"},
	{Source: "kingbase", Target: "mysql"},

	{Source: "mysql", Target: "postgres"},
	{Source: "mysql", Target: "gaussdb"},
	{Source: "mysql", Target: "seabox"},
	{Source: "mysql", Target: "dameng"},
	{Source: "sqlserver", Target: "postgres"},
	{Source: "sqlserver", Target: "gaussdb"},
	{Source: "sqlserver", Target: "seabox"},
	{Source: "dameng", Target: "postgres"},
	{Source: "dameng", Target: "gaussdb"},
	{Source: "dameng", Target: "seabox"},
	{Source: "oracle", Target: "postgres"},
	{Source: "oracle", Target: "gaussdb"},
	{Source: "oracle", Target: "seabox"},
	{Source: "mysql", Target: "highgo"},
	{Source: "sqlserver", Target: "highgo"},
	{Source: "dameng", Target: "highgo"},
	{Source: "oracle", Target: "highgo"},
	{Source: "mysql", Target: "vastbase"},
	{Source: "sqlserver", Target: "vastbase"},
	{Source: "dameng", Target: "vastbase"},
	{Source: "oracle", Target: "vastbase"},
	{Source: "mysql", Target: "gbase"},
	{Source: "mysql", Target: "gbase8a", SupportsRoutines: true},
	{Source: "oracle", Target: "gbase8a"},
	{Source: "postgres", Target: "gbase8a"},
	{Source: "sqlserver", Target: "gbase"},
	{Source: "dameng", Target: "gbase"},
	{Source: "oracle", Target: "gbase"},
	{Source: "mysql", Target: "kingbase"},
	{Source: "sqlserver", Target: "kingbase"},
	{Source: "dameng", Target: "kingbase"},
	{Source: "oracle", Target: "kingbase"},
	{Source: "oracle", Target: "mysql"},
	{Source: "mysql", Target: "mysql", SupportsCheckConstraints: true},
	{Source: "sqlserver", Target: "mysql"},
	{Source: "dameng", Target: "mysql"},
	{Source: "oscar", Target: "mysql"},
	{Source: "oscar", Target: "dameng"},
	{Source: "postgres", Target: "dameng"},
	{Source: "gaussdb", Target: "dameng"},
	{Source: "highgo", Target: "dameng"},
	{Source: "vastbase", Target: "dameng"},
	{Source: "gbase", Target: "dameng"},
	{Source: "seabox", Target: "dameng"},
	{Source: "kingbase", Target: "dameng"},
	{Source: "mysql", Target: "xugu"},
	{Source: "postgres", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "gaussdb", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "highgo", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "vastbase", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "gbase", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "seabox", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "kingbase", Target: "xugu", SupportsCheckConstraints: true},
	{Source: "mysql", Target: "oscar"},
	{Source: "sqlserver", Target: "oscar"},
	{Source: "oracle", Target: "oscar"},
	{Source: "dameng", Target: "oscar"},
})

// GetSupportedPairs 返回支持的迁移组合列表
func GetSupportedPairs(c *gin.Context) {
	pairs := append([]SupportedPair(nil), supportedPairs...)
	for i := range pairs {
		pairs[i].SupportsAssessment = supportsIndependentAssessment(pairs[i].Target)
		pairs[i].SupportsTriggers = supportsTriggerMigration(pairs[i].Source, pairs[i].Target)
		pairs[i].SupportsViewMigration = validateViewMigration(pairs[i].Source, pairs[i].Target) == nil
	}
	c.JSON(http.StatusOK, pairs)
}

func isDamengNativePair(src, dst string) bool { return src == "dameng" && dst == "dameng" }
func isOscarDamengPair(src, dst string) bool  { return src == "oscar" && dst == "dameng" }

func isOraclePGSQLServerPair(src, dst string) bool {
	return dst == "sqlserver" && (src == "oracle" || src == "dameng" || source.IsPGFamily(src))
}

func supportsTriggerMigration(src, dst string) bool {
	return src == "mysql" && (source.IsPGFamily(dst) || dst == "dameng" || dst == "mysql") || isDamengNativePair(src, dst) || isPGFamilyPair(src, dst)
}

func validateTriggerMigration(src, dst, content string, enabled bool) error {
	if !enabled {
		return nil
	}
	if !supportsTriggerMigration(src, dst) {
		return fmt.Errorf("触发器迁移仅支持 MySQL → PG 内核目标、MySQL → 达梦、MySQL → MySQL、达梦 → 达梦或 PG 内核互迁")
	}
	if content == "data_only" {
		return fmt.Errorf("仅迁移数据时不能启用触发器迁移")
	}
	return nil
}

// validateDataValidationMode prevents content checks on tasks that never copy data.
func validateDataValidationMode(content string, enabled bool) error {
	if enabled && content != "" && content != "both" && content != "data_only" {
		return fmt.Errorf("数据内容校验仅适用于包含数据的迁移")
	}
	return nil
}

type startDataMigrationRequest struct {
	Scope           *migrationSelection `json:"scope,omitempty"`
	MigrateObjects  []string            `json:"migrate_objects" binding:"omitempty,dive,oneof=primary_keys indexes sequences foreign_keys check_constraints comments triggers functions procedures"`
	TableNames      []string            `json:"table_names"`
	RoutineNames    []string            `json:"routine_names"`
	MigrateRoutines *bool               `json:"migrate_routines"`
	ViewNames       []string            `json:"view_names"`

	MongoExpectedTarget     *mongoExpectedTarget                 `json:"mongo_expected_target,omitempty"`
	MongoWriteMode          string                               `json:"mongo_write_mode"`
	DamengWriteStrategy     string                               `json:"dameng_write_strategy" binding:"omitempty,oneof=row batch"`
	MySQLReadStrategy       string                               `json:"mysql_read_strategy" binding:"omitempty,oneof=offset stream"`
	OracleReadStrategy      string                               `json:"oracle_read_strategy" binding:"omitempty,oneof=offset stream"`
	CharLengthMultiplier    *float64                             `json:"char_length_multiplier,omitempty"`
	ScaleFixedChar          bool                                 `json:"scale_fixed_char,omitempty"`
	CreateMissingOnly       bool                                 `json:"create_missing_only"`
	PGMySQLNumericOverrides []datamigrate.PGMySQLNumericOverride `json:"pg_mysql_numeric_overrides"`

	GBase8aDistributions map[string]target.GBase8aDistribution `json:"gbase8a_distributions"`

	OverwriteExisting  bool                    `json:"overwrite_existing"`
	RestrictTableDrop  bool                    `json:"restrict_table_drop"`
	ValidateData       bool                    `json:"validate_data"`
	MigrateTriggers    *bool                   `json:"migrate_triggers"`
	ExcludedObjects    []datamigrate.ObjectRef `json:"excluded_objects"`
	SrcConnID          uint                    `json:"src_conn_id" binding:"required"`
	DstConnID          uint                    `json:"dst_conn_id" binding:"required"`
	MigrateMode        string                  `json:"migrate_mode" binding:"required,oneof=all include exclude"`
	TableFilter        string                  `json:"table_filter"`
	MigrateContent     string                  `json:"migrate_content"` // "both" | "schema_only" | "data_only"，空值默认 "both"
	PageSize           int                     `json:"page_size"`
	MaxParallel        int                     `json:"max_parallel"`
	IntraTableParallel int                     `json:"intra_table_parallel"`
	LowerCaseNames     bool                    `json:"lower_case_names"`
	CharInLength       bool                    `json:"char_in_length"`
	UseNvarchar2       bool                    `json:"use_nvarchar2"`
	Distributed        bool                    `json:"distributed"`
	ChangeOwner        *bool                   `json:"change_owner"`       // nil: 异构迁移至 PG 兼容目标默认开启，PG 互迁默认关闭
	SrcDatabase        string                  `json:"src_database"`       // 可选，覆盖连接中的默认数据库
	TargetSchema       string                  `json:"target_schema"`      // 可选，目标库 schema，为空时使用连接默认 search_path
	StripViewSchemas   string                  `json:"strip_view_schemas"` // 逗号分隔的模式名，迁移视图时从定义中剥离前缀(忽略大小写)
	// 连接池配置，0 表示使用默认值（MaxOpenConns=50, MaxIdleConns=25, ConnMaxLifetime=3600s）
	SrcMaxOpenConns    int `json:"src_max_open_conns"`
	SrcMaxIdleConns    int `json:"src_max_idle_conns"`
	SrcConnMaxLifetime int `json:"src_conn_max_lifetime"` // 秒
	DstMaxOpenConns    int `json:"dst_max_open_conns"`
	DstMaxIdleConns    int `json:"dst_max_idle_conns"`
	DstConnMaxLifetime int `json:"dst_conn_max_lifetime"` // 秒
}

// StartDataMigration 创建并启动迁移任务，立即返回 jobID
func StartDataMigration(c *gin.Context) {
	var req startDataMigrationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.MigrateContent == "" {
		req.MigrateContent = "both"
	}
	if err := validateDataValidationMode(req.MigrateContent, req.ValidateData); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	srcConn, err := store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "源库连接不存在"})
		return
	}
	dstConn, err := store.GetConnectionOwned(req.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标库连接不存在"})
		return
	}
	srcConn, dstConn, err = req.Scope.resolve(srcConn, dstConn, req.SrcDatabase, req.TargetSchema)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := req.resolveMigrationOptions(srcConn.DBType, dstConn.DBType, false); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := req.resolveMongoOptions(srcConn, dstConn); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.PageSize <= 0 {
		req.PageSize = 20000
	}
	if req.MaxParallel <= 0 {
		req.MaxParallel = 10
	}
	if req.IntraTableParallel <= 0 {
		req.IntraTableParallel = 1
	}
	if err := req.resolveCopyStrategies(srcConn.DBType, dstConn.DBType, req.MigrateContent); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validatePGMySQLMigrationOptions(srcConn.DBType, dstConn.DBType, req.MigrateContent, req.CreateMissingOnly, req.OverwriteExisting, req.PGMySQLNumericOverrides); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if dstConn.DBType == "oracle" {
		req.LowerCaseNames = false
		req.CharInLength = true
		req.Distributed = false
	}
	if isOscarDamengPair(srcConn.DBType, dstConn.DBType) {
		normalizeOscarDamengRequest(&req)
	}
	if isDamengNativePair(srcConn.DBType, dstConn.DBType) {
		if err := normalizeDamengNativeRequest(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	changeOwner := migrationChangeOwner(srcConn.DBType, dstConn.DBType, req.ChangeOwner)
	changeOwner, req.Distributed = resolveOwnerAndDistribution(srcConn.DBType, dstConn.DBType, changeOwner, req.Distributed)

	// 校验迁移组合是否支持
	if !isSupportedPair(srcConn.DBType, dstConn.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("不支持 %s → %s 的数据迁移", srcConn.DBType, dstConn.DBType),
		})
		return
	}

	migrateRoutines := resolveRoutineMigration(srcConn.DBType, dstConn.DBType, req.MigrateContent, req.MigrateRoutines)
	migrateTriggers := resolveTriggerMigration(srcConn.DBType, dstConn.DBType, req.MigrateContent, req.MigrateTriggers)
	if err := validateTriggerMigration(srcConn.DBType, dstConn.DBType, req.MigrateContent, migrateTriggers); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	jobID := uuid.New().String()
	ctx, cancel := context.WithCancel(context.Background())
	job := datamigrate.Registry.Register(jobID, cancel)

	// 持久化任务记录
	srcConnDatabase := migrationSourceDisplayDatabase(srcConn, req.SrcDatabase)
	if usesSourceSchema(srcConn.DBType, dstConn.DBType) ||
		dstConn.DBType == "mongodb" && (source.IsPGFamily(srcConn.DBType) || srcConn.DBType == "oracle" || srcConn.DBType == "dameng") {
		srcConnDatabase = srcConn.Database
	}
	dbJob := &store.DataMigrationJob{
		MySQLNative:          isMySQLNativePair(srcConn.DBType, dstConn.DBType),
		MongoWriteMode:       req.MongoWriteMode,
		DamengWriteStrategy:  req.DamengWriteStrategy,
		MySQLReadStrategy:    req.MySQLReadStrategy,
		OracleReadStrategy:   req.OracleReadStrategy,
		CharLengthMultiplier: effectiveCharLengthMultiplier(req.CharLengthMultiplier),
		ScaleFixedChar:       req.ScaleFixedChar,
		GBase8aDistributions: encodeGBase8aDistributions(req.GBase8aDistributions),

		ValidateData:       req.ValidateData,
		MigrateTriggers:    migrateTriggers,
		MigrateRoutines:    migrateRoutines,
		OverwriteExisting:  req.OverwriteExisting,
		RestrictTableDrop:  req.RestrictTableDrop,
		ExcludedObjects:    encodeExcludedObjects(req.ExcludedObjects),
		OwnerID:            middleware.GetCurrentUserID(c),
		JobID:              jobID,
		SrcConnID:          req.SrcConnID,
		DstConnID:          req.DstConnID,
		SrcDBType:          srcConn.DBType,
		DstDBType:          dstConn.DBType,
		MigrateContent:     req.MigrateContent,
		MigrateMode:        req.MigrateMode,
		TableFilter:        req.TableFilter,
		PageSize:           req.PageSize,
		MaxParallel:        req.MaxParallel,
		IntraTableParallel: req.IntraTableParallel,
		LowerCaseNames:     req.LowerCaseNames,
		CharInLength:       req.CharInLength,
		UseNvarchar2:       req.UseNvarchar2,
		DstSchema:          req.TargetSchema,
		ChangeOwner:        changeOwner,
		Status:             "running",
		SrcConnName:        srcConn.Name,
		SrcConnHost:        srcConn.Host,
		SrcConnPort:        srcConn.Port,
		SrcConnDatabase:    srcConnDatabase,
		SrcConnUsername:    srcConn.Username,
		DstConnName:        dstConn.Name,
		DstConnHost:        dstConn.Host,
		DstConnPort:        dstConn.Port,
		DstConnDatabase:    dstConn.Database,
		DstConnUsername:    dstConn.Username,
	}
	if dstConn.DBType == "mongodb" || srcConn.DBType == "oscar" || usesSourceSchema(srcConn.DBType, dstConn.DBType) {
		migrationSourceLocation(dbJob, srcConn, req.SrcDatabase)
	}
	recordMigrationScope(dbJob, srcConn, dstConn)
	if err := store.CreateDataMigrationJob(dbJob); err != nil {
		cancel()
		datamigrate.Registry.Remove(jobID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建任务记录失败"})
		return
	}

	p := migrationParams{
		DamengWriteStrategy:     req.DamengWriteStrategy,
		MySQLReadStrategy:       req.MySQLReadStrategy,
		OracleReadStrategy:      req.OracleReadStrategy,
		CreateMissingOnly:       req.CreateMissingOnly,
		PGMySQLNumericOverrides: req.PGMySQLNumericOverrides,
		CharLengthMultiplier:    dbJob.CharLengthMultiplier,
		ScaleFixedChar:          dbJob.ScaleFixedChar,
		GBase8aDistributions:    req.GBase8aDistributions,

		OverwriteExisting:  req.OverwriteExisting,
		RestrictTableDrop:  dbJob.RestrictTableDrop,
		ValidateData:       req.ValidateData,
		MigrateTriggers:    migrateTriggers,
		MigrateRoutines:    migrateRoutines,
		ExcludedObjects:    req.ExcludedObjects,
		MigrateMode:        req.MigrateMode,
		TableFilter:        req.TableFilter,
		MigrateContent:     req.MigrateContent,
		TargetSchema:       req.TargetSchema,
		StripViewSchemas:   req.StripViewSchemas,
		SrcDatabase:        req.SrcDatabase,
		PageSize:           req.PageSize,
		MaxParallel:        req.MaxParallel,
		IntraTableParallel: req.IntraTableParallel,
		LowerCaseNames:     req.LowerCaseNames,
		CharInLength:       req.CharInLength,
		UseNvarchar2:       req.UseNvarchar2,
		Distributed:        req.Distributed,
		ChangeOwner:        changeOwner,
		SrcMaxOpenConns:    req.SrcMaxOpenConns,
		SrcMaxIdleConns:    req.SrcMaxIdleConns,
		SrcConnMaxLifetime: req.SrcConnMaxLifetime,
		DstMaxOpenConns:    req.DstMaxOpenConns,
		DstMaxIdleConns:    req.DstMaxIdleConns,
		DstConnMaxLifetime: req.DstConnMaxLifetime,
	}

	go func() {
		defer func() {
			close(job.LogCh)
			datamigrate.Registry.Remove(jobID)
		}()
		runDataMigration(ctx, job, dbJob, srcConn, dstConn, p)
	}()

	c.JSON(http.StatusOK, gin.H{"job_id": jobID})
}

// migrationParams 承载一次数据迁移所需的全部参数，由单任务请求或批量行构造。
type migrationParams struct {
	CharLengthMultiplier    float64
	ScaleFixedChar          bool
	DamengWriteStrategy     string
	MySQLReadStrategy       string
	OracleReadStrategy      string
	CreateMissingOnly       bool
	PGMySQLNumericOverrides []datamigrate.PGMySQLNumericOverride

	GBase8aDistributions map[string]target.GBase8aDistribution

	OverwriteExisting bool
	RestrictTableDrop bool
	ValidateData      bool
	MigrateTriggers   bool
	MigrateRoutines   bool
	ExcludedObjects   []datamigrate.ObjectRef
	MigrateMode       string
	TableFilter       string
	MigrateContent    string
	TargetSchema      string
	StripViewSchemas  string
	SrcDatabase       string // 可选，覆盖连接默认库

	PageSize           int
	MaxParallel        int
	IntraTableParallel int

	LowerCaseNames bool
	CharInLength   bool
	UseNvarchar2   bool
	Distributed    bool
	ChangeOwner    bool

	SrcMaxOpenConns    int
	SrcMaxIdleConns    int
	SrcConnMaxLifetime int // 秒
	DstMaxOpenConns    int
	DstMaxIdleConns    int
	DstConnMaxLifetime int // 秒
}

// runDataMigration 同步执行一次数据迁移：构造 reader/writer → 校验目标 Schema →
// 运行 Migrator → 存储报告 → 更新任务状态。供单任务（goroutine 内调用）和批量串行复用。
// 不负责 close(job.LogCh) 与 Registry.Remove，由调用方控制（批量串行需复用同一 worker）。
func runDataMigration(ctx context.Context, job *datamigrate.Job, dbJob *store.DataMigrationJob,
	srcConn, dstConn *store.Connection, p migrationParams) {

	ctx, finishMetrics := datamigrate.TrackMetrics(ctx, dbJob.JobID, dbJob.OwnerID, "data")
	defer finishMetrics()
	if dstConn.DBType == "mongodb" {
		runMongoTask(ctx, job, dbJob, srcConn, dstConn, p)
		return
	}
	startup := newMigrationStartup(ctx, job, dbJob)
	started, proceed := startup.begin("连接源数据库")
	if !proceed {
		return
	}
	if srcConn.DBType == "oracle" && dstConn.DBType == "gaussdb" && dbJob.BatchID == "" && p.MigrateContent != "schema_only" {
		if p.OracleReadStrategy == "stream" {
			startup.log.Infof("Oracle 普通表采用单次扫描（源库已停写），每 %d 行提交一次，表内写入并发上限 %d。分区表沿用原读取方式。", p.PageSize, p.IntraTableParallel)
		} else {
			startup.log.Infof("Oracle 普通表采用分页读取，每页 %d 行，表内分页并发上限 %d。", p.PageSize, p.IntraTableParallel)
		}
	}
	srcPool := source.ConnPoolConfig{
		MaxOpenConns:    p.SrcMaxOpenConns,
		MaxIdleConns:    p.SrcMaxIdleConns,
		ConnMaxLifetime: time.Duration(p.SrcConnMaxLifetime) * time.Second,
	}
	reader, readerErr := buildSrcReaderContext(ctx, srcConn, p.SrcDatabase, srcPool, dstConn.DBType)
	if readerErr == nil {
		defer reader.Close()
	}
	if readerErr != nil && ctx.Err() == nil {
		slog.Warn("连接源库失败", "job_id", dbJob.JobID, "db_type", srcConn.DBType, "err", readerErr)
	}
	if !startup.finish("连接源数据库", started, readerErr) {
		return
	}

	started, proceed = startup.begin("连接目标数据库")
	if !proceed {
		return
	}
	dstPool := target.ConnPoolConfig{
		MaxOpenConns:    p.DstMaxOpenConns,
		MaxIdleConns:    p.DstMaxIdleConns,
		ConnMaxLifetime: time.Duration(p.DstConnMaxLifetime) * time.Second,
	}
	writer, writerErr := buildDstWriterContext(ctx, dstConn, p.TargetSchema, dstPool, srcConn.DBType)
	if writerErr == nil {
		defer writer.Close()
	}
	if writerErr != nil && ctx.Err() == nil {
		slog.Warn("连接目标库失败", "job_id", dbJob.JobID, "db_type", dstConn.DBType, "err", writerErr)
	}
	if !startup.finish("连接目标数据库", started, writerErr) {
		return
	}

	if p.TargetSchema != "" {
		started, proceed = startup.begin("检查目标 Schema")
		if !proceed {
			return
		}
		exists, err := writer.SchemaExists(ctx, p.TargetSchema)
		if err == nil && !exists {
			err = fmt.Errorf("目标 Schema '%s' 不存在，请先在目标数据库中创建该 Schema", p.TargetSchema)
		}
		if !startup.finish("检查目标 Schema", started, err) {
			return
		}
	}

	var stripSchemas []string
	for _, s := range strings.Split(p.StripViewSchemas, ",") {
		if t := strings.TrimSpace(s); t != "" {
			stripSchemas = append(stripSchemas, t)
		}
	}
	cfg := datamigrate.Config{
		DamengWriteStrategy:     p.DamengWriteStrategy,
		MySQLReadStrategy:       p.MySQLReadStrategy,
		OracleReadStrategy:      p.OracleReadStrategy,
		CreateMissingOnly:       p.CreateMissingOnly,
		PGMySQLNumericOverrides: p.PGMySQLNumericOverrides,

		GBase8aDistributions: p.GBase8aDistributions,
		OverwriteExisting:    p.OverwriteExisting,
		RestrictTableDrop:    p.RestrictTableDrop,
		ValidateData:         p.ValidateData,
		MigrateTriggers:      p.MigrateTriggers,
		MigrateRoutines:      p.MigrateRoutines,
		PreparationStartedAt: startup.startedAt,
		ExcludedObjects:      p.ExcludedObjects,
		PageSize:             p.PageSize,
		MaxParallel:          p.MaxParallel,
		Mode:                 p.MigrateMode,
		Filter:               p.TableFilter,
		Content:              p.MigrateContent,
		LowerCaseNames:       p.LowerCaseNames,
		CharInLength:         p.CharInLength,
		UseNvarchar2:         p.UseNvarchar2,
		CharLengthMultiplier: p.CharLengthMultiplier,
		ScaleFixedChar:       p.ScaleFixedChar,
		Distributed:          p.Distributed,
		TargetSchema:         p.TargetSchema,
		ChangeOwner:          p.ChangeOwner,
		IntraTableParallel:   p.IntraTableParallel,
		TargetDBType:         dstConn.DBType,
		StripViewSchemas:     stripSchemas,
	}
	if isGBase8aPair(srcConn.DBType, dstConn.DBType) {
		cfg.SaveGBase8aSkippedRows = gbase8aSkippedRowsSaver(dbJob.JobID)
	}
	started, proceed = startup.begin("初始化迁移准备信息")
	if !proceed {
		return
	}
	sourceSchema := resolvedMigrationSourceScope(reader, srcConn.DBType, dstConn.DBType, p.SrcDatabase)
	releaseRepair, repairErr := prepareMigrationRepair(ctx, dbJob, srcConn, dstConn, sourceSchema, &cfg, writer)
	if releaseRepair != nil {
		defer releaseRepair()
	}
	if !startup.finish("初始化迁移准备信息", started, repairErr) {
		return
	}
	if (source.IsPGFamily(srcConn.DBType) || srcConn.DBType == "dameng" || srcConn.DBType == "sqlserver") && dstConn.DBType == "oracle" {
		started, proceed = startup.begin("读取历史序列身份")
		if !proceed {
			return
		}
		ctx, repairErr = withPGOracleMigrationEvidence(ctx, dbJob.OwnerID, srcConn, dstConn, dbJob.SourceSchema, cfg.TargetSchema)
		if !startup.finish("读取历史序列身份", started, repairErr) {
			return
		}
	}
	m := datamigrate.NewMigrator(reader, writer, job, cfg)
	report := m.Run(ctx)

	finishDataMigration(ctx, dbJob, report)
}

func finishDataMigration(ctx context.Context, dbJob *store.DataMigrationJob, report datamigrate.MigrationReport) {
	dbJob.Outcome = ""
	if reportJSON, err := json.Marshal(report); err == nil {
		if saveErr := store.CreateDataMigrationReport(&store.DataMigrationReport{JobID: dbJob.JobID, ReportJSON: string(reportJSON)}); saveErr != nil {
			updateJobStatus(ctx, dbJob, "failed", "保存报告失败: "+saveErr.Error())
			return
		}
	} else {
		updateJobStatus(ctx, dbJob, "failed", "序列化报告失败: "+err.Error())
		return
	}

	status := "done"
	summary := ""
	if ctx.Err() != nil {
		status = "cancelled"
	} else if warning := report.GBase8aSkipWarning(); warning != "" {
		dbJob.Outcome, summary = store.DataMigrationOutcomeWarning, warning
	} else if report.HasFailures() {
		status = "failed"
		if dbJob.MigrateObjects == "" && report.MongoPreflight == nil {
			if warning := report.RoutineCreationWarning(dbJob.MigrateContent); warning != "" {
				status, dbJob.Outcome, summary = "done", store.DataMigrationOutcomeWarning, warning
			}
		}
	}
	if p := report.MongoPreflight; p != nil {
		summary = p.Error
		if summary == "" && status == "failed" {
			summary = fmt.Sprintf("MongoDB 迁移结束，成功 %d 张表，失败或受阻 %d 张表", report.Tables.Success, report.Tables.Failed)
		}
	}
	updateJobStatus(ctx, dbJob, status, summary)
}

func updateJobStatus(ctx context.Context, job *store.DataMigrationJob, status, summary string) {
	now := time.Now()
	job.Status = status
	job.Summary = summary
	job.FinishedAt = &now
	// The dashboard's last sample may still be queued when the report opens.
	job.EstimatedTransferBytes = datamigrate.MetricsFromContext(ctx).EstimatedTransferBytes()
	_ = store.UpdateDataMigrationJob(job)
}

type startObjectMigrationRequest struct {
	GBase8aDistributions map[string]target.GBase8aDistribution `json:"gbase8a_distributions" binding:"isdefault"`

	RestrictTableDrop    bool     `json:"restrict_table_drop" binding:"isdefault"`
	CharLengthMultiplier *float64 `json:"char_length_multiplier" binding:"isdefault"`
	ScaleFixedChar       bool     `json:"scale_fixed_char" binding:"isdefault"`

	OracleReadStrategy string                  `json:"oracle_read_strategy" binding:"isdefault"`
	ValidateData       bool                    `json:"validate_data"`
	ExcludedObjects    []datamigrate.ObjectRef `json:"excluded_objects"`
	SrcConnID          uint                    `json:"src_conn_id" binding:"required"`
	DstConnID          uint                    `json:"dst_conn_id" binding:"required"`
	MigrateObjects     []string                `json:"migrate_objects" binding:"required,min=1,dive,oneof=primary_keys indexes sequences foreign_keys check_constraints comments triggers functions procedures"`
	TableNames         []string                `json:"table_names"`
	RoutineNames       []string                `json:"routine_names"`
	SrcDatabase        string                  `json:"src_database"`
	TargetSchema       string                  `json:"target_schema"`
	LowerCaseNames     bool                    `json:"lower_case_names"`
	ChangeOwner        *bool                   `json:"change_owner"` // nil: 异构迁移至 PG 兼容目标默认开启，PG 互迁默认关闭
	Distributed        bool                    `json:"distributed"`
	SrcMaxOpenConns    int                     `json:"src_max_open_conns"`
	SrcMaxIdleConns    int                     `json:"src_max_idle_conns"`
	SrcConnMaxLifetime int                     `json:"src_conn_max_lifetime"`
	DstMaxOpenConns    int                     `json:"dst_max_open_conns"`
	DstMaxIdleConns    int                     `json:"dst_max_idle_conns"`
	DstConnMaxLifetime int                     `json:"dst_conn_max_lifetime"`
}

// StartObjectMigration 创建并启动"仅对象迁移"后台任务:只为指定表补建所选对象类型
// (主键/索引/序列/外键),不建表、不迁数据。复用 SSE 日志流与迁移报告基础设施。
func StartObjectMigration(c *gin.Context) {
	var req startObjectMigrationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateDataValidationMode("schema_only", req.ValidateData); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	srcConn, err := store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "源库连接不存在"})
		return
	}
	dstConn, err := store.GetConnectionOwned(req.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标库连接不存在"})
		return
	}
	if isDamengNativePair(srcConn.DBType, dstConn.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "达梦同库迁移请使用 Schema 全对象迁移，不支持仅迁移指定对象"})
		return
	}

	if dstConn.DBType == "oracle" || isOscarDamengPair(srcConn.DBType, dstConn.DBType) {
		req.LowerCaseNames = false
		req.Distributed = false
	}
	changeOwner := migrationChangeOwner(srcConn.DBType, dstConn.DBType, req.ChangeOwner)
	changeOwner, req.Distributed = resolveOwnerAndDistribution(srcConn.DBType, dstConn.DBType, changeOwner, req.Distributed)
	if dstConn.DBType == "gbase8a" && len(req.ExcludedObjects) != 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "GBase 8a 请直接选择要迁移的对象"})
		return
	}
	if !isSupportedPair(srcConn.DBType, dstConn.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("不支持 %s → %s 的数据迁移", srcConn.DBType, dstConn.DBType),
		})
		return
	}

	if err := validateTriggerMigration(srcConn.DBType, dstConn.DBType, "schema_only", slices.Contains(req.MigrateObjects, "triggers")); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateMigrationSelection(srcConn.DBType, dstConn.DBType, req.MigrateObjects, req.TableNames, req.RoutineNames); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateObjectMigrationOptions(srcConn.DBType, dstConn.DBType, req.MigrateObjects); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	jobID := uuid.New().String()
	ctx, cancel := context.WithCancel(context.Background())
	job := datamigrate.Registry.Register(jobID, cancel)

	srcConnDatabase := migrationSourceDisplayDatabase(srcConn, req.SrcDatabase)
	if usesSourceSchema(srcConn.DBType, dstConn.DBType) {
		srcConnDatabase = srcConn.Database
	}
	dbJob := &store.DataMigrationJob{
		MySQLNative:     isMySQLNativePair(srcConn.DBType, dstConn.DBType),
		MigrateTriggers: slices.Contains(req.MigrateObjects, "triggers"),
		MigrateRoutines: selectsRoutines(req.MigrateObjects),
		RoutineNames:    req.RoutineNames,
		ExcludedObjects: encodeExcludedObjects(req.ExcludedObjects),
		OwnerID:         middleware.GetCurrentUserID(c),
		JobID:           jobID,
		SrcConnID:       req.SrcConnID,
		DstConnID:       req.DstConnID,
		SrcDBType:       srcConn.DBType,
		DstDBType:       dstConn.DBType,
		MigrateMode:     "all",
		MigrateContent:  "schema_only",
		MigrateObjects:  strings.Join(req.MigrateObjects, ","),
		LowerCaseNames:  req.LowerCaseNames,
		DstSchema:       req.TargetSchema,
		ChangeOwner:     changeOwner,
		Status:          "running",
		SrcConnName:     srcConn.Name,
		SrcConnHost:     srcConn.Host,
		SrcConnPort:     srcConn.Port,
		SrcConnDatabase: srcConnDatabase,
		SrcConnUsername: srcConn.Username,
		DstConnName:     dstConn.Name,
		DstConnHost:     dstConn.Host,
		DstConnPort:     dstConn.Port,
		DstConnDatabase: dstConn.Database,
		DstConnUsername: dstConn.Username,
	}
	if isPGFamilyPair(srcConn.DBType, dstConn.DBType) || isMySQLNativePair(srcConn.DBType, dstConn.DBType) || dstConn.DBType == "gbase8a" {
		dbJob.TableFilter = strings.Join(req.TableNames, ",")
	}
	if srcConn.DBType == "oscar" || usesSourceSchema(srcConn.DBType, dstConn.DBType) {
		migrationSourceLocation(dbJob, srcConn, req.SrcDatabase)
	}
	if err := store.CreateDataMigrationJob(dbJob); err != nil {
		cancel()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建任务记录失败"})
		return
	}

	go func() {
		defer func() {
			close(job.LogCh)
			datamigrate.Registry.Remove(jobID)
		}()

		ctx, finishMetrics := datamigrate.TrackMetrics(ctx, dbJob.JobID, dbJob.OwnerID, "data")
		defer finishMetrics()
		startup := newMigrationStartup(ctx, job, dbJob)
		started, proceed := startup.begin("连接源数据库")
		if !proceed {
			return
		}
		srcPool := source.ConnPoolConfig{
			MaxOpenConns:    req.SrcMaxOpenConns,
			MaxIdleConns:    req.SrcMaxIdleConns,
			ConnMaxLifetime: time.Duration(req.SrcConnMaxLifetime) * time.Second,
		}
		reader, readerErr := buildSrcReaderContext(ctx, srcConn, req.SrcDatabase, srcPool, dstConn.DBType)
		if readerErr == nil {
			defer reader.Close()
		}
		if readerErr != nil && ctx.Err() == nil {
			slog.Warn("连接源库失败", "job_id", jobID, "db_type", srcConn.DBType, "err", readerErr)
		}
		if !startup.finish("连接源数据库", started, readerErr) {
			return
		}

		started, proceed = startup.begin("连接目标数据库")
		if !proceed {
			return
		}
		dstPool := target.ConnPoolConfig{
			MaxOpenConns:    req.DstMaxOpenConns,
			MaxIdleConns:    req.DstMaxIdleConns,
			ConnMaxLifetime: time.Duration(req.DstConnMaxLifetime) * time.Second,
		}
		writer, writerErr := buildDstWriterContext(ctx, dstConn, req.TargetSchema, dstPool, srcConn.DBType)
		if writerErr == nil {
			defer writer.Close()
		}
		if writerErr != nil && ctx.Err() == nil {
			slog.Warn("连接目标库失败", "job_id", jobID, "db_type", dstConn.DBType, "err", writerErr)
		}
		if !startup.finish("连接目标数据库", started, writerErr) {
			return
		}

		if req.TargetSchema != "" {
			started, proceed = startup.begin("检查目标 Schema")
			if !proceed {
				return
			}
			exists, err := writer.SchemaExists(ctx, req.TargetSchema)
			if err == nil && !exists {
				err = fmt.Errorf("目标 Schema '%s' 不存在，请先在目标数据库中创建该 Schema", req.TargetSchema)
			}
			if !startup.finish("检查目标 Schema", started, err) {
				return
			}
		}

		cfg := datamigrate.Config{
			MigrateTriggers:      slices.Contains(req.MigrateObjects, "triggers"),
			MigrateRoutines:      selectsRoutines(req.MigrateObjects),
			RoutineNames:         req.RoutineNames,
			PreparationStartedAt: startup.startedAt,
			ExcludedObjects:      req.ExcludedObjects,
			Mode:                 "all",
			Objects:              req.MigrateObjects,
			TableNames:           req.TableNames,
			LowerCaseNames:       req.LowerCaseNames,
			Distributed:          req.Distributed,
			TargetSchema:         req.TargetSchema,
			ChangeOwner:          changeOwner,
			TargetDBType:         dstConn.DBType,
		}
		if isPGFamilyPair(srcConn.DBType, dstConn.DBType) || isMySQLNativePair(srcConn.DBType, dstConn.DBType) || dstConn.DBType == "gbase8a" {
			cfg.Content = "schema_only"
		}
		started, proceed = startup.begin("初始化迁移准备信息")
		if !proceed {
			return
		}
		sourceSchema := resolvedMigrationSourceScope(reader, srcConn.DBType, dstConn.DBType, req.SrcDatabase)
		releaseRepair, repairErr := prepareMigrationRepair(ctx, dbJob, srcConn, dstConn, sourceSchema, &cfg, writer)
		if releaseRepair != nil {
			defer releaseRepair()
		}
		if !startup.finish("初始化迁移准备信息", started, repairErr) {
			return
		}
		if (source.IsPGFamily(srcConn.DBType) || srcConn.DBType == "dameng" || srcConn.DBType == "sqlserver") && dstConn.DBType == "oracle" {
			started, proceed = startup.begin("读取历史序列身份")
			if !proceed {
				return
			}
			ctx, repairErr = withPGOracleMigrationEvidence(ctx, dbJob.OwnerID, srcConn, dstConn, dbJob.SourceSchema, cfg.TargetSchema)
			if !startup.finish("读取历史序列身份", started, repairErr) {
				return
			}
		}
		m := datamigrate.NewMigrator(reader, writer, job, cfg)
		finishDataMigration(ctx, dbJob, m.Run(ctx))
	}()

	c.JSON(http.StatusOK, gin.H{"job_id": jobID})
}

// StreamDataMigration 通过 SSE 推送迁移日志（token 从 query string 读取，因为 EventSource 不支持 Authorization header）
func StreamDataMigration(c *gin.Context) {
	// 手动验证 token（EventSource 不支持自定义 header）
	tokenStr := c.Query("token")
	if tokenStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "缺少 token"})
		return
	}
	claims, err := middleware.ValidateTokenString(tokenStr)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "token 无效"})
		return
	}
	isAdmin := claims.Role == "admin"

	jobID := c.Query("jobID")
	if jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "jobID 必填"})
		return
	}
	// 归属校验：普通用户只能订阅自己的任务，admin 不限
	ownerJob, ownerErr := store.GetDataMigrationJob(jobID)
	if ownerErr != nil || ownerJob == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已完成"})
		return
	}
	if !isAdmin && ownerJob.OwnerID != claims.UserID {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已完成"})
		return
	}
	streamDataMigrationLogs(c, ownerJob, datamigrate.Registry.Get(jobID), dataMigrationHeartbeatInterval)
}

func buildSrcReader(conn *store.Connection, srcDatabase string, pool source.ConnPoolConfig, targetTypes ...string) (source.Reader, error) {
	return buildSrcReaderContext(context.Background(), conn, srcDatabase, pool, targetTypes...)
}

// buildSrcReaderContext 根据连接与可选的 srcDatabase 构造源库 Reader。
// srcDatabase 覆盖 MySQL/SQL Server 数据库，或选择 Oracle、达梦、Oscar、PG 兼容库的 schema。
func buildSrcReaderContext(ctx context.Context, conn *store.Connection, srcDatabase string, pool source.ConnPoolConfig, targetTypes ...string) (source.Reader, error) {
	reader, err := openSrcReaderContext(ctx, conn, srcDatabase, pool, targetTypes...)
	if err == nil && conn.DBType == "sqlserver" && conn.SelectedSchema != "" {
		reader = source.WithSQLServerSchema(reader, conn.SelectedSchema)
		scoped, ok := reader.(interface{ MigrationSchema() string })
		if !ok || scoped.MigrationSchema() != conn.SelectedSchema {
			reader.Close()
			return nil, fmt.Errorf("当前读取器不支持指定 SQL Server Schema")
		}
	}
	if err == nil && conn.DBType == "oracle" && conn.SelectedSchema != "" {
		oracle, ok := reader.(interface{ BindOracleSchema(string) })
		if !ok {
			reader.Close()
			return nil, fmt.Errorf("当前读取器不支持指定 Oracle Schema")
		}
		oracle.BindOracleSchema(conn.SelectedSchema)
	}
	return reader, err
}

func openSrcReaderContext(ctx context.Context, conn *store.Connection, srcDatabase string, pool source.ConnPoolConfig, targetTypes ...string) (source.Reader, error) {
	db := conn.Database
	if srcDatabase != "" {
		db = srcDatabase
	}
	dsn := buildDSN(conn)
	if srcDatabase != "" {
		switch conn.DBType {
		case "mysql", "sqlserver":
			selected := *conn
			selected.Database = srcDatabase
			dsn = buildDSN(&selected)
		}
	}
	if len(targetTypes) > 0 && targetTypes[0] == "mongodb" && conn.DBType != "oscar" {
		scope := db
		if source.IsPGFamily(conn.DBType) {
			scope = srcDatabase
		}
		return source.NewMongoSourceContext(ctx, conn.DBType, dsn, scope, pool)
	}
	if conn.DBType == "mysql" && len(targetTypes) > 0 && targetTypes[0] == "gbase8a" {
		// Keep zero dates and fractional seconds as source text.
		return source.NewMySQL(mysqlDSN(conn, db, false), db, pool)
	}
	if conn.DBType == "oracle" && len(targetTypes) > 0 && targetTypes[0] == "gbase8a" {
		return source.NewOracleForGBase8aContext(ctx, dsn, srcDatabase, pool)
	}
	if conn.DBType == "postgres" && len(targetTypes) > 0 && targetTypes[0] == "gbase8a" {
		return source.NewPostgresForGBase8aContext(ctx, dsn, srcDatabase, pool)
	}
	if conn.DBType == "mysql" && len(targetTypes) > 0 && targetTypes[0] == "xugu" {
		return source.NewMySQLForXugu(dsn, db, pool)
	}
	if conn.DBType == "mysql" && len(targetTypes) > 0 && targetTypes[0] == "sqlserver" {
		return source.NewMySQLForSQLServer(dsn, db, pool)
	}
	if len(targetTypes) > 0 && isOraclePGSQLServerPair(conn.DBType, targetTypes[0]) {
		if conn.DBType == "dameng" {
			return source.NewDaMengCross(dsn, db, pool)
		}
		if conn.DBType == "oracle" {
			return source.NewOracleForSQLServer(dsn, srcDatabase, pool)
		}
		driverName := pgCompatibleDriverName(conn.DBType)
		if conn.DBType == "gaussdb" {
			driverName = "opengauss"
		}
		return source.NewPostgresProductForSQLServer(conn.DBType, driverName, dsn, srcDatabase, pool)
	}
	if conn.DBType == "mysql" && len(targetTypes) > 0 && targetTypes[0] == "oracle" {
		return source.NewMySQLForOracle(dsn, db, pool)
	}
	if conn.DBType == "mysql" && len(targetTypes) > 0 && targetTypes[0] == "dameng" {
		return source.NewMySQLForDameng(dsn, db, pool)
	}
	if len(targetTypes) > 0 && isPGFamilyPair(conn.DBType, targetTypes[0]) {
		return source.NewPostgresProductForPGFamilyContext(ctx, conn.DBType, pgCompatibleDriverName(conn.DBType), dsn, srcDatabase, pool)
	}
	if source.IsPGFamily(conn.DBType) && len(targetTypes) > 0 && (targetTypes[0] == "oracle" || targetTypes[0] == "mysql" || targetTypes[0] == "xugu") {
		driverName := pgCompatibleDriverName(conn.DBType)
		if conn.DBType == "gaussdb" {
			driverName = "opengauss"
		}
		if targetTypes[0] == "xugu" {
			return source.NewPostgresProductForXuguContext(ctx, conn.DBType, driverName, dsn, srcDatabase, pool)
		}
		if targetTypes[0] == "mysql" {
			if deadline, ok := ctx.Deadline(); ok {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				seconds := (time.Until(deadline) + time.Second - 1) / time.Second
				dsn += " connect_timeout=" + strconv.Itoa(int(min(max(seconds, 1), 10)))
			}
			return source.NewPostgresProductForMySQLContext(ctx, conn.DBType, driverName, dsn, srcDatabase, pool)
		}
		return source.NewPostgresProductForOracle(conn.DBType, driverName, dsn, srcDatabase, pool)
	}
	switch conn.DBType {
	case "sqlserver":
		if len(targetTypes) > 0 && targetTypes[0] == "oracle" {
			return source.NewSQLServerForOracle(dsn, db, pool)
		}
		if len(targetTypes) > 0 && targetTypes[0] == "dameng" {
			return source.NewSQLServerForDameng(dsn, db, pool)
		}
		if len(targetTypes) > 0 && targetTypes[0] == "mysql" {
			reader, err := source.NewSQLServer(dsn, db, pool)
			if err != nil {
				return nil, err
			}
			return source.WrapSQLServerForMySQL(reader), nil
		}
		return source.NewSQLServer(dsn, db, pool)
	case "dameng":
		if len(targetTypes) > 0 && (targetTypes[0] == "oracle" || targetTypes[0] == "sqlserver") {
			return source.NewDaMengCross(dsn, db, pool)
		}
		if len(targetTypes) > 0 && targetTypes[0] == "dameng" {
			return source.NewDaMengNative(dsn, db, pool)
		}
		return source.NewDaMeng(dsn, db, pool)
	case "oracle":
		if len(targetTypes) > 0 && targetTypes[0] == "dameng" {
			return source.NewOracleForDameng(dsn, db, pool)
		}
		if len(targetTypes) > 0 && targetTypes[0] == "mysql" {
			return source.NewOracleForMySQL(dsn, db, pool)
		}
		return source.NewOracle(dsn, db, pool)
	case "oscar":
		connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		reader, err := source.NewOscarContext(connectCtx, dsn, conn.Username, conn.Password, srcDatabase, pool)
		if err != nil {
			return nil, err
		}
		if len(targetTypes) > 0 && targetTypes[0] == "dameng" {
			return source.WrapOscarForDameng(reader), nil
		}
		return reader, nil
	case "postgres", "highgo", "vastbase", "gbase", "seabox", "kingbase":
		// PG 兼容库共用元数据读取逻辑；HighGo 使用专用驱动。迁移单元是库内 schema，
		// srcDatabase 即目标 schema，DSN 的 dbname 不变。
		return source.NewPostgresProduct(conn.DBType, pgCompatibleDriverName(conn.DBType), dsn, srcDatabase, pool)
	case "gaussdb":
		// GaussDB 需 opengauss 驱动，其余逻辑与 PG 一致
		return source.NewPostgresProduct(conn.DBType, "opengauss", dsn, srcDatabase, pool)
	case "mongodb":
		return nil, fmt.Errorf("MongoDB 仅支持作为单次迁移的目标库")
	case "gbase8a":
		return nil, fmt.Errorf("GBase 8a 仅支持作为目标库")
	case "xugu":
		return nil, fmt.Errorf("虚谷暂不支持作为迁移源库")
	default: // mysql
		return source.NewMySQL(dsn, db, pool)
	}
}

func migrationSourceDisplayDatabase(conn *store.Connection, override string) string {
	if override == "" || conn.DBType == "oscar" {
		return conn.Database
	}
	return override
}

// These routes record the connection database and the selected schema
// separately, including when the source is unavailable during startup.
func usesSourceSchema(src, dst string) bool {
	return isPGFamilyPair(src, dst) || isOraclePGSQLServerPair(src, dst) || isGBase8aSchemaPair(src, dst)
}

func resolvedMigrationSourceScope(reader source.Reader, srcType, dstType, requested string) string {
	if dstType == "oracle" && (srcType == "dameng" || srcType == "sqlserver") || srcType == "oscar" || isPGXuguPair(srcType, dstType) || usesSourceSchema(srcType, dstType) || isDamengNativePair(srcType, dstType) {
		if scoped, ok := reader.(interface{ MigrationSchema() string }); ok {
			return scoped.MigrationSchema()
		}
	}
	return requested
}

// buildDstWriter 根据目标连接类型构造对应的 Writer(消除多处重复的初始化 switch)
func buildDstWriter(dstConn *store.Connection, targetSchema string, pool target.ConnPoolConfig, sourceTypes ...string) (target.Writer, error) {
	return buildDstWriterContext(context.Background(), dstConn, targetSchema, pool, sourceTypes...)
}

func buildDstWriterContext(ctx context.Context, dstConn *store.Connection, targetSchema string, pool target.ConnPoolConfig, sourceTypes ...string) (target.Writer, error) {
	dstDSN := buildDSN(dstConn)
	switch dstConn.DBType {
	case "mongodb":
		return nil, fmt.Errorf("MongoDB 不支持 SQL 写入器")
	case "sqlserver":
		return target.NewSQLServer(dstDSN, targetSchema, pool)
	case "oracle":
		return target.NewOracle(dstDSN, targetSchema, pool)
	case "gaussdb":
		return target.NewGaussDB(dstDSN, targetSchema, pool)
	case "dameng":
		if len(sourceTypes) > 0 && sourceTypes[0] == "dameng" {
			return target.NewDaMengNative(dstDSN, targetSchema, pool)
		}
		return target.NewDaMeng(dstDSN, targetSchema, pool)
	case "highgo":
		return target.NewHighGo(dstDSN, targetSchema, pool)
	case "vastbase":
		return target.NewVastbase(dstDSN, targetSchema, pool)
	case "gbase8a":
		return target.NewGBase8a(ctx, dstDSN, targetSchema, pool)
	case "gbase":
		return target.NewGBase(dstDSN, targetSchema, pool)
	case "kingbase":
		return target.NewKingbase(dstDSN, targetSchema, pool)
	case "seabox":
		return target.NewPostgresCompatible(dstDSN, targetSchema, "seabox", pool)
	case "mysql":
		return target.NewMySQLContext(ctx, dstDSN, targetSchema, pool)
	case "xugu":
		if err := validateXuguConnection(dstConn); err != nil {
			return nil, err
		}
		return target.NewXuguWriter(dstDSN, targetSchema, pool)
	case "oscar":
		return target.NewOscar(dstDSN, dstConn.Username, dstConn.Password, targetSchema, pool)
	default: // postgres
		return target.NewPostgres(dstDSN, targetSchema, pool)
	}
}

func isSQLMigrationPair(src, dst string) bool {
	return dst != "mongodb" && dst != "gbase8a" && isSupportedPair(src, dst)
}

// isSupportedPair 校验源→目标迁移组合是否受支持
func isSupportedPair(srcType, dstType string) bool {
	for _, p := range supportedPairs {
		if p.Source == srcType && p.Target == dstType {
			return true
		}
	}
	return false
}

// Keep source selection lists consistent with the migration planner while
// handing the original readers to NewMigrator for execution.
func migrationCatalogReader(ctx context.Context, conn *store.Connection, database, targetType string) (source.Reader, error) {
	reader, err := buildSrcReaderContext(ctx, conn, database, source.ConnPoolConfig{}, targetType)
	if err != nil || !isGBase8aSchemaPair(conn.DBType, targetType) {
		return reader, err
	}
	switch r := reader.(type) {
	case *source.OracleReader:
		return source.NewOracleGBase8aReader(r, false), nil
	case *source.PostgresReader:
		return source.NewPGGBase8aReader(r, false), nil
	}
	return reader, nil
}

// ListConnectionViews 列出源连接指定库下的全部视图名(query 参数 database 可选覆盖默认库)
func ListConnectionViews(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	conn, err := store.GetConnectionOwned(uint(id), middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "connection not found"})
		return
	}
	conn, ok := migrationMetadataConnection(c, conn, true)
	if !ok {
		return
	}
	ctx, targetType := c.Request.Context(), c.Query("target_type")
	if targetType == "" && source.IsPGFamily(conn.DBType) {
		targetType = conn.DBType
	}
	reader, err := migrationCatalogReader(ctx, conn, c.Query("database"), targetType)
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer reader.Close()
	var names []string
	if listing, ok := reader.(interface {
		ListViewNames(context.Context) ([]string, error)
	}); ok && (targetType == "mysql" || isPGFamilyPair(conn.DBType, targetType) ||
		isGBase8aSchemaPair(conn.DBType, targetType) || conn.DBType == "sqlserver" && conn.SelectedSchema != "") {
		names, err = listing.ListViewNames(ctx)
	} else {
		var views []source.ViewInfo
		views, err = reader.GetViews(ctx)
		names = make([]string, 0, len(views))
		for _, view := range views {
			names = append(names, view.ViewName)
		}
	}
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, names)
}

// ListConnectionTables 列出源连接指定库下的全部表名(query 参数 database 可选覆盖默认库)
func ListConnectionTables(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	conn, err := store.GetConnectionOwned(uint(id), middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "connection not found"})
		return
	}
	conn, ok := migrationMetadataConnection(c, conn, true)
	if !ok {
		return
	}
	if conn.DBType == "mongodb" {
		listMongoCollections(c, conn)
		return
	}
	ctx, targetType := c.Request.Context(), c.Query("target_type")
	if targetType == "" && source.IsPGFamily(conn.DBType) {
		targetType = conn.DBType
	}
	reader, err := migrationCatalogReader(ctx, conn, c.Query("database"), targetType)
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer reader.Close()
	var tables []string
	if pg, ok := reader.(*source.PostgresReader); ok && isPGFamilyPair(conn.DBType, targetType) {
		tables, err = pg.ListPGFamilyTables(ctx, nil)
		if err == nil && len(tables) > 0 {
			var roots map[string]string
			roots, err = pg.PartitionRootsForTables(ctx, tables)
			tables = slices.DeleteFunc(tables, func(name string) bool { return roots[name] != "" && roots[name] != name })
		}
	} else {
		tables, err = reader.ListTables(ctx)
	}
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, tables)
}

type migrateViewsRequest struct {
	Scope                *migrationSelection                   `json:"scope,omitempty"`
	GBase8aDistributions map[string]target.GBase8aDistribution `json:"gbase8a_distributions" binding:"isdefault"`

	RestrictTableDrop       bool                                 `json:"restrict_table_drop" binding:"isdefault"`
	CharLengthMultiplier    *float64                             `json:"char_length_multiplier" binding:"isdefault"`
	ScaleFixedChar          bool                                 `json:"scale_fixed_char" binding:"isdefault"`
	OracleReadStrategy      string                               `json:"oracle_read_strategy" binding:"isdefault"`
	CreateMissingOnly       bool                                 `json:"create_missing_only"`
	PGMySQLNumericOverrides []datamigrate.PGMySQLNumericOverride `json:"pg_mysql_numeric_overrides"`
	ValidateData            bool                                 `json:"validate_data"`
	ExcludedObjects         []datamigrate.ObjectRef              `json:"excluded_objects"`
	SrcConnID               uint                                 `json:"src_conn_id" binding:"required"`
	DstConnID               uint                                 `json:"dst_conn_id" binding:"required"`
	ViewNames               []string                             `json:"view_names" binding:"required,min=1"`
	SrcDatabase             string                               `json:"src_database"`
	TargetSchema            string                               `json:"target_schema"`
	LowerCaseNames          bool                                 `json:"lower_case_names"`
	ChangeOwner             *bool                                `json:"change_owner"` // nil: 异构迁移至 PG 兼容目标默认开启，PG 互迁默认关闭
	StripViewSchemas        string                               `json:"strip_view_schemas"`
}

// MigrateViews 按所选视图名同步批量在目标库创建视图,返回每个视图的结果
func MigrateViews(c *gin.Context) {
	var req migrateViewsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateDataValidationMode("schema_only", req.ValidateData); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	srcConn, err := store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "源库连接不存在"})
		return
	}
	dstConn, err := store.GetConnectionOwned(req.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标库连接不存在"})
		return
	}
	srcConn, dstConn, err = req.Scope.resolve(srcConn, dstConn, req.SrcDatabase, req.TargetSchema)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if dstConn.DBType == "gbase8a" && len(req.ExcludedObjects) != 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "GBase 8a 请直接选择要迁移的对象"})
		return
	}
	if !isSupportedPair(srcConn.DBType, dstConn.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("不支持 %s → %s 的数据迁移", srcConn.DBType, dstConn.DBType),
		})
		return
	}

	if isMySQLNativePair(srcConn.DBType, dstConn.DBType) || dstConn.DBType == "gbase8a" {
		if err := validateMySQLViewNames(req.ViewNames); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if err := validateViewMigration(srcConn.DBType, dstConn.DBType); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validatePGMySQLMigrationOptions(srcConn.DBType, dstConn.DBType, "schema_only", req.CreateMissingOnly, false, req.PGMySQLNumericOverrides); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if dstConn.DBType == "oracle" {
		req.LowerCaseNames = false
	}
	changeOwner := migrationChangeOwner(srcConn.DBType, dstConn.DBType, req.ChangeOwner)
	changeOwner, _ = resolveOwnerAndDistribution(srcConn.DBType, dstConn.DBType, changeOwner, false)
	reader, err := buildSrcReaderContext(c.Request.Context(), srcConn, req.SrcDatabase, source.ConnPoolConfig{}, dstConn.DBType)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("连接源库失败: %v", err)})
		return
	}
	defer reader.Close()

	writer, writerErr := buildDstWriterContext(c.Request.Context(), dstConn, req.TargetSchema, target.ConnPoolConfig{}, srcConn.DBType)
	if writerErr != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("连接目标库失败: %v", writerErr)})
		return
	}
	defer writer.Close()

	ctx := c.Request.Context()
	if req.TargetSchema != "" {
		exists, err := writer.SchemaExists(ctx, req.TargetSchema)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("检查目标 Schema 失败: %v", err)})
			return
		}
		if !exists {
			c.JSON(http.StatusBadRequest, gin.H{
				"error": fmt.Sprintf("目标 Schema '%s' 不存在，请先在目标数据库中创建该 Schema", req.TargetSchema),
			})
			return
		}
	}

	if isPGXuguPair(srcConn.DBType, dstConn.DBType) || isPGFamilyPair(srcConn.DBType, dstConn.DBType) || dstConn.DBType == "gbase8a" {
		req.StripViewSchemas = ""
	}
	var stripSchemas []string
	for _, s := range strings.Split(req.StripViewSchemas, ",") {
		if t := strings.TrimSpace(s); t != "" {
			stripSchemas = append(stripSchemas, t)
		}
	}

	// 同步执行:用本地 Job(不注册 Registry),后台 drain 日志避免写阻塞
	job := &datamigrate.Job{LogCh: make(chan string, 512)}
	done := make(chan struct{})
	go func() {
		for range job.LogCh {
		}
		close(done)
	}()
	defer func() { close(job.LogCh); <-done }()

	cfg := datamigrate.Config{
		CreateMissingOnly:       req.CreateMissingOnly,
		PGMySQLNumericOverrides: req.PGMySQLNumericOverrides,
		ExcludedObjects:         req.ExcludedObjects,
		Mode:                    "all",
		LowerCaseNames:          req.LowerCaseNames,
		TargetSchema:            req.TargetSchema,
		ChangeOwner:             changeOwner,
		TargetDBType:            dstConn.DBType,
		StripViewSchemas:        stripSchemas,
	}
	runSelectedViewJob(c, reader, writer, job, srcConn, dstConn, cfg, req)
}

func runSelectedViewJob(c *gin.Context, reader source.Reader, writer target.Writer, job *datamigrate.Job, srcConn, dstConn *store.Connection, cfg datamigrate.Config, req migrateViewsRequest) {
	ctx := c.Request.Context()
	cfg.ViewNames = slices.Clone(req.ViewNames)
	cfg.Content = "schema_only"
	dbJob := &store.DataMigrationJob{
		MySQLNative: isMySQLNativePair(srcConn.DBType, dstConn.DBType),
		OwnerID:     middleware.GetCurrentUserID(c), JobID: uuid.NewString(), Status: "running",
		SrcConnID: srcConn.ID, DstConnID: dstConn.ID, SrcDBType: srcConn.DBType, DstDBType: dstConn.DBType,
		MigrateMode: cfg.Mode, MigrateContent: cfg.Content, MigrateObjects: "views", LowerCaseNames: cfg.LowerCaseNames, ChangeOwner: cfg.ChangeOwner, DstSchema: cfg.TargetSchema,
		SrcConnName: srcConn.Name, SrcConnHost: srcConn.Host, SrcConnPort: srcConn.Port, SrcConnDatabase: srcConn.Database, SrcConnUsername: srcConn.Username,
		DstConnName: dstConn.Name, DstConnHost: dstConn.Host, DstConnPort: dstConn.Port, DstConnDatabase: dstConn.Database, DstConnUsername: dstConn.Username,
	}
	if isMySQLNativePair(srcConn.DBType, dstConn.DBType) || dstConn.DBType == "gbase8a" {
		dbJob.TableFilter = strings.Join(req.ViewNames, ",")
	}
	sourceSchema := resolvedMigrationSourceScope(reader, srcConn.DBType, dstConn.DBType, req.SrcDatabase)
	migrationSourceLocation(dbJob, srcConn, sourceSchema)
	recordMigrationScope(dbJob, srcConn, dstConn)
	if err := store.CreateDataMigrationJob(dbJob); err != nil {
		repairError(c, err)
		return
	}
	ctx, finishMetrics := datamigrate.TrackMetrics(ctx, dbJob.JobID, dbJob.OwnerID, "data")
	defer finishMetrics()
	release, err := prepareMigrationRepair(ctx, dbJob, srcConn, dstConn, sourceSchema, &cfg, writer)
	if err != nil {
		updateJobStatus(ctx, dbJob, "failed", err.Error())
		repairError(c, err)
		return
	}
	defer release()
	report, results := datamigrate.NewMigrator(reader, writer, job, cfg).RunSelectedViews(ctx)
	status := "done"
	if ctx.Err() != nil {
		status = "cancelled"
	} else if report.HasFailures() {
		status = "failed"
	}
	payload, err := json.Marshal(report)
	if err == nil {
		err = store.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&store.DataMigrationReport{JobID: dbJob.JobID, ReportJSON: string(payload)}).Error; err != nil {
				return err
			}
			return tx.Model(dbJob).Updates(map[string]any{
				"status": status, "finished_at": time.Now(),
				"estimated_transfer_bytes": datamigrate.MetricsFromContext(ctx).EstimatedTransferBytes(),
			}).Error
		})
	}
	if err != nil {
		updateJobStatus(ctx, dbJob, "failed", err.Error())
		repairError(c, err)
		return
	}
	response := gin.H{"results": results, "job_id": dbJob.JobID}
	if report.CompatibilityFunctions != nil {
		response["compatibility_functions"] = report.CompatibilityFunctions
	}
	c.JSON(http.StatusOK, response)
}

// CancelDataMigration 取消运行中的迁移任务
func CancelDataMigration(c *gin.Context) {
	jobID := c.Param("jobID")
	// 归属校验：普通用户只能取消自己的任务
	dbJob, err := store.GetDataMigrationJob(jobID)
	if err != nil || dbJob == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已完成"})
		return
	}
	if !middleware.IsAdmin(c) && dbJob.OwnerID != middleware.GetCurrentUserID(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已完成"})
		return
	}
	job := datamigrate.Registry.Get(jobID)
	if job == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已完成"})
		return
	}
	job.Cancel()
	c.JSON(http.StatusOK, gin.H{"message": "已发送取消信号"})
}

// ListDataMigrationJobs 返回历史任务列表（含连接快照信息）
func ListDataMigrationJobs(c *gin.Context) {
	filter, err := parseJobListFilter(c, dataMigrationListStatuses, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	jobs, err := store.QueryDataMigrationJobsWithConn(middleware.GetCurrentUserID(c), middleware.IsAdmin(c), filter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, jobs)
}

// GetDataMigrationJobDetail returns one owned task with its frozen connection snapshots.
func GetDataMigrationJobDetail(c *gin.Context) {
	jobID := c.Param("jobID")
	owner, admin := middleware.GetCurrentUserID(c), middleware.IsAdmin(c)
	job, err := store.GetDataMigrationJob(jobID)
	if err != nil || job == nil || (!admin && job.OwnerID != owner) {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	detail, err := store.GetDataMigrationJobWithConn(jobID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// Older jobs may only have a dashboard total. Missing metrics must not
	// prevent viewing the job or turn an unknown total into zero.
	if detail.EstimatedTransferBytes == nil && detail.Status != "running" {
		if total, err := store.LoadTaskTransfer(owner, admin, jobID); err == nil && total != nil {
			detail.EstimatedTransferBytes = &total.Bytes
		}
	}
	c.JSON(http.StatusOK, detail)
}

func ownedMigrationReportJob(c *gin.Context) *store.DataMigrationJob {
	dbJob, err := store.GetDataMigrationJob(c.Param("jobID"))
	if err != nil || dbJob == nil || (!middleware.IsAdmin(c) && dbJob.OwnerID != middleware.GetCurrentUserID(c)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "报告不存在"})
		return nil
	}
	return dbJob
}

// GetDataMigrationReport 返回指定任务的迁移报告 JSON
func GetDataMigrationReport(c *gin.Context) {
	dbJob := ownedMigrationReportJob(c)
	if dbJob == nil {
		return
	}
	r, err := store.GetDataMigrationReport(dbJob.JobID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "报告不存在"})
		return
	}
	body, err := enrichAutoRepairSourceTypes([]byte(r.ReportJSON))
	if err == nil && dbJob.SrcDBType == "mysql" && dbJob.DstDBType == "dameng" {
		body, err = enrichMySQLDamengLongRowReport(body, dbJob.DstSchema)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "报告格式错误"})
		return
	}
	if dbJob.SrcDBType == "oracle" && dbJob.DstDBType == "dameng" {
		body, err = enrichOracleDamengTriggerReport(body)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "报告格式错误"})
			return
		}
		c.Data(http.StatusOK, "application/json", body)
		return
	}
	if dbJob.SrcDBType == "oracle" && dbJob.DstDBType == "mysql" {
		body, err = enrichOracleMySQLTriggerReport(body)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "报告格式错误"})
			return
		}
	}
	c.Data(http.StatusOK, "application/json", body)
}

func isCrossOraclePair(src, dst string) bool {
	return dst == "oracle" && (src == "dameng" || src == "sqlserver")
}
