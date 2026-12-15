package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const mongoBatchBytes = 8 << 20

func RunMongo(ctx context.Context, cfg MongoConfig, reader source.Reader, db *mongo.Database, job *Job) MigrationReport {
	return newMongoRun(cfg, reader, db, job).run(ctx)
}

func MongoStartupFailure(database, mode, message string) MigrationReport {
	report := newMigrationReport()
	report.MongoPreflight = &MongoPreflight{Database: database, WriteMode: mode, Error: message, Tables: []*MongoTableResult{}}
	return report
}

func (m *mongoRun) run(ctx context.Context) MigrationReport {
	metrics := MetricsFromContext(ctx)
	metrics.SetStage("preflight")
	m.prepare(ctx)
	if m.preflight.Error == "" {
		queue := make(chan *mongoTablePlan)
		var workers sync.WaitGroup
		for range min(max(1, m.cfg.MaxParallel), len(m.plans)) {
			workers.Go(func() {
				for t := range queue {
					if ctx.Err() != nil {
						continue
					}
					t.Status = "running"
					w := len(t.Warnings)
					copyCtx, finish := startTableCopy(ctx, t.Table)
					t.cause = m.copyTable(copyCtx, t)
					finish()
					for _, msg := range t.Warnings[w:] {
						m.log.Warnf("%s: %s", t.Table, msg)
					}
					if t.cause != nil {
						t.Status = "failed"
						if ctx.Err() != nil {
							t.Status = "cancelled"
						}
						t.Error = t.cause.Error()
						m.log.Errorf("%s → %s 失败，已确认写入 %d，目标新增 %d: %s", t.Table, t.Collection, t.Committed, t.Added, t.Error)
					} else {
						t.Status = "done"
						m.log.Dataf("%s → %s 完成，源 %d 行，已确认写入 %d，目标新增 %d", t.Table, t.Collection, t.SourceRows, t.Committed, t.Added)
					}
				}
			})
		}
		for _, t := range m.plans {
			if t.Status == "ready" && ctx.Err() == nil {
				queue <- t
			}
		}
		close(queue)
		workers.Wait()
	}
	if ctx.Err() != nil {
		m.preflight.Error = "任务已取消，已提交到正式集合的文档不会回滚"
		m.log.Warn(m.preflight.Error)
	}
	report := newMigrationReport()
	report.MongoPreflight = m.preflight
	for _, t := range m.plans {
		if t.Status == "ready" {
			t.Status, t.Error = "cancelled", m.preflight.Error
			t.cause = errors.New(t.Error)
		}
		report.Tables.Total++
		if t.Status == "done" {
			report.Tables.Success++
		} else {
			report.Tables.Failed++
			obj := objectResultForError(t.Table, "", t.cause)
			obj.Table, obj.TargetTable, obj.Stage = t.Table, t.Collection, "execute"
			obj.CommittedRows, obj.FailedPage = t.Committed, t.FailedBatch
			if t.Status == "blocked" {
				obj.Stage = "preflight"
			}
			report.Tables.Items = append(report.Tables.Items, obj)
		}
		if t.Status == "blocked" {
			continue
		}
		report.Data.Total++
		if t.Status == "done" {
			report.Data.Success++
		} else {
			report.Data.Failed++
			report.addDataFailure(t.Table, t.Collection, copyIssueKind(t.cause), t.cause)
		}
		report.RowCounts = append(report.RowCounts, TableRowCount{Table: t.Table, Src: t.SourceRows, Dst: t.Added, Match: t.Status == "done" && t.SourceRows == t.Committed && t.Committed == t.Added})
	}
	m.log.Donef("MongoDB 迁移结束，成功 %d，失败或受阻 %d", report.Tables.Success, report.Tables.Failed)
	return report
}

func (m *mongoRun) copyTable(ctx context.Context, t *mongoTablePlan) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	// Detect drift between automatic preflight and this worker's first write.
	current, err := m.src.DescribeValidationTable(ctx, t.Table)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(t.meta, current) {
		return fmt.Errorf("源表列或主键已变化")
	}
	spec, err := m.src.PartitionMetadata(ctx, t.Table)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(t.spec, spec) {
		return fmt.Errorf("源表分区已变化")
	}
	if err = checkMongoIdentity(ctx, m.dst, t.Collection, t.targetID); err != nil {
		return err
	}
	name, id := t.Collection, t.targetID
	overwrite := m.cfg.WriteMode == "overwrite"
	if overwrite {
		name = "dbgold_tmp_" + uuid.NewString()
		id = ""
	}
	if id == "" {
		if overwrite {
			t.TemporaryCollection = name
			defer func() {
				if t.TemporaryCollection != "" {
					t.cleanup(m.dst, id)
					// Acknowledged staging writes have not been published.
					t.Added = 0
				}
			}()
		}
		if err = m.dst.create(ctx, name); err != nil {
			// A timeout can lose a successful CREATE response. Without a UUID,
			// cleanup may only report an existing namespace for manual review.
			return fmt.Errorf("创建集合 %s: %w", name, err)
		}
		c, err := m.dst.inspect(ctx, name)
		if err != nil {
			return err
		}
		if c.id == "" {
			return fmt.Errorf("新建集合 %s 不存在", name)
		}
		id = c.id
	}
	if err = checkMongoCount(ctx, m.dst, name, t.Baseline); err != nil {
		return fmt.Errorf("写入前基线核对失败: %w", err)
	}
	batch := 0
	ctx = validation.WithLargeRowScan(ctx)
	for _, leaf := range t.leaves {
		if err = ctx.Err(); err != nil {
			return err
		}
		baseline := t.Baseline + t.Added
		committed := t.Committed
		if t.spec != nil {
			if err = checkMongoCount(ctx, m.dst, name, baseline); err != nil {
				return fmt.Errorf("分区 %s 追加前基线异常: %w", leaf.location.Name, err)
			}
		}
		if err = m.copyLeaf(ctx, t, leaf, name, id, &batch); err != nil {
			if !overwrite {
				// A cancelled or lost acknowledgement is not evidence that no rows landed.
				verify, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				n, e := m.dst.count(verify, name)
				if e == nil {
					t.Added = n - t.Baseline
				} else {
					t.Warnings = append(t.Warnings, "失败后未能复核目标新增数: "+e.Error())
				}
				t.Warnings = append(t.Warnings, "已提交的数据不会回滚，请核对目标集合后再重试")
			}
			return err
		}
		n, err := m.dst.count(ctx, name)
		if err != nil {
			return dataCheckError{rowCountError, err}
		}
		t.Added = n - t.Baseline
		if n-baseline != leaf.rows || t.Committed-committed != leaf.rows {
			return dataCheckError{rowCountMismatch, fmt.Errorf("行数核对失败，分区 %q，源 %d 行，确认写入 %d，实际新增 %d", leaf.location.Name, leaf.rows, t.Committed-committed, n-baseline)}
		}
		if t.spec != nil {
			m.log.Dataf("%s 分区 %s 核对通过，新增 %d", t.Table, leaf.location.Name, n-baseline)
		}
	}
	if t.SourceRows != t.Committed || t.Committed != t.Added {
		return dataCheckError{rowCountMismatch, errors.New("源行数、确认写入数与目标新增数不一致")}
	}
	if err = checkMongoCount(ctx, m.dst, name, t.Baseline+t.Added); err != nil {
		return dataCheckError{verificationError, err}
	}
	if overwrite {
		if err := t.publish(ctx, m.dst, id, t.targetID); err != nil {
			return err
		}
		// Acknowledgements from the staging collection count only once
		// its UUID has been published, including a verified lost reply.
		MetricsFromContext(ctx).add(t.Committed, t.stagedBytes)
		return nil
	}
	return checkMongoIdentity(ctx, m.dst, name, id)
}

func checkMongoCount(ctx context.Context, dst mongoTarget, name string, expected int64) error {
	n, err := dst.count(ctx, name)
	if err != nil {
		return err
	}
	if n != expected {
		return fmt.Errorf("集合 %s 预期 %d 个文档，实际 %d", name, expected, n)
	}
	return nil
}

func (m *mongoRun) copyLeaf(ctx context.Context, t *mongoTablePlan, leaf mongoLeaf, name, id string, batch *int) (err error) {
	var stream validation.RowStream
	if t.spec == nil {
		stream, err = m.src.OpenValidationScan(ctx, t.Table, t.meta.Columns)
	} else {
		stream, err = m.src.OpenPartitionValidationScan(ctx, t.Table, leaf.location, t.meta.Columns)
	}
	if err != nil {
		return err
	}
	defer func() {
		if e := stream.Close(); err == nil {
			err = e
		}
	}()
	docs := make([]bson.Raw, 0, min(1000, m.cfg.PageSize))
	size := 0
	flush := func() error {
		if len(docs) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.cfg.WriteMode != "overwrite" {
			if err := checkMongoIdentity(ctx, m.dst, name, id); err != nil {
				return err
			}
		}
		*batch++
		n, err := m.dst.insert(ctx, name, docs)
		t.Committed += n
		if n > 0 && n <= int64(len(docs)) {
			// Ordered writes may commit a prefix before a later document fails.
			ackBytes := size
			for _, doc := range docs[n:] {
				ackBytes -= len(doc)
			}
			if m.cfg.WriteMode == "overwrite" {
				t.stagedBytes += int64(ackBytes)
			} else {
				MetricsFromContext(ctx).add(n, int64(ackBytes))
			}
		}
		if err == nil && n != int64(len(docs)) {
			err = fmt.Errorf("提交数异常，发送 %d，确认 %d", len(docs), n)
		}
		if err != nil {
			t.FailedBatch = *batch
			return fmt.Errorf("第 %d 批写入失败: %w", *batch, err)
		}
		if *batch == 1 || *batch%100 == 0 {
			m.log.Dataf("%s 第 %d 批，已确认写入 %d/%d", t.Table, *batch, t.Committed, t.SourceRows)
		}
		clear(docs)
		docs = docs[:0]
		size = 0
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := stream.Next(ctx)
		if err == io.EOF {
			return flush()
		}
		if err != nil {
			return fmt.Errorf("读取源行: %w", err)
		}
		doc, err := t.mapping.encode(row)
		if err != nil {
			t.FailedBatch = *batch + 1
			return fmt.Errorf("第 %d 批第 %d 行转换失败: %w", t.FailedBatch, len(docs)+1, err)
		}
		if size+len(doc) > mongoBatchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		docs = append(docs, doc)
		size += len(doc)
		if len(docs) >= m.cfg.PageSize || size >= mongoBatchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
}
