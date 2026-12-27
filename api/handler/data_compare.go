package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"dbgold/datamigrate"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/driver/mongodb"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type compareEndpoint struct {
	ConnectionID uint   `json:"connection_id"`
	Catalog      string `json:"catalog"`
	Namespace    string `json:"namespace"`
	Fingerprint  string `json:"fingerprint,omitempty"`
}

type compareMapping struct {
	Source       string              `json:"source_table"`
	Target       string              `json:"target_table"`
	Columns      map[string]string   `json:"columns,omitempty"`
	IgnoreSource []string            `json:"ignore_source,omitempty"`
	IgnoreTarget []string            `json:"ignore_target,omitempty"`
	Partitions   []partition.Mapping `json:"partitions,omitempty"`
}

type compareConfig struct {
	Source   compareEndpoint  `json:"source"`
	Target   compareEndpoint  `json:"target"`
	Scope    string           `json:"scope"`
	Mode     string           `json:"mode"`
	Tables   []string         `json:"tables"`
	Mappings []compareMapping `json:"mappings"`
	// Older migration filters may contain patterns. New selections always use exact names.
	UsePatterns bool   `json:"use_patterns,omitempty"`
	MigrationID string `json:"migration_id,omitempty"`
	// Preflight exclusions are literal names, even when TableFilter uses globs.
	ExcludedTables []string `json:"excluded_tables,omitempty"`
}

func compareSQL(product string) bool {
	switch product {
	case "mysql", "sqlserver", "oracle", "dameng", "oscar":
		return true
	}
	return source.IsPGFamily(product)
}

func compareFingerprint(conn *store.Connection) string {
	return repair.Hash([]any{connectionFingerprint(conn), conn.MongoSeeds, conn.MongoReplicaSet, conn.MongoTLS, conn.MongoAuthSource})
}

// Use an independent copy of the connection. The catalog selector must never
// modify the saved connection or silently switch an old job to a new endpoint.
func resolveCompareEndpoint(ep *compareEndpoint, owner uint, admin bool) (*store.Connection, error) {
	conn, err := store.GetConnectionOwned(ep.ConnectionID, owner, admin)
	if err != nil {
		return nil, errors.New("连接不存在或无权访问")
	}
	fp := compareFingerprint(conn)
	if ep.Fingerprint != "" && ep.Fingerprint != fp {
		return nil, errors.New("连接已变更，请重新选择连接及范围")
	}
	ep.Fingerprint = fp
	if ep.Catalog == "" {
		ep.Catalog = conn.Database
	}
	if conn.DBType == "mysql" || conn.DBType == "mongodb" {
		if ep.Namespace == "" {
			ep.Namespace = ep.Catalog
		}
		if ep.Catalog != ep.Namespace {
			return nil, errors.New("数据库与选择的范围不一致")
		}
	}
	if !validSchemaObjectName(ep.Namespace) {
		return nil, errors.New("请选择数据库 / Schema")
	}
	if conn.DBType == "mongodb" {
		if err := mongodb.ValidateDatabase(ep.Catalog); err != nil {
			return nil, err
		}
		copy := *conn
		copy.Database = ep.Catalog
		return &copy, nil
	}
	if !compareSQL(conn.DBType) && conn.DBType != "xugu" {
		return nil, errors.New("此数据库暂不支持数据比对")
	}
	if (source.IsPGFamily(conn.DBType) || conn.DBType == "mysql" || conn.DBType == "dameng") && !schemaCompareNamespaceAllowed(conn.DBType, ep.Namespace) {
		return nil, errors.New("请选择业务数据库 / Schema")
	}
	return queryCatalogConnection(conn, ep.Catalog)
}

func compareNames(names []string) (map[string]bool, error) {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		if !validSchemaObjectName(name) || set[name] {
			return nil, fmt.Errorf("名称 %q 为空、无效或重复", name)
		}
		set[name] = true
	}
	return set, nil
}

func (cfg *compareConfig) validate() error {
	switch cfg.Mode {
	case "count", "content":
	default:
		return errors.New("请选择精确行数或全量内容比对")
	}
	if cfg.Scope != "all" && cfg.Scope != "include" && cfg.Scope != "exclude" {
		return errors.New("请选择比对范围")
	}
	if cfg.Scope != "all" && len(cfg.Tables) == 0 {
		return errors.New("请先选择要指定或排除的表")
	}
	if _, err := compareNames(cfg.Tables); err != nil {
		return err
	}
	if _, err := compareNames(cfg.ExcludedTables); err != nil {
		return err
	}
	seen, target := map[string]bool{}, map[string]bool{}
	for _, m := range cfg.Mappings {
		if !validSchemaObjectName(m.Source) || !validSchemaObjectName(m.Target) || seen[m.Source] || target[m.Target] {
			return errors.New("源表和目标表须一一对应，名称不能为空或重复")
		}
		seen[m.Source], target[m.Target] = true, true
		a, err := compareNames(m.IgnoreSource)
		if err != nil {
			return err
		}
		b, err := compareNames(m.IgnoreTarget)
		if err != nil {
			return err
		}
		if cfg.Mode == "count" && len(m.Columns)+len(a)+len(b) > 0 {
			return errors.New("仅行数比对无需字段映射或忽略列")
		}
		for from, to := range m.Columns {
			if !validSchemaObjectName(from) || !validSchemaObjectName(to) || a[from] || b[to] {
				return fmt.Errorf("表 %s 的字段映射重复、名称无效或与忽略列冲突", m.Source)
			}
			b[to] = true
		}
	}
	return nil
}

func compareRecheck(cfg *compareConfig, report compareReport) error {
	cfg.Scope, cfg.UsePatterns, cfg.Tables = "include", false, []string{}
	selected := map[string]bool{}
	for _, t := range report.Tables {
		if t.Status != "passed" {
			selected[t.SourceTable] = true
			cfg.Tables = append(cfg.Tables, t.SourceTable)
		}
	}
	if len(cfg.Tables) == 0 {
		return errors.New("没有需要复查的异常表")
	}
	cfg.Mappings = slices.DeleteFunc(cfg.Mappings, func(m compareMapping) bool { return !selected[m.Source] })
	return nil
}

func prepareDataCompare(raw json.RawMessage, owner uint, admin bool, parent *store.AnalysisJob) (analysisWork, error) {
	var cfg compareConfig
	var work analysisWork
	if parent != nil {
		raw = []byte(parent.ConfigJSON)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return work, errors.New("数据比对请求格式无效")
	}
	if parent != nil {
		var report compareReport
		if json.Unmarshal([]byte(parent.ReportJSON), &report) != nil {
			return work, errors.New("原比对报告无法读取")
		}
		if err := compareRecheck(&cfg, report); err != nil {
			return work, err
		}
	}
	if cfg.Tables == nil {
		cfg.Tables = []string{}
	}
	if cfg.Mappings == nil {
		cfg.Mappings = []compareMapping{}
	}
	if err := cfg.validate(); err != nil {
		return work, err
	}
	src, err := resolveCompareEndpoint(&cfg.Source, owner, admin)
	if err != nil {
		return work, fmt.Errorf("源库：%w", err)
	}
	dst, err := resolveCompareEndpoint(&cfg.Target, owner, admin)
	if err != nil {
		return work, fmt.Errorf("目标库：%w", err)
	}
	if !compareSQL(src.DBType) || !compareSQL(dst.DBType) && !isSupportedPair(src.DBType, dst.DBType) {
		return work, errors.New("暂不支持该数据库方向的数据比对")
	}
	if !compareSQL(dst.DBType) && cfg.Mode != "count" {
		return work, errors.New("虚谷和 MongoDB 目标仅支持精确行数或文档数比对")
	}
	if cfg.MigrationID != "" {
		j, err := store.GetDataMigrationJob(cfg.MigrationID)
		if err != nil || !admin && j.OwnerID != owner {
			return work, errors.New("原迁移任务不存在或无权访问")
		}
		if err := cfg.applyMigrationExclusions(j); err != nil {
			return work, err
		}
	}
	work.Source, work.Target, work.Config = src, dst, cfg
	work.Run = func(ctx context.Context, progress func(string, int, int)) (analysisResult, error) {
		return runDataCompare(ctx, cfg, src, dst, progress)
	}
	return work, nil
}

// DataCompareFromMigration only reads the stored snapshot and existing objects.
// In particular it never invokes legacy repair initialization, which writes rows.
func DataCompareFromMigration(c *gin.Context) {
	owner, admin := middleware.GetCurrentUserID(c), middleware.IsAdmin(c)
	j, err := store.GetDataMigrationJob(c.Param("jobID"))
	if err != nil || !admin && j.OwnerID != owner {
		c.JSON(http.StatusNotFound, gin.H{"error": "迁移任务不存在"})
		return
	}
	cfg, err := compareMigrationConfig(j, owner, admin)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, cfg)
}

// Reapply on submit as well as preload so older clients cannot lose the
// original exact exclusions when editing an include pattern or switching modes.
func (cfg *compareConfig) applyMigrationExclusions(j *store.DataMigrationJob) error {
	if j.DstDBType == "gbase8a" {
		return errors.New("GBase 8a 任务请在迁移报告中查看行数校验")
	}
	if j.Status == "running" || j.MigrateObjects != "" {
		return errors.New("仅支持从已结束的表迁移任务带入数据比对")
	}
	var objects []datamigrate.ObjectRef
	if j.ExcludedObjects != "" && json.Unmarshal([]byte(j.ExcludedObjects), &objects) != nil {
		return errors.New("无法解析原迁移任务排除的对象")
	}
	excluded, err := compareNames(cfg.ExcludedTables)
	if err != nil {
		return err
	}
	for _, obj := range objects {
		if obj.Kind != "table" || excluded[obj.Name] {
			continue
		}
		if !validSchemaObjectName(obj.Name) {
			return errors.New("原迁移任务排除的表名无效")
		}
		excluded[obj.Name] = true
		cfg.ExcludedTables = append(cfg.ExcludedTables, obj.Name)
	}
	slices.Sort(cfg.ExcludedTables)
	cfg.Mappings = slices.DeleteFunc(cfg.Mappings, func(m compareMapping) bool { return excluded[m.Source] })
	return nil
}

func compareMigrationConfig(j *store.DataMigrationJob, owner uint, admin bool) (compareConfig, error) {
	cfg := compareConfig{Scope: j.MigrateMode, Mode: "content", MigrationID: j.JobID, Tables: []string{}, Mappings: []compareMapping{}}
	if err := cfg.applyMigrationExclusions(j); err != nil {
		return cfg, err
	}
	if !compareSQL(j.DstDBType) {
		cfg.Mode = "count"
	}
	b := initialRepairBinding(j, j.RepairConfigJSON, false)
	if saved, err := store.GetMigrationRepairBinding(j.JobID); err == nil {
		b = saved
		fillRepairSourceSchema(j, b)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return cfg, errors.New("无法读取原任务的连接范围")
	}
	src, err := store.GetConnectionOwned(b.SrcConnID, owner, admin)
	if err != nil {
		return cfg, errors.New("源连接不存在或无权访问")
	}
	dst, err := store.GetConnectionOwned(b.DstConnID, owner, admin)
	if err != nil {
		return cfg, errors.New("目标连接不存在或无权访问")
	}
	// resolveCompareEndpoint verifies the saved login before applying Catalog.
	// The repair manifest, however, identifies the effective migration endpoint.
	srcFP, dstFP := compareFingerprint(src), compareFingerprint(dst)
	if src, err = restoreMigrationConnection(j, b, src, true); err != nil {
		return cfg, err
	}
	if dst, err = restoreMigrationConnection(j, b, dst, false); err != nil {
		return cfg, err
	}
	if b.SourceFingerprint != "" && connectionFingerprint(src) != b.SourceFingerprint || b.TargetFingerprint != "" && connectionFingerprint(dst) != b.TargetFingerprint {
		return cfg, errors.New("原连接已变更，请重新选择两端连接")
	}
	cfg.Source = compareEndpoint{src.ID, src.Database, b.SourceSchema, srcFP}
	cfg.Target = compareEndpoint{dst.ID, dst.Database, b.TargetSchema, dstFP}
	switch src.DBType {
	case "mysql", "sqlserver":
		if b.SourceDatabase != "" {
			cfg.Source.Catalog = b.SourceDatabase
		} else if j.SrcConnDatabase != "" {
			cfg.Source.Catalog = j.SrcConnDatabase
		}
		if src.DBType == "mysql" {
			cfg.Source.Namespace = cfg.Source.Catalog
		}
	}
	if dst.DBType == "mysql" || dst.DBType == "mongodb" {
		if cfg.Target.Namespace != "" && dst.DBType == "mysql" {
			cfg.Target.Catalog = cfg.Target.Namespace
		}
		cfg.Target.Namespace = cfg.Target.Catalog
	}
	if cfg.Scope != "include" && cfg.Scope != "exclude" {
		cfg.Scope = "all"
	}
	if cfg.Scope != "all" {
		for _, v := range strings.Split(j.TableFilter, ",") {
			if name := strings.TrimSpace(v); name != "" {
				cfg.Tables = append(cfg.Tables, name)
				cfg.UsePatterns = cfg.UsePatterns || strings.ContainsAny(name, "*?[\\")
			}
		}
	}
	byTable := map[string]compareMapping{}
	add := func(o repair.Object) {
		if o.Kind != "table" {
			return
		}
		name, target := o.SourceTable, o.Table
		if name == "" {
			name = o.SourceName
		}
		if target == "" {
			target = o.TargetName
		}
		// An old or partial repair object can lack a full partition plan.
		// Preserve observed names and leaf mappings in the original report.
		m, exists := byTable[name]
		if !exists {
			if name == "" || target == "" {
				return
			}
			m = compareMapping{Source: name, Target: target}
		}
		if cfg.Mode == "content" && len(o.ColumnMapping) > 0 {
			m.Columns = o.ColumnMapping
		}
		if o.PartitionPlan != nil && len(o.PartitionPlan.Mapping) > 0 {
			m.Partitions = o.PartitionPlan.Mapping
		}
		byTable[name] = m
	}
	if r, err := store.GetDataMigrationReport(j.JobID); err == nil {
		var report datamigrate.MigrationReport
		if json.Unmarshal([]byte(r.ReportJSON), &report) != nil {
			return cfg, errors.New("无法解析原迁移报告")
		}
		if report.RepairManifest != nil {
			for _, o := range report.RepairManifest.Objects {
				add(o)
			}
		}
		if report.PartitionMigration != nil {
			for _, t := range report.PartitionMigration.Tables {
				if t == nil || t.SourceTable == "" || t.TargetTable == "" {
					continue
				}
				m := byTable[t.SourceTable]
				m.Source, m.Target = t.SourceTable, t.TargetTable
				if t.Plan != nil && len(t.Plan.Mapping) > 0 {
					m.Partitions = t.Plan.Mapping
				}
				byTable[m.Source] = m
			}
		}
		if report.DataValidation != nil {
			for _, t := range report.DataValidation.Tables {
				if t.SourceTable == "" || t.TargetTable == "" || strings.Contains(t.SourceTable, " PARTITION ") {
					continue
				}
				m := byTable[t.SourceTable]
				m.Source, m.Target = t.SourceTable, t.TargetTable
				byTable[m.Source] = m
			}
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return cfg, errors.New("无法读取原迁移报告")
	}
	rows, err := store.ListMigrationRepairObjects(j.JobID)
	if err != nil {
		return cfg, errors.New("无法读取原任务的字段映射")
	}
	for _, row := range rows {
		var o repair.Object
		if err = json.Unmarshal([]byte(row.ObjectJSON), &o); err != nil {
			return cfg, errors.New("无法解析原任务的字段映射")
		}
		add(o)
	}
	for _, name := range cfg.ExcludedTables {
		delete(byTable, name)
	}
	for _, m := range byTable {
		cfg.Mappings = append(cfg.Mappings, m)
	}
	slices.SortFunc(cfg.Mappings, func(a, b compareMapping) int { return strings.Compare(a.Source, b.Source) })
	return cfg, nil
}
