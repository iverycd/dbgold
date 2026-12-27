package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func repairJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func repairError(c *gin.Context, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, store.ErrRepairConflict) {
		code = http.StatusConflict
	}
	c.JSON(code, gin.H{"error": err.Error()})
}
func ownedRepairJob(c *gin.Context, write bool) (*store.DataMigrationJob, bool) {
	return ownedRepairJobWithXuguDDL(c, write, false)
}

func ownedRepairJobWithXuguDDL(c *gin.Context, write, allowXuguDDL bool) (*store.DataMigrationJob, bool) {
	j, e := store.GetDataMigrationJob(c.Param("jobID"))
	if e != nil || (!middleware.IsAdmin(c) && j.OwnerID != middleware.GetCurrentUserID(c)) {
		c.JSON(404, gin.H{"error": "任务不存在"})
		return nil, false
	}
	if j.DstDBType == "gbase8a" {
		repairError(c, fmt.Errorf("GBase 8a 任务暂不支持 SQL 修复"))
		return nil, false
	}
	if j.DstDBType == "mongodb" {
		repairError(c, fmt.Errorf("MongoDB 任务不支持 SQL 修复"))
		return nil, false
	}
	if write && j.DstDBType == "xugu" && !(allowXuguDDL && j.SrcDBType == "mysql") {
		repairError(c, fmt.Errorf("虚谷目前仅支持 MySQL 迁移任务的手工对象 DDL 修复"))
		return nil, false
	}
	if write && j.Status == "running" {
		repairError(c, fmt.Errorf("原迁移仍在运行，暂不能修复"))
		return nil, false
	}
	return j, true
}
func connectionFingerprint(c *store.Connection) string {
	return repair.Hash([]any{c.DBType, strings.ToLower(c.Host), c.Port, c.Database, c.Username})
}
func migrationScope(c *store.Connection, schema string) string {
	family := c.DBType
	database := c.Database
	// A selected MySQL schema overrides the DSN database. Connections with
	// different defaults must still serialize writes to the same destination.
	if (family == "mysql" || family == "gbase8a") && schema != "" {
		database = schema
	}
	if source.IsPGFamily(family) {
		family = "postgres"
	}
	if family == "xugu" || family == "gbase8a" {
		// With a case-insensitive catalog, callers can spell the same
		// namespace differently. Serialize those jobs on one lock.
		database, schema = strings.ToLower(database), strings.ToLower(schema)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addresses, _ := net.DefaultResolver.LookupIPAddr(ctx, c.Host)
	return repair.Hash([]any{family, canonicalMigrationHost(c.Host, addresses), c.Port, database, schema})
}
func canonicalMigrationHost(host string, addresses []net.IPAddr) string {
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		addresses = []net.IPAddr{{IP: ip}}
	}
	unique := map[string]bool{}
	for _, a := range addresses {
		if a.IP.IsLoopback() {
			unique["loopback"] = true
		} else {
			unique[a.IP.String()] = true
		}
	}
	if len(unique) == 0 {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if host == "localhost" {
			return "loopback"
		}
		return host
	}
	values := make([]string, 0, len(unique))
	for value := range unique {
		values = append(values, value)
	}
	sort.Strings(values)
	return strings.Join(values, ",")
}
func migrationSourceLocation(j *store.DataMigrationJob, c *store.Connection, override string) {
	j.SourceDatabase = c.Database
	j.SourceConnectionDatabase = c.Database
	if c.SavedConnection != nil || c.SelectedSchema != "" {
		// Readers may report either the database or the schema as the legacy
		// override. Keep both explicit values, including the case of the owner.
		j.SourceSchema = c.SelectedSchema
		return
	}
	if source.IsPGFamily(c.DBType) {
		j.SourceSchema = override
		if j.SourceSchema == "" {
			j.SourceSchema = "public"
		}
	} else if c.DBType == "oscar" {
		j.SourceSchema = override
	} else if c.DBType == "oracle" && j.DstDBType == "sqlserver" {
		j.SourceSchema = override
	} else if c.DBType == "oracle" && j.DstDBType == "gbase8a" {
		j.SourceSchema = override
		if override == "" {
			j.SourceSchema = strings.ToUpper(c.Username)
		}
	} else if c.DBType == "oracle" || c.DBType == "dameng" {
		j.SourceSchema = c.Database
		if override != "" {
			j.SourceSchema = override
		}
		// Match the effective owner used by the existing Reader constructors.
		if c.DBType == "oracle" || !isDamengNativePair(c.DBType, j.DstDBType) {
			j.SourceSchema = strings.ToUpper(j.SourceSchema)
		}
	} else if override != "" {
		j.SourceDatabase = override
	}
	if c.DBType == "sqlserver" && j.DstDBType == "dameng" {
		j.SourceSchema = "dbo"
	}
}
func sourceOverride(b *store.MigrationRepairBinding, typ string) string {
	if source.IsPGFamily(typ) || typ == "oracle" || typ == "dameng" || typ == "oscar" {
		return b.SourceSchema
	}
	return b.SourceDatabase
}

// Recover only the frozen source scope; the selected connection's default must
// never replace the owner used by the original migration.
func fillRepairSourceSchema(j *store.DataMigrationJob, b *store.MigrationRepairBinding) {
	if b.SourceSchema != "" {
		return
	}
	b.SourceSchema = j.SourceSchema
	if b.SourceSchema == "" && j.RepairConfigJSON == "" && j.SrcDBType == "dameng" {
		// Legacy Dameng snapshots stored the effective owner in SrcConnDatabase.
		b.SourceSchema = strings.ToUpper(j.SrcConnDatabase)
	}
}

func initialRepairBinding(j *store.DataMigrationJob, cfgJSON string, legacy bool) *store.MigrationRepairBinding {
	schema := j.SourceSchema
	if !legacy && schema == "" && source.IsPGFamily(j.SrcDBType) {
		schema = "public"
	}
	b := &store.MigrationRepairBinding{JobID: j.JobID, SrcConnID: j.SrcConnID, DstConnID: j.DstConnID, SourceDatabase: j.SourceDatabase, SourceSchema: schema, TargetSchema: j.DstSchema, ConfigJSON: cfgJSON, Configured: cfgJSON != "", Legacy: legacy, Version: 1}
	fillRepairSourceSchema(j, b)
	return b
}
func persistMigrationManifest(j *store.DataMigrationJob, src, dst *store.Connection, m datamigrate.RepairManifest) error {
	cfg := m.Config
	cfg.RepairSink = nil
	cfg.RepairObjectSink = nil
	cfg.CaptureRepair = false
	b := initialRepairBinding(j, repairJSON(cfg), false)
	b.SourceFingerprint = connectionFingerprint(src)
	b.TargetFingerprint = connectionFingerprint(dst)
	b.TargetSchema = cfg.TargetSchema
	rows := make([]store.MigrationRepairObject, 0, len(m.Objects))
	for _, o := range m.Objects {
		rows = append(rows, store.MigrationRepairObject{JobID: j.JobID, ObjectID: o.ID, ObjectJSON: repairJSON(o), Version: 1})
	}
	return store.DB.Transaction(func(tx *gorm.DB) error {
		if e := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "job_id"}}, DoUpdates: clause.AssignmentColumns([]string{"config_json", "target_schema"})}).Create(b).Error; e != nil {
			return e
		}
		if len(rows) == 0 {
			return nil
		}
		// Five bound columns per row keep each batch below the conservative
		// SQLite limit of 999. Conflicts preserve the row ID and draft version.
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "job_id"}, {Name: "object_id"}}, DoUpdates: clause.AssignmentColumns([]string{"object_json", "updated_at"})}).CreateInBatches(&rows, 100).Error
	})
}

// Progress updates persist only the changed object. Binding/configuration and
// the complete inventory are saved by the initial and final manifest writes.
func persistMigrationRepairObject(jobID string, o repair.Object) error {
	return upsertMigrationRepairObject(store.DB, jobID, o)
}

func upsertMigrationRepairObject(db *gorm.DB, jobID string, o repair.Object) error {
	row := store.MigrationRepairObject{JobID: jobID, ObjectID: o.ID, ObjectJSON: repairJSON(o), Version: 1}
	return db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "job_id"}, {Name: "object_id"}}, DoUpdates: clause.AssignmentColumns([]string{"object_json", "updated_at"})}).Create(&row).Error
}

func ensureRepairLedger(j *store.DataMigrationJob) error {
	if _, e := store.GetMigrationRepairBinding(j.JobID); e == nil {
		return nil
	} else if !errors.Is(e, gorm.ErrRecordNotFound) {
		return e
	}
	r, e := store.GetDataMigrationReport(j.JobID)
	if e != nil {
		return fmt.Errorf("此任务没有可恢复的迁移报告")
	}
	var report datamigrate.MigrationReport
	if e = json.Unmarshal([]byte(r.ReportJSON), &report); e != nil {
		return e
	}
	objects := datamigrate.LegacyRepairObjects(report, j.DstSchema)
	cfg := j.RepairConfigJSON
	legacy := true
	if report.RepairManifest != nil {
		objects = report.RepairManifest.Objects
		reportConfig := report.RepairManifest.Config
		reportConfig.RepairSink = nil
		reportConfig.RepairObjectSink = nil
		cfg = repairJSON(reportConfig)
		legacy = false
	}
	datamigrate.EnrichRepairReferences(objects, report)
	b := initialRepairBinding(j, cfg, legacy)
	rows := make([]store.MigrationRepairObject, 0, len(objects))
	for _, o := range objects {
		o.NormalizeLegacyExecution()
		rows = append(rows, store.MigrationRepairObject{JobID: j.JobID, ObjectID: o.ID, ObjectJSON: repairJSON(o), Version: 1})
	}
	return store.SeedMigrationRepairs(b, rows)
}
func repairObjects(jobID string) ([]repair.Object, []store.MigrationRepairObject, error) {
	rows, e := store.ListMigrationRepairObjects(jobID)
	if e != nil {
		return nil, nil, e
	}
	objects := make([]repair.Object, 0, len(rows))
	for _, r := range rows {
		var o repair.Object
		if e = json.Unmarshal([]byte(r.ObjectJSON), &o); e != nil {
			return nil, nil, e
		}
		objects = append(objects, o)
	}
	enrichRepairReferences(jobID, objects)
	return objects, rows, nil
}

func enrichRepairReferences(jobID string, objects []repair.Object) {
	r, err := store.GetDataMigrationReport(jobID)
	if err != nil {
		return
	}
	var report datamigrate.MigrationReport
	if json.Unmarshal([]byte(r.ReportJSON), &report) == nil {
		datamigrate.EnrichRepairReferences(objects, report)
	}
}
func loadRepairObject(c *gin.Context, write bool) (*store.DataMigrationJob, *store.MigrationRepairBinding, *store.MigrationRepairObject, repair.Object, bool) {
	return loadRepairObjectWithXuguDDL(c, write, false)
}

func loadRepairObjectWithXuguDDL(c *gin.Context, write, allowXuguDDL bool) (*store.DataMigrationJob, *store.MigrationRepairBinding, *store.MigrationRepairObject, repair.Object, bool) {
	j, ok := ownedRepairJobWithXuguDDL(c, write, allowXuguDDL)
	if !ok {
		return nil, nil, nil, repair.Object{}, false
	}
	if e := ensureRepairLedger(j); e != nil {
		repairError(c, e)
		return nil, nil, nil, repair.Object{}, false
	}
	b, e := store.GetMigrationRepairBinding(j.JobID)
	if e != nil {
		repairError(c, e)
		return nil, nil, nil, repair.Object{}, false
	}
	fillRepairSourceSchema(j, b)
	row, e := store.GetMigrationRepairObject(j.JobID, c.Param("objectID"))
	if e != nil {
		c.JSON(404, gin.H{"error": "对象不存在"})
		return nil, nil, nil, repair.Object{}, false
	}
	var o repair.Object
	if e = json.Unmarshal([]byte(row.ObjectJSON), &o); e != nil {
		repairError(c, e)
		return nil, nil, nil, repair.Object{}, false
	}
	if write && isPGMySQLRepairJob(j) && legacyPGMySQLSequencePlaceholder(o, row.Version) {
		inventory, rows, err := repairObjects(j.JobID)
		if err == nil {
			var duplicates map[string]struct{}
			duplicates, err = duplicatePGMySQLSequenceRepairs(j, inventory, rows)
			if _, duplicate := duplicates[o.ID]; duplicate {
				err = fmt.Errorf("此序列的自增调整已有成功记录")
			}
		}
		if err != nil {
			repairError(c, err)
			return nil, nil, nil, repair.Object{}, false
		}
	}
	objects := []repair.Object{o}
	enrichRepairReferences(j.JobID, objects)
	return j, b, row, objects[0], true
}
func bindingResponse(b *store.MigrationRepairBinding, j *store.DataMigrationJob) gin.H {
	return gin.H{"src_conn_id": b.SrcConnID, "dst_conn_id": b.DstConnID, "source_database": b.SourceDatabase, "source_schema": b.SourceSchema, "target_schema": b.TargetSchema, "configured": b.Configured, "legacy": b.Legacy, "src_db_type": j.SrcDBType, "dst_db_type": j.DstDBType, "version": b.Version}
}
func ListMigrationRepairs(c *gin.Context) {
	j, ok := ownedRepairJob(c, false)
	if !ok {
		return
	}
	if e := ensureRepairLedger(j); e != nil {
		repairError(c, e)
		return
	}
	objects, rows, e := repairObjects(j.JobID)
	if e != nil {
		repairError(c, e)
		return
	}
	duplicates, e := duplicatePGMySQLSequenceRepairs(j, objects, rows)
	if e != nil {
		repairError(c, e)
		return
	}
	out := make([]gin.H, 0, len(objects))
	for i, o := range objects {
		if _, duplicate := duplicates[o.ID]; duplicate {
			continue
		}
		out = append(out, gin.H{"object": repairObjectResponse(j, o), "version": rows[i].Version})
	}
	b, e := store.GetMigrationRepairBinding(j.JobID)
	if e != nil {
		repairError(c, e)
		return
	}
	fillRepairSourceSchema(j, b)
	var a store.MigrationRepairAttempt
	store.DB.Where("job_id = ? AND status = ?", j.JobID, "running").First(&a)
	c.JSON(200, gin.H{"objects": out, "binding": bindingResponse(b, j), "running_attempt_id": a.ID})
}
func GetMigrationRepair(c *gin.Context) {
	j, _, row, o, ok := loadRepairObject(c, false)
	if ok {
		c.JSON(200, gin.H{"object": repairObjectResponse(j, o), "version": row.Version})
	}
}

// Snapshot comparisons intentionally ignore display names and credentials, but never endpoints or principals.
func checkRepairConnection(j *store.DataMigrationJob, c *store.Connection, src bool) error {
	typ, host, port, db, user := j.DstDBType, j.DstConnHost, j.DstConnPort, j.DstConnDatabase, j.DstConnUsername
	checkDatabase := db != ""
	role := "目标连接"
	if src {
		role = "源连接"
		typ, host, port, user = j.SrcDBType, j.SrcConnHost, j.SrcConnPort, j.SrcConnUsername
		db = j.SourceConnectionDatabase
		// The repair config and source location were captured together. An empty
		// connection database is therefore a real snapshot value, not missing data.
		checkDatabase = j.RepairConfigJSON != "" || db != ""
		if !checkDatabase && !source.IsPGFamily(typ) && typ != "dameng" {
			db = j.SrcConnDatabase
			checkDatabase = db != ""
		}
	}
	var mismatches []string
	if c.DBType != typ {
		mismatches = append(mismatches, fmt.Sprintf("数据库类型（原任务 %q，当前连接 %q）", typ, c.DBType))
	}
	if host != "" && !strings.EqualFold(host, c.Host) {
		mismatches = append(mismatches, fmt.Sprintf("主机（原任务 %q，当前连接 %q）", host, c.Host))
	}
	if port != 0 && port != c.Port {
		mismatches = append(mismatches, fmt.Sprintf("端口（原任务 %d，当前连接 %d）", port, c.Port))
	}
	if checkDatabase && db != c.Database {
		mismatches = append(mismatches, fmt.Sprintf("数据库（原任务 %q，当前连接 %q）", db, c.Database))
	}
	if user != "" && user != c.Username {
		mismatches = append(mismatches, fmt.Sprintf("账号（原任务 %q，当前连接 %q）", user, c.Username))
	}
	if len(mismatches) != 0 {
		return fmt.Errorf("%s与原任务不匹配：%s", role, strings.Join(mismatches, "；"))
	}
	return nil
}
func UpdateMigrationRepairBinding(c *gin.Context) {
	j, ok := ownedRepairJobWithXuguDDL(c, true, true)
	if !ok {
		return
	}
	if e := ensureRepairLedger(j); e != nil {
		repairError(c, e)
		return
	}
	var req struct {
		SrcConnID      uint                `json:"src_conn_id"`
		DstConnID      uint                `json:"dst_conn_id"`
		Config         *datamigrate.Config `json:"config"`
		SourceDatabase string              `json:"source_database"`
		SourceSchema   string              `json:"source_schema"`
	}
	if e := c.ShouldBindJSON(&req); e != nil {
		repairError(c, e)
		return
	}
	b, e := store.GetMigrationRepairBinding(j.JobID)
	if e != nil {
		repairError(c, e)
		return
	}
	if cfg := req.Config; cfg != nil {
		// A binding update cannot change the DROP policy of the frozen DDL.
		if cfg.RestrictTableDrop && !j.RestrictTableDrop {
			repairError(c, fmt.Errorf("不能变更原任务的删表策略"))
			return
		}
		cfg.RestrictTableDrop = j.RestrictTableDrop
		// Filling in a legacy binding cannot introduce a new length policy.
		if (cfg.CharLengthMultiplier != 0 && cfg.CharLengthMultiplier != j.CharLengthMultiplier) || (cfg.ScaleFixedChar && !j.ScaleFixedChar) {
			repairError(c, fmt.Errorf("不能变更原任务的字符长度放大设置"))
			return
		}
		cfg.CharLengthMultiplier, cfg.ScaleFixedChar = j.CharLengthMultiplier, j.ScaleFixedChar
		if err := datamigrate.ValidateCharLengthOptions(cfg.CharLengthMultiplier, cfg.ScaleFixedChar, cfg.CharInLength, cfg.UseNvarchar2); err != nil {
			repairError(c, err)
			return
		}
	}
	fillRepairSourceSchema(j, b)
	dst, e := store.GetConnectionOwned(req.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if e != nil {
		c.JSON(404, gin.H{"error": "目标连接不存在"})
		return
	}
	dst, e = restoreMigrationConnection(j, b, dst, false)
	if e != nil {
		repairError(c, e)
		return
	}
	if j.DstDBType == "xugu" {
		if req.Config != nil && (req.SrcConnID == 0 || b.Configured || !b.Legacy) || req.SourceDatabase != "" || req.SourceSchema != "" {
			repairError(c, fmt.Errorf("请使用原任务连接及配置绑定虚谷修复"))
			return
		}
		if req.SrcConnID != 0 {
			src, err := store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
			if err != nil {
				repairError(c, fmt.Errorf("请绑定有权限的原源库连接"))
				return
			}
			if src, err = restoreMigrationConnection(j, b, src, true); err != nil {
				repairError(c, err)
				return
			}
			if b.SourceFingerprint != "" && connectionFingerprint(src) != b.SourceFingerprint || b.SourceFingerprint == "" && (j.SrcConnHost == "" || j.SrcConnPort == 0 || j.SrcConnUsername == "" || b.SourceDatabase == "" && j.SrcConnDatabase == "") {
				repairError(c, fmt.Errorf("请绑定可核对身份的原 MySQL 源连接"))
				return
			}
			b.SrcConnID, b.SourceFingerprint = src.ID, connectionFingerprint(src)
			if b.SourceDatabase == "" {
				b.SourceDatabase = j.SrcConnDatabase
				if b.SourceDatabase == "" {
					b.SourceDatabase = src.Database
				}
			}
			if req.Config != nil {
				cfg := *req.Config
				if cfg.Content != "both" && cfg.Content != "schema_only" && cfg.Content != "data_only" || cfg.TargetSchema != "" && cfg.TargetSchema != b.TargetSchema {
					repairError(c, fmt.Errorf("请核对历史任务的迁移内容和原目标 Schema"))
					return
				}
				cfg.TargetSchema, cfg.TargetDBType = b.TargetSchema, j.DstDBType
				cfg.CaptureRepair = false
				b.ConfigJSON, b.Configured = repairJSON(cfg), true
			}
		}
		if e := rebindXuguRepairTarget(j, b, dst); e != nil {
			repairError(c, e)
			return
		}
		c.JSON(200, bindingResponse(b, j))
		return
	}
	var src *store.Connection
	if req.SrcConnID != 0 {
		src, e = store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
		if e != nil {
			c.JSON(404, gin.H{"error": "源连接不存在"})
			return
		}
		if src, e = restoreMigrationConnection(j, b, src, true); e != nil {
			repairError(c, e)
			return
		}
	}
	oldVersion := b.Version
	b.SrcConnID = req.SrcConnID
	b.DstConnID = req.DstConnID
	b.TargetFingerprint = connectionFingerprint(dst)
	if src != nil {
		b.SourceFingerprint = connectionFingerprint(src)
		if b.SourceDatabase == "" {
			b.SourceDatabase = src.Database
		}
		if req.SourceDatabase != "" && req.SourceDatabase != b.SourceDatabase {
			repairError(c, fmt.Errorf("源数据库与原任务不一致"))
			return
		}
	}
	if req.SourceSchema != "" {
		if b.SourceSchema != req.SourceSchema && (!b.Legacy || b.SourceSchema != "") {
			repairError(c, fmt.Errorf("不能变更原任务源 Schema"))
			return
		}
		b.SourceSchema = req.SourceSchema
	}
	if src != nil && b.SourceSchema == "" && (source.IsPGFamily(src.DBType) || src.DBType == "oracle" || src.DBType == "dameng" || src.DBType == "oscar") {
		repairError(c, fmt.Errorf("历史任务缺少源Schema，请显式补齐原迁移范围"))
		return
	}
	if req.Config != nil {
		if !b.Legacy && b.Configured {
			repairError(c, fmt.Errorf("新任务配置已固定，不能覆盖"))
			return
		}
		cfg := *req.Config
		cfg.MigrateTriggers = cfg.MigrateTriggers || j.MigrateTriggers
		cfg.MigrateRoutines = cfg.MigrateRoutines || j.MigrateRoutines
		cfg.RoutineNames = j.RoutineNames
		if cfg.Content != "both" && cfg.Content != "schema_only" && cfg.Content != "data_only" {
			repairError(c, fmt.Errorf("请显式补齐原迁移内容"))
			return
		}
		if err := validateRepairTriggerConfig(j, cfg); err != nil {
			repairError(c, err)
			return
		}
		if cfg.TargetSchema != "" && b.TargetSchema != "" && cfg.TargetSchema != b.TargetSchema {
			repairError(c, fmt.Errorf("不能变更目标 Schema"))
			return
		}
		if b.TargetSchema == "" {
			b.TargetSchema = cfg.TargetSchema
		}
		cfg.TargetSchema = b.TargetSchema
		cfg.TargetDBType = j.DstDBType
		cfg.CaptureRepair = false
		cfg.RepairSink = nil
		cfg.RepairObjectSink = nil
		b.ConfigJSON = repairJSON(cfg)
		b.Configured = true
	}
	if b.TargetSchema == "" {
		repairError(c, fmt.Errorf("旧任务缺少明确的目标 Schema，请补齐原配置后绑定"))
		return
	}
	b.Version++
	e = store.DB.Transaction(func(tx *gorm.DB) error {
		var n int64
		if err := tx.Model(&store.MigrationRepairAttempt{}).Where("job_id = ? AND status = ?", j.JobID, "running").Count(&n).Error; err != nil {
			return err
		}
		if n != 0 {
			return store.ErrRepairConflict
		}
		r := tx.Model(&store.MigrationRepairBinding{}).Where("job_id = ? AND version = ?", j.JobID, oldVersion).Select("*").Updates(b)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return store.ErrRepairConflict
		}
		var objects []store.MigrationRepairObject
		if err := tx.Where("job_id = ?", j.JobID).Find(&objects).Error; err != nil {
			return err
		}
		for _, row := range objects {
			var obj repair.Object
			if err := json.Unmarshal([]byte(row.ObjectJSON), &obj); err != nil {
				return err
			}
			changed := false
			if obj.Schema == "" {
				obj.Schema = b.TargetSchema
				obj.RequiresReview = true
				changed = true
			}
			if obj.Legacy && b.Configured && (obj.Kind == "table" || obj.Kind == "data") {
				var cfg datamigrate.Config
				if err := json.Unmarshal([]byte(b.ConfigJSON), &cfg); err != nil {
					return err
				}
				name := obj.SourceName
				if j.DstDBType == "oracle" || j.DstDBType == "oscar" || j.DstDBType == "dameng" && (j.SrcDBType == "sqlserver" || j.SrcDBType == "oracle") {
					name = strings.ToUpper(name)
				} else if cfg.LowerCaseNames {
					name = strings.ToLower(name)
				}
				if obj.TargetName != name || obj.Table != name {
					obj.TargetName = name
					obj.Table = name
					changed = true
				}
			}
			if changed {
				if err := tx.Model(&row).Updates(map[string]any{"object_json": repairJSON(obj), "version": row.Version + 1}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	if e != nil {
		repairError(c, e)
		return
	}
	c.JSON(200, bindingResponse(b, j))
}
func resolveRepairConnections(c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding, needSource bool) (*store.Connection, *store.Connection, error) {
	dst, e := store.GetConnectionOwned(b.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if e != nil {
		return nil, nil, fmt.Errorf("请绑定有权限的原目标连接")
	}
	if dst, e = restoreMigrationConnection(j, b, dst, false); e != nil {
		return nil, nil, e
	}
	if b.TargetFingerprint != "" && b.TargetFingerprint != connectionFingerprint(dst) {
		return nil, nil, fmt.Errorf("目标连接已变化，请重新绑定")
	}
	if b.TargetSchema == "" {
		return nil, nil, fmt.Errorf("请先绑定明确的原目标 Schema")
	}
	if sameMySQLRepairDatabase(j, b, dst) {
		return nil, nil, fmt.Errorf("源和目标是同一实例的同一 MySQL 数据库，禁止修复写入")
	}
	if isPGFamilyPair(j.SrcDBType, j.DstDBType) {
		original := &store.Connection{DBType: j.SrcDBType, Host: j.SrcConnHost, Port: j.SrcConnPort, Database: b.SourceDatabase}
		if b.SourceSchema == b.TargetSchema && pgFamilySameEndpoint(original, dst) {
			return nil, nil, fmt.Errorf("源和目标是同一数据库的同一 Schema，禁止修复写入")
		}
	}
	if !needSource {
		return nil, dst, nil
	}
	src, e := resolveRepairSourceConnection(c, j, b)
	if e != nil {
		return nil, nil, e
	}
	return src, dst, nil
}

func resolveRepairSourceConnection(c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding) (*store.Connection, error) {
	src, e := store.GetConnectionOwned(b.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if e != nil {
		return nil, fmt.Errorf("请绑定有权限的原源库连接")
	}
	if src, e = restoreMigrationConnection(j, b, src, true); e != nil {
		return nil, e
	}
	if b.SourceFingerprint != "" && b.SourceFingerprint != connectionFingerprint(src) {
		return nil, fmt.Errorf("源连接已变化，请重新绑定")
	}
	return src, nil
}

func pgCompatibilityRepairView(dbType string, object repair.Object) bool {
	return source.IsPGFamily(dbType) && (object.Kind == "view" || object.Kind == "views")
}

func repairCompatibilityFunctionNames(ctx context.Context, r source.Reader, jobID string) []string {
	names, err := source.ListFunctionNames(ctx, r)
	if err != nil {
		slog.Warn("read source function names for view repair failed", "job", jobID, "err", err)
	}
	return names
}

func validateRepairUnitSelection(units []repair.Unit) error {
	if len(units) > 100 {
		return fmt.Errorf("单对象执行单元不能超过100个")
	}
	selected := 0
	for _, u := range units {
		if !u.Selected || u.Status == "succeeded" {
			continue
		}
		selected++
		if strings.TrimSpace(u.SQL) == "" || len(u.SQL) > 1<<20 {
			return fmt.Errorf("执行单元不能为空且不能超过1 MiB")
		}
	}
	if selected == 0 {
		return fmt.Errorf("请选择至少一个未成功的执行单元")
	}
	return nil
}

func validateRepairObjectUnits(o repair.Object, dbType string) error {
	if dbType == "gaussdb" && o.Sequence != nil && o.Sequence.OracleGauss != nil && !o.ManualSQL {
		// Only the object-specific validator may authorize a generated setval.
		// The writer recomputes its argument before executing the repair.
		if err := validateRepairUnitSelection(o.Units); err != nil {
			return err
		}
		return target.ValidateOracleGaussSequenceRepair(o, o.Units, dbType)
	}
	if isDamengCommentRepair(o, dbType) {
		// Its complete statement is parsed by the DM grammar in the scope check.
		return validateRepairUnitSelection(o.Units)
	}
	return validateRepairUnits(o.Units)
}

func validateRepairUnits(units []repair.Unit) error {
	if err := validateRepairUnitSelection(units); err != nil {
		return err
	}
	for _, u := range units {
		if !u.Selected || u.Status == "succeeded" {
			continue
		}
		tokens, _, e := scanQueryTokens(u.SQL)
		if e != nil {
			return e
		}
		if len(tokens) == 0 {
			return fmt.Errorf("SQL不能只有注释")
		}
		switch tokens[0] {
		case "CREATE", "ALTER", "COMMENT", "DECLARE", "BEGIN", "IF", "DO", "EXEC", "EXECUTE", "DBCC", "DROP":
		default:
			return fmt.Errorf("修复仅接受对象 DDL 执行单元")
		}
		for i, t := range tokens {
			if t == "TRUNCATE" || t == "USE" {
				return fmt.Errorf("对象修复禁止清空表或切换数据库")
			}
			if i+1 < len(tokens) {
				n := tokens[i+1]
				if t == "DROP" && (n == "TABLE" || n == "DATABASE" || n == "SCHEMA") {
					return fmt.Errorf("对象修复禁止删除表、数据库或 Schema")
				}
				if t == "ALTER" && (n == "SESSION" || n == "DATABASE" || n == "SYSTEM") {
					return fmt.Errorf("对象修复禁止修改连接范围")
				}
				if t == "SET" && (n == "SEARCH_PATH" || n == "SCHEMA") {
					return fmt.Errorf("对象修复禁止切换 Schema")
				}
			}
		}
	}
	return nil
}
func SaveMigrationRepairDraft(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
	j, binding, row, o, ok := loadRepairObjectWithXuguDDL(c, true, true)
	if !ok {
		return
	}
	var req struct {
		tableTypeRepairRequest
		Mode         string        `json:"mode"`
		Units        []repair.Unit `json:"units"`
		Reviewed     bool          `json:"reviewed"`
		SequencePlan bool          `json:"sequence_plan"`
		IndexPlan    bool          `json:"index_plan"`
	}
	if e := c.ShouldBindJSON(&req); e != nil {
		repairError(c, e)
		return
	}
	if req.Version != row.Version {
		repairError(c, store.ErrRepairConflict)
		return
	}
	if nativeMySQLRepair(j, o) {
		repairError(c, fmt.Errorf("MySQL 互迁仅能重试原任务保存的 SQL，不允许修改执行单元"))
		return
	}
	if o.PGFamily || isPGFamilyPair(j.SrcDBType, j.DstDBType) {
		repairError(c, fmt.Errorf("PG 内核互迁仅能重试原任务保存的完整 SQL，不允许修改执行单元"))
		return
	}
	if req.Mode == "table_types" {
		if req.Operation == "alter" {
			saveMigrationTableAlter(c, j, binding, row, o, req.tableTypeRepairRequest)
			return
		}
		if req.Operation != "" && req.Operation != "create" {
			repairError(c, fmt.Errorf("不支持的列类型修复操作"))
			return
		}
		saveMigrationRepairTableTypes(c, j, binding, row, o, req.tableTypeRepairRequest)
		return
	}
	if o.TableTypePlan != nil {
		if req.Mode != "manual_sql" || tableTypeRepairBlocker(j, o) != "" || o.Native != nil || o.PartitionPlan != nil {
			repairError(c, fmt.Errorf("请通过目标列类型编辑器更新建表方案"))
			return
		}
		o.TableTypePlan = nil
		if saved := o.TableTypeManualDraft; saved != nil {
			o.Units, o.ColumnMapping = saved.Units, saved.ColumnMapping
		}
		o.TableTypeManualDraft = nil
	}
	xugu := j.DstDBType == "xugu"
	if xugu {
		if req.Mode != "manual_sql" || req.IndexPlan || req.SequencePlan || len(req.ColumnMapping) > 0 {
			repairError(c, fmt.Errorf("虚谷对象修复仅接受单条手工 DDL，不支持生成计划或修改列映射"))
			return
		}
		if err := checkXuguManualRepair(j, binding, o); err != nil {
			repairError(c, err)
			return
		}
	}
	if req.Mode == "manual_sql" && (req.IndexPlan || req.SequencePlan) {
		repairError(c, fmt.Errorf("请选择手工 SQL 或重新生成的计划"))
		return
	}
	manual := req.Mode == "manual_sql" || o.ManualSQL && req.Mode == "" && !req.IndexPlan && !req.SequencePlan
	if manual {
		if !canSaveManualSQL(j, o) {
			repairError(c, fmt.Errorf("此记录不支持手工编辑 SQL"))
			return
		}
		if slicesContainUncertainManualUnits(o.Units) {
			repairError(c, fmt.Errorf("存在执行结果未知的单元，不允许重放"))
			return
		}
		o.DiagnosticOnly = false
		if !o.ManualSQL && o.OriginalError == "" {
			o.OriginalError = o.Error
		}
	}
	o.ManualSQL = manual
	if req.Mode == "native_view" {
		if j.SrcDBType != "dameng" || j.DstDBType != "dameng" || binding.TargetSchema != o.Schema || len(req.Units) != 1 {
			repairError(c, fmt.Errorf("达梦原生视图修复需要原目标模式及一条完整 CREATE VIEW"))
			return
		}
		candidate, err := o.WithNativeViewDraft(req.Units[0].SQL, req.Reviewed)
		if err != nil {
			repairError(c, err)
			return
		}
		if err = store.SaveMigrationRepairObject(row.JobID, row.ObjectID, req.Version, repairJSON(candidate)); err != nil {
			repairError(c, err)
			return
		}
		c.JSON(200, gin.H{"object": repairObjectResponse(j, candidate), "version": req.Version + 1})
		return
	}
	if req.Mode != "" && req.Mode != "manual_trigger" && req.Mode != "manual_sql" {
		repairError(c, fmt.Errorf("不支持的对象修复模式"))
		return
	}
	if !manual && (req.Mode == "manual_trigger" || o.ManualTrigger != nil) {
		if binding.TargetSchema != o.Schema {
			repairError(c, fmt.Errorf("触发器目标 Schema 与原修复绑定不一致"))
			return
		}
		candidate, err := prepareManualTriggerDraft(j, o, req.Units, req.Reviewed)
		if err != nil {
			repairError(c, err)
			return
		}
		if err = bindManualTriggerColumnMapping(j.JobID, &candidate); err != nil {
			repairError(c, err)
			return
		}
		if err = store.SaveMigrationRepairObject(row.JobID, row.ObjectID, req.Version, repairJSON(candidate)); err != nil {
			repairError(c, err)
			return
		}
		c.JSON(200, gin.H{"object": repairObjectResponse(j, candidate), "version": req.Version + 1})
		return
	}
	if !o.CanEditDDL() {
		repairError(c, fmt.Errorf("此记录仅供诊断或接续数据，不支持编辑对象 DDL"))
		return
	}
	if req.IndexPlan {
		if !req.Reviewed || req.SequencePlan {
			repairError(c, fmt.Errorf("请核对完整索引计划后保存"))
			return
		}
		candidate, err := migrationIndexPlan(c, j, binding, o, row.Version)
		if err != nil {
			repairError(c, err)
			return
		}
		if len(candidate.Units) != len(req.Units) {
			repairError(c, fmt.Errorf("索引计划已变化，请重新生成"))
			return
		}
		for i, u := range candidate.Units {
			if u.ID != req.Units[i].ID || u.SQL != req.Units[i].SQL {
				repairError(c, fmt.Errorf("索引计划已变化或被编辑，请重新生成并核对"))
				return
			}
		}
		o = candidate
	}
	if req.SequencePlan {
		if !req.Reviewed {
			repairError(c, fmt.Errorf("请先核对序列计划并确认完整执行单元"))
			return
		}
		candidate, _, err := migrationSequencePlan(c, j, binding, o, row.Version)
		if err != nil {
			repairError(c, err)
			return
		}
		if err := validateSequencePlanDraft(candidate, req.Units); err != nil {
			repairError(c, err)
			return
		}
		o = candidate
	}
	if o.Status == "unknown" {
		repairError(c, fmt.Errorf("执行结果未知，不允许自动重放"))
		return
	}
	existing := map[string]repair.Unit{}
	for _, u := range o.Units {
		if u.Status == "unknown" || u.Status == "running" {
			repairError(c, fmt.Errorf("存在执行结果未知的单元，不允许自动重放"))
			return
		}
		existing[u.ID] = u
	}
	seen := map[string]bool{}
	out := make([]repair.Unit, 0, len(req.Units))
	for _, u := range req.Units {
		if u.ID == "" {
			u.ID = uuid.NewString()
		}
		if seen[u.ID] {
			repairError(c, fmt.Errorf("重复执行单元"))
			return
		}
		seen[u.ID] = true
		if old, exists := existing[u.ID]; exists {
			if old.Status == "running" || old.Status == "unknown" {
				repairError(c, fmt.Errorf("执行结果未知，不允许自动重放该对象"))
				return
			}
			if old.Status == "succeeded" && u.SQL != old.SQL {
				repairError(c, fmt.Errorf("成功步骤不可修改或再次执行"))
				return
			}
			if manual && old.Destructive && u.SQL != old.SQL {
				repairError(c, fmt.Errorf("只读步骤不可修改"))
				return
			}
			if old.SQL != u.SQL {
				old.DriverError = nil
			}
			old.SQL = u.SQL
			old.Selected = u.Selected && old.Status != "succeeded" && !(manual && old.Destructive)
			u = old
		} else {
			u.OriginalSQL = ""
			u.Status = "pending"
			u.Error = ""
			u.DriverError = nil
			if manual {
				u.Destructive = false
			}
		}
		out = append(out, u)
	}
	for _, u := range o.Units {
		if u.Status == "succeeded" && !seen[u.ID] {
			repairError(c, fmt.Errorf("不可删除成功执行单元"))
			return
		}
	}
	if len(out) > 100 && (manual || o.PartitionPlan == nil) {
		repairError(c, fmt.Errorf("执行单元过多"))
		return
	}
	if xugu {
		if err := target.ValidateXuguManualRepair(o, out); err != nil {
			repairError(c, err)
			return
		}
	}
	if !manual && (o.Index != nil && o.Index.PGUniqueConstraint || o.Sequence != nil && o.Sequence.OracleGauss != nil) {
		if err := validateRepairObjectScope(o, out, j.DstDBType); err != nil {
			repairError(c, err)
			return
		}
	}
	if !manual && o.PartitionPlan != nil {
		if err := validateRepairObjectScope(o, out, j.DstDBType); err != nil {
			repairError(c, err)
			return
		}
		if req.ColumnMapping != nil {
			same := len(req.ColumnMapping) == len(o.ColumnMapping)
			for column, mapped := range req.ColumnMapping {
				value, exists := o.ColumnMapping[column]
				same = same && exists && value == mapped
			}
			if !same {
				repairError(c, fmt.Errorf("分区修复不能修改冻结的列映射，请重新生成迁移计划"))
				return
			}
		}
	}
	sqlChanged := len(o.Units) != len(out)
	for i, u := range out {
		if i >= len(o.Units) || u.ID != o.Units[i].ID || u.SQL != o.Units[i].SQL {
			sqlChanged = true
		}
	}
	o.Units = out
	if req.ColumnMapping != nil && !xugu {
		o.ColumnMapping = req.ColumnMapping
	}
	if manual {
		o.RequiresReview = !req.Reviewed
		o.Verification, o.ManualVerification = nil, nil
	} else if req.Reviewed {
		o.RequiresReview = false
	}
	if sqlChanged || o.Status != "succeeded" {
		o.Status = "draft"
	}
	if e := store.SaveMigrationRepairObject(row.JobID, row.ObjectID, req.Version, repairJSON(o)); e != nil {
		repairError(c, e)
		return
	}
	c.JSON(200, gin.H{"object": repairObjectResponse(j, o), "version": req.Version + 1})
}

var newMigrationRepairWriter = func(conn *store.Connection, schema string, pool target.ConnPoolConfig) (target.Writer, error) {
	return buildDstWriter(conn, schema, pool)
}

var repairCancels sync.Map

func attemptResponse(a *store.MigrationRepairAttempt) gin.H {
	var units []repair.Unit
	_ = json.Unmarshal([]byte(a.UnitsJSON), &units)
	if units == nil {
		units = []repair.Unit{}
	}
	var result any
	var verification any
	if a.VerificationJSON != "" {
		_ = json.Unmarshal([]byte(a.VerificationJSON), &verification)
	}
	if a.ResultJSON != "" {
		_ = json.Unmarshal([]byte(a.ResultJSON), &result)
	}
	response := gin.H{"id": a.ID, "job_id": a.JobID, "owner_id": a.OwnerID, "object_id": a.ObjectID, "kind": a.Kind, "status": a.Status, "units": units, "result": result, "verification": verification, "error": a.Error, "created_at": a.CreatedAt, "finished_at": a.FinishedAt, "cancel_requested": a.CancelRequested}
	var driverError *failure.DriverError
	if a.DriverErrorJSON != "" && json.Unmarshal([]byte(a.DriverErrorJSON), &driverError) == nil && driverError != nil {
		response["driver_error"] = driverError
	}
	return response
}
func ListMigrationRepairAttempts(c *gin.Context) {
	j, ok := ownedRepairJob(c, false)
	if !ok {
		return
	}
	var rows []store.MigrationRepairAttempt
	query := store.DB.Where("job_id = ?", j.JobID)
	if id := c.Param("objectID"); id != "" {
		query = query.Where("object_id = ?", id)
	}
	if e := query.Order("created_at DESC").Find(&rows).Error; e != nil {
		repairError(c, e)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for i := range rows {
		out = append(out, attemptResponse(&rows[i]))
	}
	c.JSON(200, gin.H{"items": out})
}
func ownedRepairAttempt(c *gin.Context) (*store.MigrationRepairAttempt, bool) {
	j, ok := ownedRepairJob(c, false)
	if !ok {
		return nil, false
	}
	var a store.MigrationRepairAttempt
	if e := store.DB.First(&a, "job_id = ? AND id = ?", j.JobID, c.Param("attemptID")).Error; e != nil {
		c.JSON(404, gin.H{"error": "执行记录不存在"})
		return nil, false
	}
	return &a, true
}
func GetMigrationRepairAttempt(c *gin.Context) {
	if a, ok := ownedRepairAttempt(c); ok {
		c.JSON(200, attemptResponse(a))
	}
}
func CancelMigrationRepairAttempt(c *gin.Context) {
	a, ok := ownedRepairAttempt(c)
	if !ok {
		return
	}
	if a.Status == "running" {
		if e := store.DB.Model(a).Update("cancel_requested", true).Error; e != nil {
			repairError(c, e)
			return
		}
		if v, ok := repairCancels.Load(a.ID); ok {
			v.(context.CancelFunc)()
		}
	}
	c.JSON(200, gin.H{"message": "已记录取消请求；已提交变更会保留"})
}
func existingRepairRequest(c *gin.Context, jobID, requestID, hash string) bool {
	var a store.MigrationRepairAttempt
	if e := store.DB.First(&a, "job_id = ? AND request_id = ?", jobID, requestID).Error; e == nil {
		if a.RequestHash != hash {
			repairError(c, store.ErrRepairConflict)
		} else {
			c.JSON(202, attemptResponse(&a))
		}
		return true
	}
	return false
}
func startRepairWorker(a *store.MigrationRepairAttempt, fn func(context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	repairCancels.Store(a.ID, context.CancelFunc(cancel))
	go func() {
		defer cancel()
		defer repairCancels.Delete(a.ID)
		defer func() {
			if x := recover(); x != nil {
				a.Status = "unknown"
				a.Error = fmt.Sprintf("执行中断，结果未知: %v", x)
				now := time.Now()
				a.FinishedAt = &now
				payload := ""
				if row, err := store.GetMigrationRepairObject(a.JobID, a.ObjectID); err == nil {
					var o repair.Object
					if json.Unmarshal([]byte(row.ObjectJSON), &o) == nil {
						if a.Kind == repair.TableAlterAttemptKind {
							o.MarkTableAlterUnknown(a.Error)
							if o.TableAlterPlan != nil {
								a.UnitsJSON = repairJSON(o.TableAlterPlan.Units)
							}
						} else if a.Kind == "ddl" {
							o.Status = "unknown"
						} else {
							var result repair.RecoveryResult
							_ = json.Unmarshal([]byte(a.ResultJSON), &result)
							if result.DataStatus != "succeeded" {
								o.DataStatus = "unknown"
							}
						}
						if a.Kind != repair.TableAlterAttemptKind {
							for i := range o.Units {
								if o.Units[i].Status == "running" {
									o.Units[i].Status = "unknown"
								}
							}
						}
						payload = repairJSON(o)
					}
				}
				_ = store.FinishRepairAttempt(a, payload)
			}
		}()
		var current store.MigrationRepairAttempt
		if store.DB.First(&current, "id = ?", a.ID).Error == nil && current.CancelRequested {
			cancel()
		}
		fn(ctx)
	}()
}

// A sequence retry may switch from CREATE to advancing an existing sequence.
// Keep the displayed SQL in sync with the durable steps of this attempt.
func refreshOracleGaussRepairDDL(o *repair.Object) {
	if o.ManualSQL || o.Sequence == nil || o.Sequence.OracleGauss == nil {
		return
	}
	sql := make([]string, 0, len(o.Units))
	for _, unit := range o.Units {
		if unit.SQL != target.OracleGaussSequenceRetrySQL {
			sql = append(sql, unit.SQL)
		}
	}
	o.DDL = strings.Join(sql, ";\n")
	o.Error = ""
}

func finishRepair(a *store.MigrationRepairAttempt, o repair.Object, err error) {
	if err != nil {
		a.Error = err.Error()
		recordAttemptDriverError(a, failure.DriverDiagnostic(err))
		if a.Status == "running" {
			a.Status = "failed"
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			a.Status = "unknown"
		}
		var units []repair.Unit
		_ = json.Unmarshal([]byte(a.UnitsJSON), &units)
		for _, u := range units {
			if u.Status == "running" || u.Status == "unknown" {
				a.Status = "unknown"
			}
		}
	} else if a.Status == "running" {
		a.Status = "succeeded"
	}
	if a.Kind == "ddl" {
		o.Status = a.Status
		if o.ManualSQL || o.TableTypePlan != nil || o.NativeViewDraft != nil || o.ManualTrigger != nil && o.ManualTrigger.FunctionSQL != "" {
			o.Error = a.Error
		}
		o.Verification = nil
		o.ManualVerification = nil
		a.VerificationJSON = ""
		o.Units = nil
		_ = json.Unmarshal([]byte(a.UnitsJSON), &o.Units)
		if !o.ManualSQL && o.Sequence != nil && o.Sequence.OracleGauss != nil {
			refreshOracleGaussRepairDDL(&o)
			o.Error = a.Error
		}
	}
	if a.Kind == repair.TableAlterAttemptKind && o.TableAlterPlan != nil {
		plan := o.TableAlterPlan
		plan.Status, plan.Error = a.Status, a.Error
		_ = json.Unmarshal([]byte(a.UnitsJSON), &plan.Units)
		if a.Status == "succeeded" {
			if o.AppliedTargetColumnTypes == nil {
				o.AppliedTargetColumnTypes = map[string]string{}
			}
			maps.Copy(o.AppliedTargetColumnTypes, plan.ColumnTypes)
		}
	}
	now := time.Now()
	a.FinishedAt = &now
	if e := store.FinishRepairAttempt(a, repairJSON(o)); e != nil {
		slog.Error("persist repair completion failed", "attempt", a.ID, "err", e)
	}
}

func recordAttemptDriverError(a *store.MigrationRepairAttempt, diagnostic *failure.DriverError) {
	if a.DriverErrorJSON == "" && diagnostic != nil {
		a.DriverErrorJSON = repairJSON(diagnostic)
	}
}
func prepareRepairExecution(j *store.DataMigrationJob, b *store.MigrationRepairBinding, o *repair.Object) error {
	if nativeMySQLRepair(j, *o) {
		if err := validateMySQLRepairBinding(j, b, *o); err != nil {
			return err
		}
		for i := range o.Units {
			if o.Units[i].Status == "succeeded" {
				o.Units[i].Selected = false
			}
		}
		if err := validateRepairObjectScope(*o, o.Units, j.DstDBType); err != nil {
			return err
		}
		return validateMigrationRepairDependencies(j.JobID, *o)
	}
	if o.PGFamily || isPGFamilyPair(j.SrcDBType, j.DstDBType) {
		if !o.PGFamily || !isPGFamilyPair(j.SrcDBType, j.DstDBType) || b.TargetSchema == "" || b.TargetSchema != o.Schema {
			return fmt.Errorf("PG 内核互迁修复计划与原迁移任务不一致")
		}
		if err := validateRepairObjectScope(*o, o.Units, j.DstDBType); err != nil {
			return err
		}
		return validateMigrationRepairDependencies(j.JobID, *o)
	}
	if o.TableTypePlan != nil {
		if o.TableTypePlan.BindingVersion != b.Version {
			return store.ErrRepairConflict
		}
		if b.TargetSchema != o.Schema || tableTypeRepairBlocker(j, *o) != "" {
			return fmt.Errorf("此对象无法再次执行建表修复，请核对目标状态")
		}
		if e := validateTableTypeRepairPlan(*o, j.DstDBType); e != nil {
			return e
		}
		return validateMigrationRepairDependencies(j.JobID, *o)
	}
	if j.DstDBType == "xugu" {
		if err := checkXuguManualRepair(j, b, *o); err != nil {
			return err
		}
		if !o.ManualSQL || o.RequiresReview {
			return fmt.Errorf("请先审阅并保存虚谷手工 DDL")
		}
		if err := validateRepairUnitSelection(o.Units); err != nil {
			return err
		}
		return target.ValidateXuguManualRepair(*o, o.Units)
	}
	if o.ManualSQL {
		if b.TargetSchema == "" || b.TargetSchema != o.Schema {
			return fmt.Errorf("请绑定原迁移任务的目标 Schema")
		}
		if o.RequiresReview {
			return fmt.Errorf("请先审阅并保存执行单元")
		}
		if !canSaveManualSQL(j, *o) || slicesContainUncertainManualUnits(o.Units) {
			return fmt.Errorf("执行结果未知，不允许重放")
		}
		return validateRepairUnitSelection(o.Units)
	}
	if o.ManualTrigger != nil {
		if !manualTriggerMatchesTarget(*o, j.DstDBType) {
			return fmt.Errorf("手工触发器计划与原目标不一致")
		}
		if o.ManualTrigger.FunctionSQL != "" && !canEditManualTrigger(j, *o) {
			return fmt.Errorf("请核对目标触发器状态，仅确认未提交的修订可再次执行")
		}
		if o.RequiresReview {
			return fmt.Errorf("请保存当前 SQL 后执行")
		}
	}
	if o.Status == "unknown" && o.Native == nil && o.MySQLDamengTrigger == nil && o.ManualTrigger == nil && o.PGOracleSequence == nil && !o.TrustedCrossOracleSequence() {
		return fmt.Errorf("执行结果未知，不允许自动重放")
	}
	if o.MySQLPGTrigger != nil || o.MySQLDamengTrigger != nil || o.Native != nil || o.ManualTrigger != nil || o.PGOracleSequence != nil || o.TrustedCrossOracleSequence() {
		// The read-only retry action always requests the whole frozen transaction;
		// it does not expose or depend on persisted per-unit selection controls.
		for i := range o.Units {
			if o.Units[i].Status != "succeeded" {
				o.Units[i].Selected = true
			}
		}
	}
	if o.NativeViewDraft != nil && (j.SrcDBType != "dameng" || j.DstDBType != "dameng" || o.RequiresReview) {
		return fmt.Errorf("请保存并核对绑定达梦目标的普通视图 DDL")
	}
	if o.RequiresReview && o.MySQLPGTrigger == nil && o.MySQLDamengTrigger == nil && o.Native == nil && o.PGOracleSequence == nil && !o.TrustedCrossOracleSequence() {
		return fmt.Errorf("请先审阅并保存执行单元")
	}
	for _, u := range o.Units {
		if (u.Status == "unknown" || u.Status == "running") && o.Native == nil && o.MySQLDamengTrigger == nil && o.ManualTrigger == nil && o.PGOracleSequence == nil && !o.TrustedCrossOracleSequence() {
			return fmt.Errorf("存在未知执行结果，不允许自动重放")
		}
	}
	if o.Native == nil && o.ManualTrigger == nil && o.PGOracleSequence == nil && !o.TrustedCrossOracleSequence() {
		if e := validateRepairObjectUnits(*o, j.DstDBType); e != nil {
			return e
		}
	} else if o.Native != nil && !o.TrustedNative() {
		return fmt.Errorf("达梦原生执行计划已变化，禁止重放")
	}
	if e := validateRepairObjectScope(*o, o.Units, j.DstDBType); e != nil {
		return e
	}
	return validateMigrationRepairDependencies(j.JobID, *o)
}

type executeMigrationRepairRequest struct {
	Version   int    `json:"version"`
	RequestID string `json:"request_id"`
	Confirmed bool   `json:"confirmed"`
	Operation string `json:"operation"`
}

func ExecuteMigrationRepair(c *gin.Context) {
	j, b, row, o, ok := loadRepairObjectWithXuguDDL(c, true, true)
	if !ok {
		return
	}
	var req executeMigrationRepairRequest
	if e := c.ShouldBindJSON(&req); e != nil {
		repairError(c, e)
		return
	}
	if req.Operation == "alter" {
		executeMigrationTableAlter(c, j, b, row, o, req)
		return
	}
	if req.Operation != "" && req.Operation != "create" {
		repairError(c, fmt.Errorf("不支持的列类型修复操作"))
		return
	}
	if o.TableTypePlan == nil && !o.CanExecuteDDL() {
		repairError(c, fmt.Errorf("此记录不是可执行 DDL 的目标对象"))
		return
	}
	hash := repair.Hash([]any{"ddl", o.ID, req.Version, req.Confirmed})
	if req.RequestID == "" || !req.Confirmed {
		repairError(c, fmt.Errorf("请审阅完整 SQL 并确认执行"))
		return
	}
	if existingRepairRequest(c, j.JobID, req.RequestID, hash) {
		return
	}
	if req.Version != row.Version {
		repairError(c, store.ErrRepairConflict)
		return
	}
	if e := prepareRepairExecution(j, b, &o); e != nil {
		repairError(c, e)
		return
	}
	nativeRetry := !o.ManualSQL && o.Native != nil
	needsLinkSource, needsNativeFinalState := false, false
	if nativeRetry {
		// An earlier activation can coexist with an interrupted CREATE. Pause
		// the job's event group before replaying the native installation.
		needsNativeFinalState = datamigrate.NativeRepairHasFinalState(o) || nativeEventRepairObject(o) && nativeRepairHasPendingOrdinaryUnits(o)
		for _, unit := range o.Native.Units {
			needsLinkSource = needsLinkSource || unit.SourceSQLHash != ""
		}
	}
	src, dst, e := resolveRepairConnections(c, j, b, needsLinkSource || needsNativeFinalState || o.TableTypePlan != nil)
	if e != nil {
		repairError(c, e)
		return
	}
	if j.DstDBType == "xugu" {
		if e := checkXuguRepairTarget(j, b, dst); e != nil {
			repairError(c, e)
			return
		}
	}
	viewCompatibility := !o.ManualSQL && !isPGFamilyPair(j.SrcDBType, j.DstDBType) && pgCompatibilityRepairView(j.DstDBType, o)
	if viewCompatibility && src == nil && b.SrcConnID != 0 && sourceOverride(b, j.SrcDBType) != "" {
		// A view can be repaired with the target connection alone. Only consult
		// the source when its original scope and connection can be validated.
		src, _ = resolveRepairSourceConnection(c, j, b)
	}
	o.Verification = nil
	o.ManualVerification = nil
	o.Units = repair.AttemptUnits(o.Units)
	a := &store.MigrationRepairAttempt{ID: uuid.NewString(), JobID: j.JobID, RequestID: req.RequestID, RequestHash: hash, ObjectID: o.ID, OwnerID: middleware.GetCurrentUserID(c), Kind: "ddl", Status: "running", Scope: migrationScope(dst, b.TargetSchema), SnapshotJSON: repairJSON(gin.H{"object": o, "binding": b}), UnitsJSON: repairJSON(o.Units)}
	claimed, newAttempt, e := store.ClaimRepairAttempt(a, row.Version, b.Version)
	if e != nil {
		repairError(c, e)
		return
	}
	if !newAttempt {
		c.JSON(202, attemptResponse(claimed))
		return
	}
	response := attemptResponse(a)
	startRepairWorker(a, func(ctx context.Context) {
		if e := validateMigrationRepairDependencies(j.JobID, o); e != nil {
			finishRepair(a, o, e)
			return
		}
		var w target.Writer
		var e error
		if o.Native != nil {
			w, e = buildDstWriter(dst, b.TargetSchema, target.ConnPoolConfig{}, j.SrcDBType)
		} else {
			w, e = newMigrationRepairWriter(dst, b.TargetSchema, target.ConnPoolConfig{})
		}
		if e != nil {
			finishRepair(a, o, e)
			return
		}
		defer w.Close()
		if setter, ok := w.(interface{ SetSourceType(string) }); ok {
			setter.SetSourceType(j.SrcDBType)
		}
		if o.TableTypePlan != nil {
			if e = recheckRepairTableTypePlan(ctx, src, dst, b, w, o); e != nil {
				finishRepair(a, o, e)
				return
			}
		}
		if needsLinkSource || needsNativeFinalState {
			r, err := buildSrcReaderContext(ctx, src, sourceOverride(b, src.DBType), source.ConnPoolConfig{}, dst.DBType)
			if err != nil {
				finishRepair(a, o, fmt.Errorf("原生重试无法连接原始源库"))
				return
			}
			defer r.Close()
			if needsLinkSource {
				reader, ok := r.(damengnative.LinkDDLReader)
				if !ok {
					finishRepair(a, o, fmt.Errorf("源库不支持重新核对 DBLink 凭据"))
					return
				}
				ctx = damengnative.WithSourceLinkResolver(ctx, reader, b.SourceSchema)
			}
			if needsNativeFinalState {
				cfg, err := recoveryConfig(b)
				if err != nil {
					finishRepair(a, o, err)
					return
				}
				if nativeEventRepairObject(o) {
					units, groupErr := retryNativeEventJob(ctx, j.JobID, o, r, w, cfg, func(units []repair.Unit) error {
						return persistRepairProgress(a, o, units, nil)
					})
					a.UnitsJSON = repairJSON(units)
					finishRepair(a, o, groupErr)
					return
				}
				ctx, err = nativeRepairFinalizationContext(ctx, j.JobID, o.ID, r, w, cfg)
				if err != nil {
					finishRepair(a, o, err)
					return
				}
			}
		}
		if nativeRetry {
			if e := checkNativeRepairEventSafety(ctx, w, o); e != nil {
				finishRepair(a, o, e)
				return
			}
		}
		var functionNames []string
		if viewCompatibility && src != nil {
			r, err := buildSrcReaderContext(ctx, src, sourceOverride(b, src.DBType), source.ConnPoolConfig{}, dst.DBType)
			if err == nil {
				functionNames = repairCompatibilityFunctionNames(ctx, r, j.JobID)
				r.Close()
			} else {
				slog.Warn("open source for view repair function discovery failed", "job", j.JobID)
			}
		}
		units, e := target.ExecuteRepair(ctx, w, o, o.Units, func(units []repair.Unit) error {
			return persistRepairProgress(a, o, units, nil)
		}, functionNames...)
		if e == nil && o.TableTypePlan != nil {
			if e = target.VerifyRepairTableTypes(ctx, w, o); e != nil {
				a.Status = "unknown"
			}
		}
		for i := range units {
			if units[i].Status == "succeeded" {
				units[i].Selected = false
			}
			if units[i].Status == "unknown" {
				a.Status = "unknown"
			}
		}
		a.UnitsJSON = repairJSON(units)
		finishRepair(a, o, e)
	})
	c.JSON(202, response)
}

// prepareMigrationRepair runs before the first mutation, fixing effective namespace and a shared target lock.
func prepareMigrationRepair(ctx context.Context, j *store.DataMigrationJob, src, dst *store.Connection, override string, cfg *datamigrate.Config, w target.Writer) (func(), error) {
	schema, e := target.ResolveRepairSchema(ctx, w)
	if e != nil {
		return nil, e
	}
	if j.SavedTargetFingerprint != "" && j.DstSchema != schema {
		return nil, fmt.Errorf("目标写入器实际使用的 Schema %q 与所选范围 %q 不一致", schema, j.DstSchema)
	}
	cfg.TargetSchema = schema
	cfg.PGFamilySameEndpoint = pgFamilySameEndpoint(src, dst)
	cfg.CaptureRepair = dst.DBType != "gbase8a"
	cfg.XuguIndexRepair = src.DBType == "mysql" && dst.DBType == "xugu"
	j.DstSchema = schema
	migrationSourceLocation(j, src, override)
	j.RepairConfigJSON = repairJSON(cfg)
	if e = store.DB.Model(&store.DataMigrationJob{}).Where("job_id = ?", j.JobID).Updates(map[string]any{"dst_schema": schema, "source_database": j.SourceDatabase, "source_connection_database": j.SourceConnectionDatabase, "source_schema": j.SourceSchema, "repair_config_json": j.RepairConfigJSON}).Error; e != nil {
		return nil, e
	}
	scope := migrationScope(dst, schema)
	if e = store.AcquireMigrationScope(scope, j.JobID); e != nil {
		return nil, e
	}
	if cfg.CaptureRepair {
		cfg.RepairSink = func(m datamigrate.RepairManifest) error { return persistMigrationManifest(j, src, dst, m) }
		cfg.RepairObjectSink = func(o repair.Object) error { return persistMigrationRepairObject(j.JobID, o) }
	}
	return func() {
		if e := store.ReleaseMigrationScope(scope, j.JobID); e != nil {
			slog.Error("release migration target lock", "job", j.JobID, "err", e)
		}
	}, nil
}

func persistRepairProgress(a *store.MigrationRepairAttempt, obj repair.Object, units []repair.Unit, previous []repair.Unit) error {
	if a.Kind == repair.TableAlterAttemptKind {
		obj.TableAlterPlan.Units = units
		obj.TableAlterPlan.Status = "running"
	} else {
		obj.Units = units
		obj.Status = "running"
		refreshOracleGaussRepairDDL(&obj)
	}
	a.UnitsJSON = repairJSON(append(append([]repair.Unit{}, previous...), units...))
	return store.DB.Transaction(func(tx *gorm.DB) error {
		if e := tx.Model(&store.MigrationRepairAttempt{}).Where("id = ? AND status = ?", a.ID, "running").Update("units_json", a.UnitsJSON).Error; e != nil {
			return e
		}
		if err := tx.Model(&store.MigrationRepairObject{}).Where("job_id = ? AND object_id = ?", a.JobID, obj.ID).Update("object_json", repairJSON(obj)).Error; err != nil {
			return err
		}
		return persistPGOracleSequenceIdentity(tx, a.JobID, obj)
	})
}
