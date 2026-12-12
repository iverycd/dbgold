package datamigrate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type MongoConfig struct {
	Mode, Filter, WriteMode string
	PageSize, MaxParallel   int
}

// Normalized applies the same safety defaults in HTTP, manual checks and
// programmatic runs. No path can implicitly opt into replacing a collection.
func (cfg MongoConfig) Normalized() (MongoConfig, error) {
	if cfg.WriteMode == "" {
		cfg.WriteMode = "protect"
	}
	if !slices.Contains([]string{"protect", "append", "overwrite"}, cfg.WriteMode) {
		return cfg, fmt.Errorf("mongo_write_mode 只支持 protect、append、overwrite")
	}
	if cfg.PageSize == 0 {
		cfg.PageSize = 1000
	}
	if cfg.MaxParallel == 0 {
		cfg.MaxParallel = 4
	}
	if cfg.PageSize < 1 || cfg.PageSize > 100000 || cfg.MaxParallel < 1 || cfg.MaxParallel > 32 {
		return cfg, fmt.Errorf("每批行数应为 1–100000，表间并发应为 1–32")
	}
	patterns := parsePatterns(cfg.Filter)
	if !slices.Contains([]string{"all", "include", "exclude"}, cfg.Mode) || cfg.Mode != "all" && len(patterns) == 0 {
		return cfg, fmt.Errorf("迁移范围或表筛选条件无效")
	}
	if cfg.Mode != "all" {
		for _, p := range patterns {
			if _, err := filepath.Match(p, ""); err != nil {
				return cfg, fmt.Errorf("表名筛选表达式无效 %q", p)
			}
		}
	}
	return cfg, nil
}

type MongoPreflight struct {
	Ready     bool                `json:"ready"`
	Error     string              `json:"error,omitempty"`
	WriteMode string              `json:"write_mode"`
	Database  string              `json:"database"`
	Tables    []*MongoTableResult `json:"tables"`
}
type MongoTableResult struct {
	Table               string   `json:"table"`
	Collection          string   `json:"collection"`
	Status              string   `json:"status"`
	Error               string   `json:"error,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
	PrimaryKey          []string `json:"primary_key,omitempty"`
	SourceRows          int64    `json:"source_rows"`
	Baseline            int64    `json:"baseline"`
	Committed           int64    `json:"committed"`
	Added               int64    `json:"added"`
	FailedBatch         int      `json:"failed_batch,omitempty"`
	TemporaryCollection string   `json:"temporary_collection,omitempty"`
}

// The live, typed mapping and target identity are never accepted from clients.
type mongoTablePlan struct {
	*MongoTableResult
	stagedBytes int64
	targetID    string
	meta        validation.Table
	mapping     *mongoMapping
	spec        *source.PartitionSpec
	leaves      []mongoLeaf
	cause       error
}
type mongoLeaf struct {
	location validation.PartitionLocation
	rows     int64
}

type mongoSource interface {
	source.Reader
	source.PartitionReader
	source.PartitionCounter
	validation.Scanner
	validation.PartitionScanner
}

type mongoRun struct {
	cfg       MongoConfig
	src       mongoSource
	dst       mongoTarget
	log       *Logger
	preflight *MongoPreflight
	plans     []*mongoTablePlan
}

func newMongoRun(cfg MongoConfig, reader source.Reader, db *mongo.Database, job *Job) *mongoRun {
	src, _ := reader.(mongoSource)
	l := NewLogger(nil)
	if job != nil {
		l = newCountingLogger(job.LogCh, job.recordDroppedLog)
	}
	return &mongoRun{cfg: cfg, src: src, dst: mongoDatabase{db}, log: l,
		preflight: &MongoPreflight{Database: db.Name(), WriteMode: cfg.WriteMode, Tables: []*MongoTableResult{}}}
}

func PreflightMongo(ctx context.Context, cfg MongoConfig, reader source.Reader, db *mongo.Database) *MongoPreflight {
	run := newMongoRun(cfg, reader, db, nil)
	run.prepare(ctx)
	return run.preflight
}

func (m *mongoRun) prepare(ctx context.Context) {
	p := m.preflight
	cfg, err := m.cfg.Normalized()
	if err != nil {
		p.Error = err.Error()
		m.log.Error(p.Error)
		return
	}
	m.cfg, p.WriteMode = cfg, cfg.WriteMode
	m.log.Infof("开始 MongoDB 自动预检，目标库 %s，写入策略 %s", p.Database, p.WriteMode)
	if err := m.prepareTables(ctx); err != nil {
		p.Error = err.Error()
		m.log.Error(p.Error)
		return
	}
	ready := 0
	var totalRows int64
	for _, plan := range m.plans {
		if plan.Status == "ready" {
			ready++
			totalRows += plan.SourceRows
		}
	}
	p.Ready = ready == len(p.Tables) && ready > 0
	m.log.Infof("MongoDB 预检完成，可迁移 %d 张表，阻止 %d 张表", ready, len(p.Tables)-ready)
	if ready > 0 {
		MetricsFromContext(ctx).planWithRows("data", ready, totalRows)
	} else {
		p.Error = "全部源表被预检阻止"
		if len(p.Tables) == 0 {
			p.Error = "所选范围没有匹配的源表"
		}
		m.log.Error(p.Error)
	}
}

func (m *mongoRun) prepareTables(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.src == nil {
		return fmt.Errorf("源库缺少原值或分区读取能力")
	}
	var tables []string
	var err error
	if r, ok := m.src.(interface {
		ListTablesByName(context.Context, []string) ([]string, error)
	}); ok && m.cfg.Mode == "include" && !strings.ContainsAny(m.cfg.Filter, "*?[\\") {
		tables, err = r.ListTablesByName(ctx, parsePatterns(m.cfg.Filter))
	} else {
		tables, err = m.src.ListTables(ctx)
	}
	if err != nil {
		return fmt.Errorf("读取源表清单: %w", err)
	}
	tables = FilterTables(tables, m.cfg.Mode, m.cfg.Filter)
	if len(tables) == 0 {
		return nil
	}
	var roots map[string]string
	if r, ok := m.src.(interface {
		PartitionRootsForTables(context.Context, []string) (map[string]string, error)
	}); ok {
		roots, err = r.PartitionRootsForTables(ctx, tables)
	} else {
		roots, err = m.src.PartitionRoots(ctx)
	}
	if err != nil {
		return fmt.Errorf("读取分区父子关系: %w", err)
	}
	if s, ok := m.src.(sqlServerMySQLScope); ok {
		if err = s.PrepareSQLServerMySQLScope(ctx, tables); err != nil {
			return fmt.Errorf("读取 SQL Server 表身份: %w", err)
		}
	}
	seen := map[string]bool{}
	explicit := parsePatterns(m.cfg.Filter)
	for _, table := range tables {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[table] {
			continue
		}
		seen[table] = true
		var problem error
		if root := roots[table]; root != "" && root != table {
			if m.cfg.Mode != "include" || !slices.Contains(explicit, table) {
				continue
			}
			problem = fmt.Errorf("物理分区不能单独迁移，请选择逻辑表 %s", root)
		}
		t := &mongoTablePlan{MongoTableResult: &MongoTableResult{Table: table, Collection: table, Status: "ready"}}
		if problem == nil {
			problem = m.prepareTable(ctx, t)
		}
		if ctx.Err() != nil {
			t.Status, t.Error, t.cause = "cancelled", "预检期间已取消", ctx.Err()
		} else if problem != nil {
			t.Status, t.Error, t.cause = "blocked", problem.Error(), problem
			m.log.Errorf("预检阻止 %s: %s", table, t.Error)
		} else {
			m.log.Infof("预检通过 %s → %s，源 %d 行，追加基线 %d", table, table, t.SourceRows, t.Baseline)
		}
		for _, w := range t.Warnings {
			m.log.Warnf("%s: %s", table, w)
		}
		m.plans = append(m.plans, t)
		m.preflight.Tables = append(m.preflight.Tables, t.MongoTableResult)
	}
	return ctx.Err()
}

func (m *mongoRun) prepareTable(ctx context.Context, t *mongoTablePlan) error {
	if err := validateMongoName(m.preflight.Database, t.Table); err != nil {
		return err
	}
	target, err := m.dst.inspect(ctx, t.Collection)
	if err != nil {
		return fmt.Errorf("检查目标集合: %w", err)
	}
	t.targetID = target.id
	if target.id != "" {
		switch m.cfg.WriteMode {
		case "protect":
			return fmt.Errorf("目标已存在同名集合，保护模式禁止写入")
		case "overwrite":
			t.Warnings = append(t.Warnings, "校验通过后将替换原集合的全部数据、索引和配置")
		}
	}
	t.meta, err = m.src.DescribeValidationTable(ctx, t.Table)
	if err != nil {
		return fmt.Errorf("读取列和主键: %w", err)
	}
	t.PrimaryKey = t.meta.PrimaryKey
	var warnings []string
	t.mapping, warnings, err = newMongoMapping(m.src.DBType(), t.meta)
	t.Warnings = append(t.Warnings, warnings...)
	if err != nil {
		return err
	}
	t.spec, err = m.src.PartitionMetadata(ctx, t.Table)
	if err != nil {
		return fmt.Errorf("检查源表分区: %w", err)
	}
	if t.spec == nil {
		n, err := m.src.CountRows(ctx, t.Table)
		if err != nil {
			return fmt.Errorf("统计源表行数: %w", err)
		}
		t.leaves = []mongoLeaf{{rows: n}}
	} else {
		if t.spec.Unsupported != "" {
			return fmt.Errorf("无法核验分区: %s", t.spec.Unsupported)
		}
		counts, err := m.src.CountPartitionRows(ctx, t.Table, t.spec)
		if err != nil {
			return fmt.Errorf("统计源分区行数: %w", err)
		}
		if err := t.addLeaves(t.spec, counts, false); err != nil {
			return err
		}
		if len(t.leaves) == 0 {
			// PostgreSQL allows a newly created partitioned root with no children.
			// Do not publish an empty replacement based on incomplete metadata.
			n, err := m.src.CountRows(ctx, t.Table)
			if err != nil {
				return fmt.Errorf("复核无叶分区源表: %w", err)
			}
			if n != 0 {
				return fmt.Errorf("空分区清单与源表 %d 行不一致", n)
			}
		}
		if len(counts) != len(t.leaves) {
			return fmt.Errorf("源分区计数与叶分区数量不一致")
		}
	}
	for _, leaf := range t.leaves {
		t.SourceRows += leaf.rows
	}
	if target.id != "" && m.cfg.WriteMode == "append" {
		if m.cfg.Mode != "include" {
			if err := m.checkAppendConstraints(ctx, t, target); err != nil {
				return err
			}
		}
		t.Baseline, err = m.dst.count(ctx, t.Collection)
		if err != nil {
			return fmt.Errorf("读取追加前目标基线: %w", err)
		}
	}
	return nil
}

// Only reject provable conflicts. MongoDB checks value-dependent expressions,
// existing keys and partial indexes on the actual ordered insert.
func (m *mongoRun) checkAppendConstraints(ctx context.Context, t *mongoTablePlan, target mongoCollection) error {
	fields := map[string]bool{"_id": true}
	for _, c := range t.meta.Columns {
		fields[c.Name] = true
	}
	if target.validator {
		for _, name := range target.required {
			if t.SourceRows > 0 && !fields[name] {
				return fmt.Errorf("目标文档校验要求必填字段 %q，源表没有对应列", name)
			}
		}
		t.Warnings = append(t.Warnings, "目标集合有文档校验规则，追加可能被拒绝")
	}
	indexes, err := m.dst.uniqueIndexes(ctx, t.Collection)
	if err != nil {
		return fmt.Errorf("检查目标唯一索引: %w", err)
	}
	for _, idx := range indexes {
		missing := len(idx.Key) > 0 && !idx.Sparse && len(idx.Partial) == 0
		for _, key := range idx.Key {
			if fields[key.Key] || strings.Contains(key.Key, ".") {
				missing = false
				break
			}
		}
		if missing && t.SourceRows > 1 {
			return fmt.Errorf("目标非稀疏唯一索引 %q 的全部字段在源表中缺失，多条文档将产生重复键", idx.Name)
		}
		t.Warnings = append(t.Warnings, "目标唯一索引可能拒绝追加: "+idx.Name)
	}
	return nil
}

func (t *mongoTablePlan) addLeaves(spec *source.PartitionSpec, counts map[string]int64, nested bool) error {
	if spec.Unsupported != "" {
		return fmt.Errorf("无法核验分区: %s", spec.Unsupported)
	}
	for _, part := range spec.Partitions {
		if part.Subpartition != nil {
			if err := t.addLeaves(part.Subpartition, counts, true); err != nil {
				return err
			}
			continue
		}
		n, ok := partitionRowCount(counts, part.Schema, part.Name, part.Ordinal)
		if !ok || n < 0 {
			return fmt.Errorf("分区 %s 缺少可靠行数", part.Name)
		}
		loc := validation.PartitionLocation{Schema: part.Schema, Name: part.Name, Ordinal: part.Ordinal, Subpartition: nested, Native: strings.HasPrefix(t.spec.Algorithm, "pg_partition:")}
		t.leaves = append(t.leaves, mongoLeaf{location: loc, rows: n})
	}
	return nil
}
