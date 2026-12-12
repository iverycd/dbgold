package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

func validatePGMySQLMigrationOptions(src, dst, content string, createMissingOnly, overwrite bool, overrides []datamigrate.PGMySQLNumericOverride) error {
	if !createMissingOnly && len(overrides) == 0 {
		return nil
	}
	if !source.IsPGFamily(src) || dst != "mysql" {
		return errors.New("仅 PG 系 → MySQL 支持这些迁移选项")
	}
	if createMissingOnly && (overwrite || content == "data_only") {
		return errors.New("仅创建缺失对象不能与覆盖或仅迁移数据同时使用")
	}
	return datamigrate.ValidatePGMySQLNumericOverrides(overrides)
}

func encodeExcludedObjects(objects []datamigrate.ObjectRef) string {
	if len(objects) == 0 {
		return ""
	}
	b, _ := json.Marshal(objects)
	return string(b)
}

// Both endpoints must recognize object and view selections. Ignoring them
// on a MongoDB start could accidentally widen a request to every table.
type preflightDataMigrationRequest = startDataMigrationRequest

// PreflightDataMigration is observational. Run performs the same checks again;
// clients cannot supply a pre-approved DDL plan or bypass startup validation.
func PreflightDataMigration(c *gin.Context) {
	var req preflightDataMigrationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	src, err := store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "源库连接不存在"})
		return
	}
	dst, err := store.GetConnectionOwned(req.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "目标库连接不存在"})
		return
	}
	native := isDamengNativePair(src.DBType, dst.DBType)
	if !isSupportedPair(src.DBType, dst.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "不支持的源库与目标库迁移组合"})
		return
	}
	if err := req.resolveMigrationOptions(src.DBType, dst.DBType, true); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := req.resolveMongoOptions(src, dst); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if dst.DBType == "mongodb" {
		preflightMongoTask(c, src, dst, req)
		return
	}
	if err := validateObjectMigrationOptions(src.DBType, dst.DBType, req.MigrateObjects); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(req.MigrateObjects) > 0 && len(req.ViewNames) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "对象和视图模式不能同时选择"})
		return
	}
	content := req.MigrateContent
	if len(req.MigrateObjects) > 0 || len(req.ViewNames) > 0 {
		content = "schema_only"
	}
	if err := req.resolveCopyStrategies(src.DBType, dst.DBType, content); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validatePGMySQLMigrationOptions(src.DBType, dst.DBType, content, req.CreateMissingOnly, req.OverwriteExisting, req.PGMySQLNumericOverrides); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.CreateMissingOnly && len(req.MigrateObjects) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅创建缺失对象适用于表或视图迁移"})
		return
	}
	if dst.DBType == "xugu" && req.MigrateTriggers != nil && *req.MigrateTriggers {
		c.JSON(http.StatusBadRequest, gin.H{"error": "虚谷目标暂不支持触发器迁移"})
		return
	}
	if native {
		if len(req.MigrateObjects) > 0 || len(req.TableNames) > 0 || len(req.ViewNames) > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "达梦同库迁移仅支持整个 Schema 的全部对象和数据"})
			return
		}
		if err := normalizeDamengNativeRequest(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if len(req.ViewNames) > 0 {
		if err := validateViewMigration(src.DBType, dst.DBType); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if isOscarDamengPair(src.DBType, dst.DBType) {
		normalizeOscarDamengRequest(&req)
	}
	reader, err := buildSrcReaderContext(c.Request.Context(), src, req.SrcDatabase, source.ConnPoolConfig{}, dst.DBType)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer reader.Close()
	writer, err := buildDstWriter(dst, req.TargetSchema, target.ConnPoolConfig{}, src.DBType)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer writer.Close()
	cfg := datamigrate.Config{
		DamengWriteStrategy:     req.DamengWriteStrategy,
		MySQLReadStrategy:       req.MySQLReadStrategy,
		MigrateTriggers:         resolveTriggerMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateTriggers),
		MigrateRoutines:         resolveRoutineMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateRoutines),
		RoutineNames:            req.RoutineNames,
		OverwriteExisting:       req.OverwriteExisting,
		Mode:                    req.MigrateMode,
		Filter:                  req.TableFilter,
		Content:                 req.MigrateContent,
		TargetSchema:            req.TargetSchema,
		TargetDBType:            dst.DBType,
		LowerCaseNames:          req.LowerCaseNames,
		CharInLength:            req.CharInLength,
		UseNvarchar2:            req.UseNvarchar2,
		ChangeOwner:             migrationChangeOwner(src.DBType, dst.DBType, req.ChangeOwner),
		Distributed:             req.Distributed,
		PageSize:                req.PageSize,
		MaxParallel:             req.MaxParallel,
		IntraTableParallel:      req.IntraTableParallel,
		ValidateData:            req.ValidateData,
		ExcludedObjects:         req.ExcludedObjects,
		CreateMissingOnly:       req.CreateMissingOnly,
		PGMySQLNumericOverrides: req.PGMySQLNumericOverrides,
		Objects:                 req.MigrateObjects,
		TableNames:              req.TableNames,
		ViewNames:               req.ViewNames,
	}
	if (src.DBType == "sqlserver" || src.DBType == "mysql") && dst.DBType == "mysql" && len(req.ViewNames) > 0 {
		for _, raw := range strings.Split(req.StripViewSchemas, ",") {
			if name := strings.TrimSpace(raw); name != "" {
				cfg.StripViewSchemas = append(cfg.StripViewSchemas, name)
			}
		}
	}
	cfg.ChangeOwner, cfg.Distributed = resolveOwnerAndDistribution(src.DBType, dst.DBType, cfg.ChangeOwner, cfg.Distributed)
	if isPGFamilyPair(src.DBType, dst.DBType) {
		schema, err := target.ResolveRepairSchema(c.Request.Context(), writer)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		cfg.TargetSchema = schema
		cfg.PGFamilySameEndpoint = pgFamilySameEndpoint(src, dst)
	}
	m := datamigrate.NewMigrator(reader, writer, &datamigrate.Job{LogCh: make(chan string, 16)}, cfg)
	if isPGFamilyPair(src.DBType, dst.DBType) {
		c.JSON(http.StatusOK, m.PreflightPGFamily(c.Request.Context()))
		return
	}
	if (src.DBType == "dameng" && (dst.DBType == "oracle" || dst.DBType == "sqlserver")) || src.DBType == "sqlserver" && dst.DBType == "oracle" {
		schema, e := target.ResolveRepairSchema(c.Request.Context(), writer)
		if e != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": e.Error()})
			return
		}
		ctx, e := withCrossOracleMigrationEvidence(c.Request.Context(), middleware.GetCurrentUserID(c), src, dst, resolvedMigrationSourceScope(reader, src.DBType, dst.DBType, req.SrcDatabase), schema)
		if e != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": e.Error()})
			return
		}
		c.JSON(http.StatusOK, m.PreflightCrossMigration(ctx))
		return
	}
	if native {
		c.JSON(http.StatusOK, m.PreflightDamengNative(c.Request.Context()))
		return
	}
	if source.IsPGFamily(src.DBType) && dst.DBType == "mysql" {
		c.JSON(http.StatusOK, m.PreflightPGMySQL(c.Request.Context()))
		return
	}
	if source.IsPGFamily(src.DBType) && dst.DBType == "oracle" {
		schema, err := target.ResolveRepairSchema(c.Request.Context(), writer)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		ctx, err := withPGOracleMigrationEvidence(c.Request.Context(), middleware.GetCurrentUserID(c), src, dst, req.SrcDatabase, schema)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, m.PreflightPGOracle(ctx))
		return
	}
	if src.DBType == "mysql" && source.IsPGFamily(dst.DBType) && c.NegotiateFormat("application/json", "application/x-ndjson") == "application/x-ndjson" {
		streamPartitionPreflight(c, m.PreflightPartitionsWithProgress)
		return
	}
	p := m.PreflightPartitions(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{"ready": p.Ready, "partition_preflight": p})
}

func streamPartitionPreflight(c *gin.Context, check func(context.Context, func(datamigrate.PartitionCheckProgress)) *datamigrate.PartitionPreflight) {
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	c.Header("Content-Type", "application/x-ndjson")
	c.Header("Cache-Control", "no-store")
	c.Header("X-Accel-Buffering", "no")
	encoder := json.NewEncoder(c.Writer)
	send := func(frame gin.H) {
		if ctx.Err() != nil {
			return
		}
		if err := encoder.Encode(frame); err != nil {
			cancel()
			return
		}
		c.Writer.Flush()
	}
	p := check(ctx, func(progress datamigrate.PartitionCheckProgress) {
		send(gin.H{"type": "progress", "progress": progress})
	})
	send(gin.H{"type": "result", "ready": p.Ready, "partition_preflight": p})
}
