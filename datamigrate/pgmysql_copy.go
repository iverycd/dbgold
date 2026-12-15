package datamigrate

import (
	"context"
	"fmt"
	"sync"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

type pgMySQLCopyResult struct {
	stage       string
	committed   int64
	failedBatch int
	maxima      map[string]int64
	err         error
}

// Full data-only plans are already ordered parent-first by orderPGDataTables,
// which rejects cycles and self references. Tables in the same layer are
// independent. New tables do not have their foreign keys until post-DDL.
func (m *Migrator) pgMySQLCopyLayers(plan *PGMySQLPreflight) ([][]int, map[string][]string) {
	parents := make(map[string][]string)
	if m.isMySQLFullLoad() && m.cfg.Content == "data_only" {
		for _, fk := range plan.validationFKs {
			parents[fk.TableName] = append(parents[fk.TableName], fk.RefTable)
		}
	}
	var layers [][]int
	depth := make(map[string]int)
	for i, t := range plan.tables {
		table := t.Info.TableName
		if plan.objectBlocked(tableRef(table)) {
			continue
		}
		if m.cfg.Content == "data_only" && !plan.triggersVisible && m.isMySQLFullLoad() {
			// Preserve the exact preflight order when triggers may be hidden.
			layers = append(layers, []int{i})
			continue
		}
		level := 0
		for _, parent := range parents[table] {
			level = max(level, depth[parent]+1)
		}
		depth[table] = level
		for len(layers) <= level {
			layers = append(layers, nil)
		}
		layers[level] = append(layers[level], i)
	}
	return layers, parents
}

func (m *Migrator) copyPGMySQLTables(ctx context.Context, plan *PGMySQLPreflight, report *MigrationReport, counts map[string]int64, maxima map[string]map[string]int64) bool {
	planCopyMetrics(ctx, plan.tables, func(t source.PGTable) bool {
		return !plan.objectBlocked(tableRef(t.Info.TableName))
	})
	full := m.isMySQLFullLoad()
	parallel, intra := 1, 1
	stream := full && (m.cfg.Content != "data_only" || plan.triggersVisible)
	if stream {
		parallel, intra = m.cfg.MaxParallel, m.cfg.IntraTableParallel
		if m.cfg.Content == "data_only" {
			// The existing-target checks require InnoDB and reject triggers.
			ctx = target.WithMySQLFullLoad(ctx)
		}
	}
	layers, parents := m.pgMySQLCopyLayers(plan)
	for _, layer := range layers {
		results := make([]pgMySQLCopyResult, len(layer))
		taskErr := runMySQLTableWorkers(ctx, parallel, len(layer), func(work context.Context, i int) error {
			t := plan.tables[layer[i]]
			name := t.Info.TableName
			work, finish := startTableCopy(work, name)
			defer finish()
			result := &results[i]
			result.stage = "execute"
			for _, parent := range parents[name] {
				if plan.objectBlocked(tableRef(parent)) {
					result.stage = "dependency"
					result.err = fmt.Errorf("依赖表 %s 未成功迁移，未写入表 %s", parent, name)
					return nil
				}
			}
			m.copyPGMySQLTable(work, t, plan.Target.MaxAllowedPacket, intra, stream, result)
			if !full || isMigrationTaskError(result.err) {
				return result.err
			}
			return nil
		})
		// No worker writes the plan, shared maps, repair state or report. Publish
		// an entire layer before dispatching its children, in stable plan order.
		for i, result := range results {
			if result.stage == "" {
				continue
			}
			name := plan.tables[layer[i]].Info.TableName
			report.Data.Total++
			counts[name], maxima[name] = result.committed, result.maxima
			if result.err == nil {
				report.Data.Success++
				m.markDataValidationCopied(name)
				continue
			}
			err := result.err
			if result.failedBatch != 0 {
				err = fmt.Errorf("表 %s，第 %d 批失败，已提交 %d 行：%w", name, result.failedBatch, result.committed, err)
			}
			report.addDataFailure(name, m.objName(name), copyIssueKind(err), err)
			report.Data.Failed++
			item := objectResultForError(name, "", err)
			if full {
				item.ObjectKind, item.SourceName, item.Table, item.Stage = "data", name, name, result.stage
				item.TargetTable, item.TargetName, item.TargetSchema = m.objName(name), m.objName(name), plan.Target.Database
				item.CommittedRows, item.FailedPage = result.committed, result.failedBatch
				plan.blocked[tableRef(name)] = err
				m.blockMigrationTable(name, "data", err)
				if m.oracleMySQL != nil {
					m.oracleMySQL.postEligible[name] = false
				}
			}
			report.Data.Items = append(report.Data.Items, item)
			m.log.Errorf("数据迁移失败 [%s]: %v", name, err)
		}
		if taskErr != nil {
			if full {
				m.stopMigrationTask(ctx, taskErr)
			}
			return false
		}
	}
	return ctx.Err() == nil
}

func (m *Migrator) copyPGMySQLTable(ctx context.Context, t source.PGTable, packetLimit, parallel int, allowStream bool, result *pgMySQLCopyResult) {
	name := t.Info.TableName
	mapped, types := make([]string, len(t.Info.Columns)), make([]string, len(t.Info.Columns))
	var auto []int
	for i, c := range t.Info.Columns {
		mapped[i], types[i] = m.objName(c.Name), c.DataType
		if c.Extra == "auto_increment" {
			auto = append(auto, i)
		}
	}
	if _, ok := m.reader.(pgMySQLStreamer); !ok || m.hasPartitionPlan(name) {
		parallel = 1
	}
	stream := func(read context.Context, consume func([]string, []string, [][]any) error) error {
		return m.eachPGPage(read, t, nil, allowStream, func(cols []string, rows [][]any) error {
			return consume(cols, types, rows)
		})
	}
	var mu sync.Mutex
	var copied int64
	result.maxima = make(map[string]int64, len(auto))
	write := func(work context.Context, _ int, cols, types []string, rows [][]any) error {
		if err := checkPGCopyPacket(t, rows, packetLimit); err != nil {
			return err
		}
		if err := m.writer.CopyData(work, m.objName(name), mapped, types, rows); err != nil {
			if len(cols) == 1 {
				return fmt.Errorf("%s.%s: %w", name, cols[0], err)
			}
			return err
		}
		MetricsFromContext(work).committed(rows)
		mu.Lock()
		defer mu.Unlock()
		for _, i := range auto {
			col := t.Info.Columns[i].Name
			for _, row := range rows {
				if n, ok := row[i].(int64); ok && n > result.maxima[col] {
					result.maxima[col] = n
				}
			}
		}
		copied += int64(len(rows))
		m.log.Dataf("%s 已复制 %d 行", name, copied)
		return nil
	}
	result.committed, result.failedBatch, result.err = runMySQLStream(ctx, parallel, stream, write)
}

func (m *Migrator) validatePGMySQLTables(ctx context.Context, plan *PGMySQLPreflight, report *MigrationReport, counts map[string]int64) bool {
	parallel := 1
	if m.isMySQLFullLoad() {
		parallel = m.cfg.MaxParallel
	}
	results := make([]*partitionRowCheck, len(plan.tables))
	taskErr := runMySQLTableWorkers(ctx, parallel, len(plan.tables), func(work context.Context, i int) error {
		table := plan.tables[i].Info.TableName
		if plan.objectBlocked(tableRef(table)) {
			return nil
		}
		check := m.partitionCheckForTable(work, table)
		if check == nil {
			target := m.objName(table)
			src, se := m.reader.CountRows(work, table)
			var dst int64
			var de error
			if !isMigrationTaskError(se) {
				dst, de = m.writer.CountRows(work, target)
			}
			check = &partitionRowCheck{
				count:   TableRowCount{Table: target, Src: src, Dst: dst, Match: se == nil && de == nil && src == dst},
				readErr: countReadError(se, de),
			}
		}
		results[i] = check
		if isMigrationTaskError(check.readErr) {
			return check.readErr
		}
		return nil
	})
	for i, check := range results {
		if check == nil {
			continue
		}
		table := plan.tables[i].Info.TableName
		rc, readErr, detail := check.count, check.readErr, check.mismatch
		if isMigrationTaskError(readErr) {
			report.addDataIssue(table, rc.Table, rowCountError, readErr.Error())
			continue
		}
		copied := counts[table]
		rc.Match = rc.Match && rc.Src == copied
		if !rc.Match {
			if detail == "" {
				detail = fmt.Sprintf("行数校验失败：源=%d 目标本次行数=%d 已提交=%d 读取错误=%v", rc.Src, rc.Dst, copied, readErr)
			}
			report.Data.Success--
			report.Data.Failed++
			report.Data.Items = append(report.Data.Items, ObjectResult{Name: table, Error: detail})
			m.log.Errorf("行数校验失败 [%s]: %s", table, detail)
		}
		report.addRowCount(table, rc.Table, rc, readErr, detail)
	}
	if taskErr != nil {
		m.stopMigrationTask(ctx, taskErr)
		return false
	}
	return true
}
