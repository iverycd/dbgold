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
	src, dst, err = req.Scope.resolve(src, dst, req.SrcDatabase, req.TargetSchema)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateMigrationPreview(&req, src, dst); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if dst.DBType == "mongodb" {
		preflightMongoTask(c, src, dst, req)
		return
	}
	status, err := withMigrationPreview(c.Request.Context(), middleware.GetCurrentUserID(c), src, dst, req, func(ctx context.Context, m *datamigrate.Migrator) {
		if src.DBType == "mysql" && source.IsPGFamily(dst.DBType) && c.NegotiateFormat("application/json", "application/x-ndjson") == "application/x-ndjson" {
			streamPartitionPreflight(c, m.PreflightPartitionsWithProgress)
			return
		}
		result := m.PreviewMigration(ctx, nil)
		if p, ok := result.(*datamigrate.PartitionPreflight); ok {
			c.JSON(http.StatusOK, gin.H{"ready": p.Ready, "partition_preflight": p})
			return
		}
		c.JSON(http.StatusOK, result)
	})
	if err != nil {
		c.JSON(status, gin.H{"error": err.Error()})
	}
}

// Manual checks and standalone assessments resolve exactly the same migration
// settings. Neither path accepts executable plans or submits a migration job.
func validateMigrationPreview(req *startDataMigrationRequest, src, dst *store.Connection) error {
	native := isDamengNativePair(src.DBType, dst.DBType)
	if !isSupportedPair(src.DBType, dst.DBType) {
		return errors.New("不支持的源库与目标库迁移组合")
	}
	if err := req.resolveMigrationOptions(src.DBType, dst.DBType, true); err != nil {
		return err
	}
	if err := req.resolveMongoOptions(src, dst); err != nil {
		return err
	}
	if dst.DBType == "mongodb" {
		return nil
	}
	if err := validateObjectMigrationOptions(src.DBType, dst.DBType, req.MigrateObjects); err != nil {
		return err
	}
	if len(req.MigrateObjects) > 0 && len(req.ViewNames) > 0 {
		return errors.New("对象和视图模式不能同时选择")
	}
	content := req.MigrateContent
	if len(req.MigrateObjects) > 0 || len(req.ViewNames) > 0 {
		content = "schema_only"
	}
	if err := req.resolveCopyStrategies(src.DBType, dst.DBType, content); err != nil {
		return err
	}
	if err := validatePGMySQLMigrationOptions(src.DBType, dst.DBType, content, req.CreateMissingOnly, req.OverwriteExisting, req.PGMySQLNumericOverrides); err != nil {
		return err
	}
	if req.CreateMissingOnly && len(req.MigrateObjects) > 0 {
		return errors.New("仅创建缺失对象适用于表或视图迁移")
	}
	if dst.DBType == "xugu" && req.MigrateTriggers != nil && *req.MigrateTriggers {
		return errors.New("虚谷目标暂不支持触发器迁移")
	}
	if native {
		if len(req.MigrateObjects) > 0 || len(req.TableNames) > 0 || len(req.ViewNames) > 0 {
			return errors.New("达梦同库迁移仅支持整个 Schema 的全部对象和数据")
		}
		if err := normalizeDamengNativeRequest(req); err != nil {
			return err
		}
	}
	if len(req.ViewNames) > 0 {
		if err := validateViewMigration(src.DBType, dst.DBType); err != nil {
			return err
		}
	}
	if isOscarDamengPair(src.DBType, dst.DBType) {
		normalizeOscarDamengRequest(req)
	}
	return nil
}

func withMigrationPreview(ctx context.Context, owner uint, src, dst *store.Connection, req startDataMigrationRequest, inspect func(context.Context, *datamigrate.Migrator)) (int, error) {
	reader, err := buildSrcReaderContext(ctx, src, req.SrcDatabase, source.ConnPoolConfig{}, dst.DBType)
	if err != nil {
		return http.StatusBadGateway, err
	}
	defer reader.Close()
	writer, err := buildDstWriterContext(ctx, dst, req.TargetSchema, target.ConnPoolConfig{}, src.DBType)
	if err != nil {
		return http.StatusBadGateway, err
	}
	defer writer.Close()
	cfg := datamigrate.Config{
		DamengWriteStrategy:     req.DamengWriteStrategy,
		MySQLReadStrategy:       req.MySQLReadStrategy,
		OracleReadStrategy:      req.OracleReadStrategy,
		MigrateTriggers:         resolveTriggerMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateTriggers),
		MigrateRoutines:         resolveRoutineMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateRoutines),
		RoutineNames:            req.RoutineNames,
		GBase8aDistributions:    req.GBase8aDistributions,
		OverwriteExisting:       req.OverwriteExisting,
		RestrictTableDrop:       req.RestrictTableDrop,
		Mode:                    req.MigrateMode,
		Filter:                  req.TableFilter,
		Content:                 req.MigrateContent,
		TargetSchema:            req.TargetSchema,
		TargetDBType:            dst.DBType,
		LowerCaseNames:          req.LowerCaseNames,
		CharInLength:            req.CharInLength,
		UseNvarchar2:            req.UseNvarchar2,
		CharLengthMultiplier:    effectiveCharLengthMultiplier(req.CharLengthMultiplier),
		ScaleFixedChar:          req.ScaleFixedChar,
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
	if isPGFamilyPair(src.DBType, dst.DBType) || dst.DBType == "gbase8a" {
		schema, err := target.ResolveRepairSchema(ctx, writer)
		if err != nil {
			return http.StatusBadGateway, err
		}
		cfg.TargetSchema = schema
		cfg.PGFamilySameEndpoint = pgFamilySameEndpoint(src, dst)
	}
	if dst.DBType == "oracle" && (source.IsPGFamily(src.DBType) || src.DBType == "dameng" || src.DBType == "sqlserver") || src.DBType == "dameng" && dst.DBType == "sqlserver" {
		schema, e := target.ResolveRepairSchema(ctx, writer)
		if e != nil {
			return http.StatusBadGateway, e
		}
		ctx, e = withPGOracleMigrationEvidence(ctx, owner, src, dst, resolvedMigrationSourceScope(reader, src.DBType, dst.DBType, req.SrcDatabase), schema)
		if e != nil {
			return http.StatusInternalServerError, e
		}
	}
	m := datamigrate.NewMigrator(reader, writer, &datamigrate.Job{LogCh: make(chan string, 16)}, cfg)
	inspect(ctx, m)
	return http.StatusOK, nil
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
