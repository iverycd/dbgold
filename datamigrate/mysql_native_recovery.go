package datamigrate

import (
	"context"
	"fmt"
	"strconv"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

// Validate identities before consulting the source table. This runs once at
// preview and again from the frozen preview just before execution.
func previewNativeMySQLReload(ctx context.Context, r source.Reader, w target.Writer, obj repair.Object, p *repair.RecoveryPreview) (*nativeMySQLRun, error) {
	reader, srcOK := r.(*source.MySQLReader)
	writer, dstOK := w.(*target.MySQLWriter)
	if !srcOK || !dstOK || obj.NativeMySQL == nil {
		return nil, fmt.Errorf("缺少 MySQL 同构补迁的连接或冻结计划")
	}
	n, err := nativeEndpoints(ctx, reader, writer)
	if err != nil {
		return nil, err
	}
	binding := obj.NativeMySQL
	if binding.SourceUUID != n.from.uuid || binding.TargetUUID != n.to.uuid || binding.SourceSchema != n.from.schema || obj.Schema != n.to.schema {
		return nil, fmt.Errorf("MySQL 补迁源或目标实例、数据库与原任务不一致")
	}
	if p.DataRequired {
		// Check visibility before examining target partitions or interpreting
		// an empty trigger list as proof that the target has no INSERT triggers.
		if err := n.to.triggerAccess(ctx, n.dst, p.TargetTable); err != nil {
			return nil, err
		}
	}
	return n, nil
}

func checkNativeRecoveryDefinition(ctx context.Context, r source.Reader, w target.Writer, n *nativeMySQLRun, cfg Config, obj repair.Object, p *repair.RecoveryPreview) error {
	m := &Migrator{reader: r, writer: w, cfg: cfg, mysqlNative: n}
	if p.TargetTable != m.objName(p.SourceTable) || len(p.ColumnMapping) != len(p.SourceColumns) {
		return fmt.Errorf("MySQL 同构补迁必须沿用原表名和列映射")
	}
	for _, c := range p.SourceColumns {
		if p.ColumnMapping[c.Name] != m.objName(c.Name) {
			return fmt.Errorf("MySQL 同构补迁必须沿用原列映射 %s", c.Name)
		}
	}
	real, err := nativeShowCreate(ctx, n.src, n.from.schema, p.SourceTable)
	if err != nil {
		return err
	}
	if obj.SourceDDL == "" || real != obj.SourceDDL {
		return fmt.Errorf("MySQL 源表 %s 定义已偏离冻结快照", p.SourceTable)
	}
	kind, engine, collation, err := nativeTableMetadata(ctx, n.src, n.from.schema, p.SourceTable)
	if err != nil {
		return err
	}
	if kind != "BASE TABLE" || p.DataRequired && engine != "InnoDB" {
		return fmt.Errorf("MySQL 源表 %s 不支持安全补迁", p.SourceTable)
	}
	ddl, err := planNativeMySQLDDL(real, n.from.schema, n.to.schema, p.SourceTable, n.from.version, n.to.version, cfg.LowerCaseNames, collation)
	if err != nil {
		return err
	}
	if ddl.Partitioned != (p.PartitionPlan != nil) {
		return fmt.Errorf("MySQL 分区补迁缺少对应的冻结计划")
	}
	if p.DataRequired {
		t := &nativeMySQLTable{PartitionTableResult: &PartitionTableResult{SourceTable: p.SourceTable, TargetTable: p.TargetTable}, Target: p.TargetTable, ddl: ddl, Columns: p.SourceColumns}
		if err = m.checkNativeAppend(ctx, t); err != nil {
			return err
		}
	}
	actual, err := nativeShowCreate(ctx, n.dst, n.to.schema, p.TargetTable)
	if err != nil {
		return err
	}
	p.NativeMySQL = &repair.NativeMySQLRecoveryPlan{Session: n.session(), Schema: n.to.schema, SourceDDL: real, TargetDigest: repair.Hash(actual), AutoIncrement: ddl.AutoIncrement}
	return nil
}

func checkNativeRecoveryTarget(ctx context.Context, w *target.MySQLWriter, p repair.RecoveryPreview) error {
	db := w.InspectionDB()
	to, err := nativeProfile(ctx, db, p.NativeMySQL.Schema)
	if err != nil {
		return err
	}
	if to.uuid != p.NativeMySQL.Session.TargetUUID {
		return fmt.Errorf("MySQL 补迁目标实例已变化")
	}
	if err := to.triggerAccess(ctx, db, p.TargetTable); err != nil {
		return err
	}
	if err := w.CheckMySQLLoad(ctx, p.TargetTable); err != nil {
		return err
	}
	actual, err := nativeShowCreate(ctx, db, to.schema, p.TargetTable)
	if err != nil {
		return err
	}
	if repair.Hash(actual) != p.NativeMySQL.TargetDigest {
		return fmt.Errorf("MySQL 目标表 %s 在补迁前定义已变化，未清空或写入", p.TargetTable)
	}
	return nil
}

func nativeRecoveryPartitionTotals(p repair.RecoveryPreview, src, dst map[string]int64) (int64, int64, error) {
	var a, b int64
	if len(p.PartitionPlan.Mapping) == 0 {
		return 0, 0, fmt.Errorf("补迁缺少 MySQL 叶分区映射")
	}
	for _, part := range p.PartitionPlan.Mapping {
		x, srcOK := partitionRowCount(src, part.SourceSchema, part.SourceName, 0)
		y, dstOK := partitionRowCount(dst, part.TargetSchema, part.TargetName, part.TargetOrdinal)
		if !srcOK || !dstOK || x < 0 || y < 0 {
			return 0, 0, fmt.Errorf("补迁叶分区 %s 缺少有效行数", part.SourceName)
		}
		a += x
		b += y
	}
	return a, b, nil
}

// Recover through the same native projection and transaction writer used by
// ordinary loads. The preview retains all columns for content validation.
func nativeRecoveryStream(r source.Reader, p repair.RecoveryPreview, strategy string) func(context.Context, string, int, func([]string, []string, [][]any) error) error {
	return func(ctx context.Context, name string, size int, consume func([]string, []string, [][]any) error) error {
		reader, ok := r.(nativeMySQLStreamer)
		if !ok {
			return fmt.Errorf("MySQL 补迁缺少原值读取能力")
		}
		return reader.StreamNativeMySQLRows(ctx, name, p.SourceColumns, strategy, size, consume)
	}
}

// TRUNCATE resets the counter. Restore the exact unsigned seed after a
// confirmed reload, independently of the current maximum stored ID.
func restoreNativeRecoverySeed(ctx context.Context, w *target.MySQLWriter, p repair.RecoveryPreview) error {
	raw := p.NativeMySQL.AutoIncrement
	if raw == "" {
		return nil
	}
	seed, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || seed == 0 {
		return fmt.Errorf("MySQL 补迁自增值无效")
	}
	sql := "ALTER TABLE " + nativeQualified(p.NativeMySQL.Schema, p.TargetTable) + " AUTO_INCREMENT = " + strconv.FormatUint(seed, 10)
	return w.ExecuteNativeMySQLDDL(ctx, p.NativeMySQL.Schema, &p.NativeMySQL.Session, []dialect.Statement{{SQL: sql}})
}
