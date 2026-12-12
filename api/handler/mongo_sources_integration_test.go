package handler

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"dbgold/driver/mongodb"
	"dbgold/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Each enabled product supplies a dedicated read-only connection and one
// pre-existing non-empty fixture. No source fixture DDL or DML is issued.
func TestMongoSourcesIntegration(t *testing.T) {
	for _, product := range []string{
		"mysql", "sqlserver", "oracle", "dameng", "oscar",
		"postgres", "gaussdb", "highgo", "vastbase", "gbase", "seabox", "kingbase",
	} {
		t.Run(product, func(t *testing.T) {
			key := "DBGOLD_MONGO_TEST_SOURCE_" + strings.ToUpper(product)
			raw := os.Getenv(key)
			if os.Getenv("DBGOLD_MONGO_TEST_ALLOW_WRITE") != "1" || raw == "" {
				t.Skipf("set DBGOLD_MONGO_TEST_ALLOW_WRITE=1 and %s to enable this source", key)
			}
			var fixture struct {
				Host     string `json:"host"`
				Port     int    `json:"port"`
				Database string `json:"database"`
				Username string `json:"username"`
				Password string `json:"password"`
				Schema   string `json:"schema"`
				Table    string `json:"table"`
			}
			if json.Unmarshal([]byte(raw), &fixture) != nil {
				t.Fatalf("%s must be a JSON object with connection fields and table", key)
			}
			require.NotEmpty(t, fixture.Host)
			require.True(t, fixture.Port > 0 && fixture.Port <= 65535)
			require.NotEmpty(t, fixture.Username)
			if product != "dameng" {
				require.NotEmpty(t, fixture.Database)
			}
			table := fixture.Table
			require.True(t, table != "" && table == strings.TrimSpace(table) && !strings.ContainsAny(table, ",*?[]\\\x00"),
				"provide one exact table name, without patterns")
			scope := fixture.Schema
			switch product {
			case "mysql", "sqlserver":
				require.Empty(t, scope, "use database and a unique unqualified table name for this source")
			case "oracle", "dameng":
				if scope == "" {
					scope = fixture.Username
				}
			}
			src := &store.Connection{DBType: product, Host: fixture.Host, Port: fixture.Port,
				Database: fixture.Database, Username: fixture.Username, Password: fixture.Password}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			reader, err := buildSrcReaderContext(ctx, src, scope, source.ConnPoolConfig{MaxOpenConns: 2}, "mongodb")
			if err != nil {
				t.Fatalf("could not open the %s fixture, check %s and the source driver", product, key)
			}
			defer reader.Close()

			db := isolatedMongoSourceTarget(t, ctx, table)
			cfg := datamigrate.MongoConfig{Mode: "include", Filter: table, WriteMode: "protect", PageSize: 1000, MaxParallel: 1}
			job := &datamigrate.Job{LogCh: make(chan string, 4096)}
			report := datamigrate.RunMongo(ctx, cfg, reader, db, job)
			p := report.MongoPreflight
			require.NotNil(t, p)
			require.Len(t, p.Tables, 1, p.Error)
			result := p.Tables[0]
			require.Equal(t, "done", result.Status, result.Error)
			require.True(t, p.Ready)
			require.Equal(t, db.Name(), p.Database)
			require.Equal(t, table, result.Table)
			require.Equal(t, table, result.Collection)
			require.False(t, report.HasFailures())
			require.Equal(t, 1, report.Tables.Success)
			require.Equal(t, 1, report.Data.Success)
			require.Positive(t, result.SourceRows, "the fixture must contain data")
			require.Zero(t, result.Baseline)
			require.Equal(t, result.SourceRows, result.Committed)
			require.Equal(t, result.SourceRows, result.Added)
			collection := db.Collection(table)
			actual, err := collection.CountDocuments(ctx, bson.D{})
			require.NoError(t, err)
			require.Equal(t, result.SourceRows, actual)
			require.Equal(t, []datamigrate.TableRowCount{{Table: table, Src: result.SourceRows, Dst: actual, Match: true}}, report.RowCounts)

			// Check a stored document independently of reported counts.
			doc, err := collection.FindOne(ctx, bson.D{}).Raw()
			require.NoError(t, err)
			scanner, ok := reader.(validation.Scanner)
			require.True(t, ok)
			meta, err := scanner.DescribeValidationTable(ctx, table)
			require.NoError(t, err)
			for _, column := range meta.Columns {
				require.NotZero(t, doc.Lookup(column.Name).Type, "missing field %s", column.Name)
			}
			id := doc.Lookup("_id")
			switch len(meta.PrimaryKey) {
			case 0:
				_, ok := id.ObjectIDOK()
				require.True(t, ok)
			case 1:
				require.True(t, id.Equal(doc.Lookup(meta.PrimaryKey[0])))
			default:
				composite, ok := id.DocumentOK()
				require.True(t, ok)
				parts, err := composite.Elements()
				require.NoError(t, err)
				require.Len(t, parts, len(meta.PrimaryKey))
				for i, name := range meta.PrimaryKey {
					require.Equal(t, name, parts[i].Key())
					require.True(t, parts[i].Value().Equal(doc.Lookup(name)))
				}
			}
		})
	}
}

func mongoIntegrationTarget(t *testing.T) *store.Connection {
	t.Helper()
	port, err := strconv.Atoi(os.Getenv("DBGOLD_MONGO_TEST_PORT"))
	require.NoError(t, err, "set DBGOLD_MONGO_TEST_PORT")
	return &store.Connection{
		DBType: "mongodb", Host: os.Getenv("DBGOLD_MONGO_TEST_HOST"), Port: port,
		Username: os.Getenv("DBGOLD_MONGO_TEST_USERNAME"), Password: os.Getenv("DBGOLD_MONGO_TEST_PASSWORD"),
		MongoAuthSource: os.Getenv("DBGOLD_MONGO_TEST_AUTH_SOURCE"), MongoReplicaSet: os.Getenv("DBGOLD_MONGO_TEST_REPLICA_SET"),
		MongoSeeds: os.Getenv("DBGOLD_MONGO_TEST_SEEDS"), MongoTLS: os.Getenv("DBGOLD_MONGO_TEST_TLS") == "1",
	}
}

func isolatedMongoSourceTarget(t *testing.T, ctx context.Context, tables ...string) *mongo.Database {
	t.Helper()
	if os.Getenv("DBGOLD_MONGO_TEST_ALLOW_WRITE") != "1" {
		t.Skip("set DBGOLD_MONGO_TEST_ALLOW_WRITE=1 to create an isolated MongoDB test database")
	}
	client, err := mongodb.Open(ctx, connectionOptions(mongoIntegrationTarget(t)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mongodb.Close(client)) })

	// The target name is never accepted from the environment. Check absence,
	// create a unique marker and check it again before dropping this database.
	name := "dbgold_" + uuid.NewString()
	db := client.Database(name)
	filter := bson.D{{Key: "name", Value: name}}
	names, err := client.ListDatabaseNames(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, names)
	collections, err := db.ListCollectionNames(ctx, bson.D{})
	require.NoError(t, err)
	require.Empty(t, collections)
	marker := "owner_" + uuid.NewString()
	require.NoError(t, db.CreateCollection(ctx, marker))
	t.Cleanup(func() {
		clean, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		collections, err := db.ListCollectionNames(clean, bson.D{})
		require.NoError(t, err)
		require.Contains(t, collections, marker, "refusing to drop unrecognized database %s", name)
		for _, c := range collections {
			require.True(t, c == marker || slices.Contains(tables, c), "unexpected collection in %s, refusing cleanup", name)
		}
		require.NoError(t, db.Drop(clean), "clean up %s", name)
		remaining, err := client.ListDatabaseNames(clean, filter)
		require.NoError(t, err)
		require.Empty(t, remaining, "test database %s still exists", name)
	})
	return db
}
