package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/driver/mongodb"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Bind an interactive confirmation to the endpoint the user actually saw.
// The saved connection remains the only source of driver settings.
type mongoExpectedTarget struct {
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Database        string `json:"database"`
	MongoReplicaSet string `json:"mongo_replica_set"`
	MongoSeeds      string `json:"mongo_seeds"`
	MongoTLS        bool   `json:"mongo_tls"`
}

func (req *startDataMigrationRequest) resolveMongoOptions(src, dst *store.Connection) error {
	if dst.DBType != "mongodb" {
		if req.MongoWriteMode != "" || req.MongoExpectedTarget != nil {
			return errors.New("MongoDB 写入选项仅适用于 MongoDB 目标")
		}
		return nil
	}
	if len(req.MigrateObjects)+len(req.ViewNames)+len(req.TableNames) != 0 {
		return errors.New("MongoDB 仅支持普通表迁移，请使用表筛选条件")
	}
	if req.MongoExpectedTarget != nil {
		saved := mongoExpectedTarget{
			Host: dst.Host, Port: dst.Port, Database: dst.Database,
			MongoReplicaSet: dst.MongoReplicaSet, MongoSeeds: dst.MongoSeeds, MongoTLS: dst.MongoTLS,
		}
		if *req.MongoExpectedTarget != saved {
			return errors.New("MongoDB 目标连接已变化，请刷新并重新确认")
		}
	}
	if !isSupportedPair(src.DBType, dst.DBType) {
		return errors.New("不支持该源库到 MongoDB 的迁移")
	}
	if err := mongodb.ValidateDatabase(dst.Database); err != nil {
		return err
	}
	if err := mongodb.ValidateOptions(connectionOptions(dst)); err != nil {
		return err
	}
	cfg, err := req.mongoConfig().Normalized()
	if err != nil {
		return err
	}
	req.MongoWriteMode, req.PageSize, req.MaxParallel = cfg.WriteMode, cfg.PageSize, cfg.MaxParallel
	sqlDDL := req.TargetSchema != "" || req.LowerCaseNames || req.Distributed || req.UseNvarchar2 || req.CharInLength ||
		req.ChangeOwner != nil && *req.ChangeOwner || req.MigrateTriggers != nil && *req.MigrateTriggers ||
		req.StripViewSchemas != "" || len(req.PGMySQLNumericOverrides)+len(req.ExcludedObjects) > 0
	sqlCopy := req.OverwriteExisting || req.CreateMissingOnly || req.ValidateData || req.IntraTableParallel > 1 ||
		req.DamengWriteStrategy != "" || req.MySQLReadStrategy != "" || req.OracleReadStrategy != ""
	if sqlDDL || sqlCopy || req.MigrateContent != "" && req.MigrateContent != "both" {
		return errors.New("MongoDB 仅支持表数据全量迁移，请移除 SQL 专属选项并通过 mongo_write_mode 设置写入策略")
	}
	// Oracle connection.Database is a service, not an owner.
	if req.SrcDatabase == "" && (src.DBType == "oracle" || src.DBType == "dameng") {
		req.SrcDatabase = src.Username
	}
	return nil
}

func listMongoCollections(c *gin.Context, conn *store.Connection) {
	name := c.Query("database")
	if name == "" {
		name = conn.Database
	}
	if err := mongodb.ValidateDatabase(name); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx := c.Request.Context()
	client, err := mongodb.Open(ctx, connectionOptions(conn))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer mongodb.Close(client)
	names, err := client.Database(name).ListCollectionNames(ctx, bson.D{{Key: "type", Value: "collection"}})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	names = slices.DeleteFunc(names, func(s string) bool { return strings.HasPrefix(s, "system.") })
	slices.Sort(names)
	c.JSON(http.StatusOK, names)
}

// Discover the actual topology so a different seed order cannot bypass the
// migration lock. The standalone scope uses the same canonical host as SQL jobs.
func mongoScope(ctx context.Context, conn *store.Connection, client *mongo.Client) (string, error) {
	var hello struct {
		Set      string   `bson:"setName"`
		Hosts    []string `bson:"hosts"`
		Msg      string   `bson:"msg"`
		Writable bool     `bson:"isWritablePrimary"`
	}
	if err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return "", fmt.Errorf("读取 MongoDB 拓扑: %w", err)
	}
	if hello.Msg == "isdbgrid" {
		return "", errors.New("暂不支持 MongoDB 分片集群")
	}
	if !hello.Writable {
		return "", errors.New("MongoDB 当前节点不可写")
	}
	if hello.Set != "" {
		slices.Sort(hello.Hosts)
		return repair.Hash([]any{"mongodb", hello.Set, hello.Hosts, strings.ToLower(conn.Database)}), nil
	}
	standalone := *conn
	standalone.Database = strings.ToLower(conn.Database)
	return migrationScope(&standalone, ""), nil
}

func (req startDataMigrationRequest) mongoConfig() datamigrate.MongoConfig {
	return datamigrate.MongoConfig{Mode: req.MigrateMode, Filter: req.TableFilter, WriteMode: req.MongoWriteMode, PageSize: req.PageSize, MaxParallel: req.MaxParallel}
}

func preflightMongoTask(c *gin.Context, src, dst *store.Connection, req startDataMigrationRequest) {
	report := executeMongoTask(c.Request.Context(), nil, nil, src, dst, req.SrcDatabase, req.mongoConfig())
	c.JSON(http.StatusOK, gin.H{"ready": report.MongoPreflight.Ready, "mongo_preflight": report.MongoPreflight})
}

func runMongoTask(ctx context.Context, job *datamigrate.Job, j *store.DataMigrationJob, src, dst *store.Connection, p migrationParams) {
	cfg := datamigrate.MongoConfig{Mode: p.MigrateMode, Filter: p.TableFilter, WriteMode: j.MongoWriteMode, PageSize: p.PageSize, MaxParallel: p.MaxParallel}
	report := executeMongoTask(ctx, job, j, src, dst, p.SrcDatabase, cfg)
	finishDataMigration(ctx, j, report)
}

// A nil job is a read-only manual preflight. Every real job validates again
// while holding the destination lock, and persists even connection failures.
func executeMongoTask(ctx context.Context, job *datamigrate.Job, j *store.DataMigrationJob, src, dst *store.Connection, scope string, cfg datamigrate.MongoConfig) datamigrate.MigrationReport {
	log := datamigrate.NewLogger(nil)
	if job != nil {
		log = datamigrate.NewLogger(job.LogCh)
	}
	failed := func(stage string, err error) datamigrate.MigrationReport {
		message := stage + "失败: " + err.Error()
		if ctx.Err() != nil {
			message = "任务已取消"
		}
		log.Error(message)
		return datamigrate.MongoStartupFailure(dst.Database, cfg.WriteMode, message)
	}
	if err := ctx.Err(); err != nil {
		return failed("启动", err)
	}
	log.Info("连接源数据库…")
	connect, cancel := context.WithTimeout(ctx, 30*time.Second)
	reader, err := buildSrcReaderContext(connect, src, scope, source.ConnPoolConfig{MaxOpenConns: cfg.MaxParallel + 2}, "mongodb")
	cancel()
	if err != nil {
		// A source driver may include its DSN in an initialization error.
		message := err.Error()
		if src.Password != "" {
			message = strings.ReplaceAll(message, src.Password, "***")
		}
		return failed("连接源数据库", errors.New(message))
	}
	defer reader.Close()
	if j != nil {
		if r, ok := reader.(interface{ MigrationSchema() string }); ok && src.DBType != "mysql" {
			j.SourceSchema = r.MigrationSchema()
		}
	}
	log.Info("连接目标数据库 MongoDB…")
	client, err := mongodb.Open(ctx, connectionOptions(dst))
	if err != nil {
		return failed("连接目标数据库", err)
	}
	defer mongodb.Close(client)
	lock, err := mongoScope(ctx, dst, client)
	if err != nil {
		return failed("检查目标数据库", err)
	}
	db := client.Database(dst.Database)
	if job == nil {
		return datamigrate.MigrationReport{MongoPreflight: datamigrate.PreflightMongo(ctx, cfg, reader, db)}
	}
	if err := store.AcquireMigrationScope(lock, j.JobID); err != nil {
		return failed("锁定 MongoDB 目标数据库", err)
	}
	defer func() {
		if e := store.ReleaseMigrationScope(lock, j.JobID); e != nil {
			slog.Error("释放 MongoDB 迁移锁失败", "job", j.JobID, "err", e)
		}
	}()
	return datamigrate.RunMongo(ctx, cfg, reader, db, job)
}
