package handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// These fixtures are opt-in and run only on explicitly designated loopback
// test servers. Each table name is random, and cleanup follows successful CREATE.
func TestMongoRoundTripIntegration(t *testing.T) {
	if os.Getenv("DBGOLD_MONGO_TEST_ALLOW_WRITE") != "1" {
		t.Skip("requires isolated writable SQL and MongoDB deployments")
	}
	for _, product := range []string{"mysql", "postgres"} {
		t.Run(product, func(t *testing.T) {
			rawPort := os.Getenv("DBGOLD_MONGO_TEST_" + strings.ToUpper(product) + "_PORT")
			if rawPort == "" {
				t.Skip("set the loopback source test port")
			}
			ctx := t.Context()
			port, err := strconv.Atoi(rawPort)
			require.NoError(t, err)
			src := &store.Connection{DBType: product, Host: "127.0.0.1", Port: port, Database: "dbgold_mongotest", Username: "root", Password: os.Getenv("DBGOLD_MONGO_TEST_SQL_PASSWORD")}
			if product == "postgres" {
				src.Username = "postgres"
			}
			sqlDB, err := sql.Open(product, buildDSN(src))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			token := "mg" + strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
			orders, empty, part, bad := token+"orders", token+"empty", token+"part", token+"bad"
			create := func(name, ddl string) {
				t.Helper()
				_, err := sqlDB.ExecContext(ctx, "CREATE TABLE "+name+ddl)
				require.NoError(t, err)
				t.Cleanup(func() { _, e := sqlDB.Exec("DROP TABLE " + name); require.NoError(t, e) })
			}
			exec := func(query string) {
				t.Helper()
				_, err := sqlDB.ExecContext(ctx, query)
				require.NoError(t, err, query)
			}
			if product == "mysql" {
				create(orders, "(id INT PRIMARY KEY, title VARCHAR(32), payload JSON, amount DECIMAL(38,4), stamp DATETIME(6), rawbytes LONGBLOB)")
				create(part, "(id INT PRIMARY KEY) PARTITION BY RANGE (id) (PARTITION p0 VALUES LESS THAN (3), PARTITION p1 VALUES LESS THAN MAXVALUE)")
			} else {
				create(orders, "(id INT PRIMARY KEY, title VARCHAR(32), payload JSONB, amount NUMERIC(38,4), stamp TIMESTAMP(6), rawbytes BYTEA)")
				create(part, "(id INT PRIMARY KEY) PARTITION BY RANGE (id)")
				exec("CREATE TABLE " + part + "lo PARTITION OF " + part + " FOR VALUES FROM (MINVALUE) TO (3)")
				exec("CREATE TABLE " + part + "hi PARTITION OF " + part + " FOR VALUES FROM (3) TO (MAXVALUE)")
			}
			create(empty, "(id INT PRIMARY KEY)")
			create(bad, "(_id INT, id INT PRIMARY KEY)")
			exec("INSERT INTO " + orders + " VALUES (1,'中文','{\"data\":[true,9007199254740993]}',1234567890123456789012345678901234.1234,'2026-01-01 01:02:03.123456',NULL),(2,NULL,NULL,NULL,NULL,NULL)")
			exec("INSERT INTO " + part + " VALUES (1),(2),(3),(4)")
			db := isolatedMongoSourceTarget(t, ctx, orders, empty, part, bad)
			dst := mongoIntegrationTarget(t)
			dst.Database = db.Name()
			t.Run("temporary_catalogs", func(t *testing.T) {
				selected := isolatedMongoSourceTarget(t, t.Context(), orders)
				savedSrc, savedDst := *src, *dst
				savedSrc.Database = "dbgold_unused_" + token
				setupMongoTaskTest(t, &savedSrc, &savedDst)
				scope := &migrationSelection{
					SourceCatalog: src.Database, SourceDefaultCatalog: savedSrc.Database,
					TargetCatalog: selected.Name(), TargetDefaultCatalog: savedDst.Database,
				}
				req := startDataMigrationRequest{
					SrcConnID: savedSrc.ID, DstConnID: savedDst.ID, Scope: scope,
					SrcDatabase: src.Database, MigrateMode: "include", TableFilter: orders,
					MongoExpectedTarget: &mongoExpectedTarget{Host: dst.Host, Port: dst.Port, Database: selected.Name(),
						MongoReplicaSet: dst.MongoReplicaSet, MongoTLS: dst.MongoTLS, MongoSeeds: dst.MongoSeeds},
				}
				if product == "postgres" {
					scope.SourceSchema, req.SrcDatabase = "public", "public"
				}
				var preview datamigrate.MigrationReport
				require.NoError(t, json.Unmarshal(requestMongoTask(t, PreflightDataMigration, req, http.StatusOK), &preview))
				require.NotNil(t, preview.MongoPreflight)
				require.True(t, preview.MongoPreflight.Ready, "%+v", preview.MongoPreflight)
				require.Equal(t, selected.Name(), preview.MongoPreflight.Database)
				report := runMongoHTTP(t, req, "done")
				require.Equal(t, selected.Name(), report.MongoPreflight.Database)
				count, err := selected.Collection(orders).CountDocuments(t.Context(), bson.D{})
				require.NoError(t, err)
				require.EqualValues(t, 2, count)
				names, err := db.ListCollectionNames(t.Context(), bson.D{})
				require.NoError(t, err)
				require.NotContains(t, names, orders)
			})
			setupMongoTaskTest(t, src, dst)
			req := startDataMigrationRequest{SrcConnID: src.ID, DstConnID: dst.ID, MigrateMode: "include", TableFilter: strings.Join([]string{orders, part, empty}, ","), PageSize: 2}
			preflight := func() *datamigrate.MongoPreflight {
				var response datamigrate.MigrationReport
				require.NoError(t, json.Unmarshal(requestMongoTask(t, PreflightDataMigration, req, http.StatusOK), &response))
				require.NotNil(t, response.MongoPreflight)
				return response.MongoPreflight
			}
			p := preflight()
			require.True(t, p.Ready, "%+v", p)
			require.Len(t, p.Tables, 3)
			names, err := db.ListCollectionNames(ctx, bson.D{})
			require.NoError(t, err)
			require.Len(t, names, 1, "manual preflight must leave only the marker")
			lock, err := mongoScope(ctx, dst, db.Client())
			require.NoError(t, err)
			require.NoError(t, store.AcquireMigrationScope(lock, "another-task"))
			require.True(t, preflight().Ready)
			require.Contains(t, runMongoHTTP(t, req, "failed").MongoPreflight.Error, "锁定")
			require.NoError(t, store.ReleaseMigrationScope(lock, "another-task"))
			report := runMongoHTTP(t, req, "done")
			require.Len(t, report.RowCounts, 3)
			require.Contains(t, report.RowCounts, datamigrate.TableRowCount{Table: part, Src: 4, Dst: 4, Match: true})
			names, err = db.ListCollectionNames(ctx, bson.D{})
			require.NoError(t, err)
			require.Contains(t, names, empty)
			collection := db.Collection(orders)
			doc, err := collection.FindOne(ctx, bson.M{"_id": 1}).Raw()
			require.NoError(t, err)
			require.Equal(t, "中文", doc.Lookup("title").StringValue())
			require.EqualValues(t, 9007199254740993, doc.Lookup("payload", "data", "1").Int64())
			require.Equal(t, "1234567890123456789012345678901234.1234", doc.Lookup("amount").StringValue())
			require.Equal(t, "2026-01-01T01:02:03.123456", doc.Lookup("stamp").StringValue())
			require.Equal(t, bson.TypeNull, doc.Lookup("rawbytes").Type)

			// Only the first of two documents with a missing "email" can enter a
			// non-sparse unique index. Include mode must let the server decide.
			exec("INSERT INTO " + empty + " VALUES (5),(6)")
			_, err = db.Collection(empty).Indexes().CreateOne(ctx, mongo.IndexModel{
				Keys: bson.D{{Key: "email", Value: 1}}, Options: options.Index().SetUnique(true),
			})
			require.NoError(t, err)
			req.TableFilter, req.MongoWriteMode = empty, "append"
			require.True(t, preflight().Ready)
			report = runMongoHTTP(t, req, "failed")
			partial := report.MongoPreflight.Tables[0]
			require.EqualValues(t, 1, partial.Committed)
			require.EqualValues(t, 1, partial.Added)
			require.Contains(t, partial.Error, "E11000")

			// A real MongoDB JSON Schema validator must also run during insert.
			require.NoError(t, db.RunCommand(ctx, bson.D{
				{Key: "collMod", Value: empty},
				{Key: "validator", Value: bson.M{"$jsonSchema": bson.M{"required": bson.A{"unavailable"}}}},
			}).Err())
			require.True(t, preflight().Ready)
			report = runMongoHTTP(t, req, "failed")
			require.Equal(t, "121", report.DataIssues[0].DriverError.Code)
			require.Zero(t, report.MongoPreflight.Tables[0].Committed)
			req.TableFilter, req.MongoWriteMode = orders, "protect"
			require.False(t, preflight().Ready)
			require.Contains(t, runMongoHTTP(t, req, "failed").MongoPreflight.Error, "全部")
			req.MongoWriteMode = "append"
			report = runMongoHTTP(t, req, "failed")
			require.EqualValues(t, 2, report.MongoPreflight.Tables[0].Baseline)
			require.Len(t, report.DataIssues, 1)
			require.NotNil(t, report.DataIssues[0].DriverError)
			require.Equal(t, "11000", report.DataIssues[0].DriverError.Code)
			require.Contains(t, report.DataIssues[0].Message, "E11000")
			require.Equal(t, 1, report.MongoPreflight.Tables[0].FailedBatch)
			req.TableFilter = part
			exec("UPDATE " + part + " SET id=id+10")
			report = runMongoHTTP(t, req, "done")
			require.EqualValues(t, 4, report.MongoPreflight.Tables[0].Baseline)
			require.EqualValues(t, 4, report.MongoPreflight.Tables[0].Added)

			req.TableFilter = orders + "," + bad
			req.MongoWriteMode = "overwrite"
			exec("UPDATE " + orders + " SET title='updated' WHERE id=1")
			report = runMongoHTTP(t, req, "failed")
			require.Equal(t, 1, report.Tables.Success)
			require.Equal(t, 1, report.Tables.Failed)
			doc, err = collection.FindOne(ctx, bson.M{"_id": 1}).Raw()
			require.NoError(t, err)
			require.Equal(t, "updated", doc.Lookup("title").StringValue())
			req.TableFilter = orders
			binaryCast := ""
			if product == "postgres" {
				binaryCast = "::bytea"
			}
			exec("UPDATE " + orders + " SET rawbytes=repeat('b',9437184)" + binaryCast + " WHERE id=2")
			runMongoHTTP(t, req, "done")
			doc, err = collection.FindOne(ctx, bson.M{"_id": 2}).Raw()
			require.NoError(t, err)
			_, data := doc.Lookup("rawbytes").Binary()
			require.Len(t, data, 9<<20)
			exec("UPDATE " + orders + " SET rawbytes=repeat('b',16777216)" + binaryCast + " WHERE id=2")
			report = runMongoHTTP(t, req, "failed")
			require.Contains(t, report.MongoPreflight.Tables[0].Error, "16 MiB")
			require.Empty(t, report.MongoPreflight.Tables[0].TemporaryCollection)
			doc, err = collection.FindOne(ctx, bson.M{"_id": 2}).Raw()
			require.NoError(t, err)
			_, data = doc.Lookup("rawbytes").Binary()
			require.Len(t, data, 9<<20, "overwrite failure must preserve the old collection")
			if product == "postgres" {
				checkMongoCancellation(t, sqlDB, orders, req, lock)
				// Cancellation during automatic preflight must not replace data.
				doc, err = collection.FindOne(ctx, bson.M{"_id": 2}).Raw()
				require.NoError(t, err)
				_, data = doc.Lookup("rawbytes").Binary()
				require.Len(t, data, 9<<20)
			}
			req.TableFilter = token + "missing"
			require.Contains(t, runMongoHTTP(t, req, "failed").MongoPreflight.Error, "没有匹配")
		})
	}
}

// Hold a lock on a disposable fixture until the task is observably waiting in
// PostgreSQL, then cancel through the same endpoint as the task centre.
func checkMongoCancellation(t *testing.T, sqlDB *sql.DB, table string, req startDataMigrationRequest, lock string) {
	t.Helper()
	tx, err := sqlDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	var started struct {
		ID string `json:"job_id"`
	}
	require.NoError(t, json.Unmarshal(requestMongoTask(t, StartDataMigration, req, http.StatusOK), &started))
	job := datamigrate.Registry.Get(started.ID)
	require.NotNil(t, job)
	defer job.Cancel()
	require.Eventually(t, func() bool {
		var waiting bool
		err := tx.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation=$1::regclass AND NOT granted)", table).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 20*time.Millisecond)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("userID", uint(7))
	c.Set("role", "user")
	c.Params = gin.Params{{Key: "jobID", Value: started.ID}}
	CancelDataMigration(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Eventually(t, func() bool { return datamigrate.Registry.Get(started.ID) == nil }, 10*time.Second, 20*time.Millisecond)
	saved, err := store.GetDataMigrationJob(started.ID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", saved.Status)
	record, err := store.GetDataMigrationReport(started.ID)
	require.NoError(t, err)
	require.Contains(t, record.ReportJSON, "任务已取消")
	require.NoError(t, store.AcquireMigrationScope(lock, "after-cancel"))
	require.NoError(t, store.ReleaseMigrationScope(lock, "after-cancel"))
}
