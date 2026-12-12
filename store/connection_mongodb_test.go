package store

import (
	"bytes"
	"log"
	"path/filepath"
	"testing"

	"dbgold/config"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMongoConnectionUpgradePreservesSQLConnections(t *testing.T) {
	cfg := &config.Config{SQLitePath: filepath.Join(t.TempDir(), "old.db")}
	legacy, err := gorm.Open(sqlite.Open(cfg.SQLitePath), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, legacy.Exec(`CREATE TABLE connections (
		id integer PRIMARY KEY AUTOINCREMENT, owner_id integer NOT NULL DEFAULT 0, name text NOT NULL,
		db_type text NOT NULL, host text NOT NULL, port integer NOT NULL, database text NOT NULL,
		username text NOT NULL, password text NOT NULL, env text DEFAULT '', created_at datetime
	)`).Error)
	require.NoError(t, legacy.Exec(`INSERT INTO connections (name, db_type, host, port, database, username, password)
		VALUES ('saved', 'mysql', 'localhost', 3306, 'app', 'reader', 'test-only')`).Error)
	db, err := legacy.DB()
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, InitWithError(cfg))
	t.Cleanup(func() { require.NoError(t, Close()) })

	saved, err := GetConnection(1)
	require.NoError(t, err)
	require.Equal(t, "mysql", saved.DBType)
	require.Equal(t, "app", saved.Database)
	require.Equal(t, "test-only", saved.Password)
	require.Empty(t, saved.MongoSeeds)
	require.Empty(t, saved.MongoAuthSource)
	require.Empty(t, saved.MongoReplicaSet)
	require.False(t, saved.MongoTLS)
	updated, err := UpdateConnectionDatabase(saved, "other")
	require.NoError(t, err)
	require.Equal(t, "other", updated.Database)
}

func TestMongoConnectionPasswordExcludedFromSQLTrace(t *testing.T) {
	require.NoError(t, InitWithError(&config.Config{SQLitePath: ":memory:"}))
	t.Cleanup(func() { require.NoError(t, Close()) })
	var trace bytes.Buffer
	DB.Logger = logger.New(log.New(&trace, "", 0), logger.Config{LogLevel: logger.Info})
	c := &Connection{DBType: "mongodb", Host: "db", Port: 27017, Username: "tester", Password: "test-secret-one"}
	require.NoError(t, CreateConnection(c))
	require.NoError(t, UpdateConnection(c.ID, map[string]any{"password": "test-secret-two"}))
	saved, err := GetConnection(c.ID)
	require.NoError(t, err)
	require.Equal(t, "test-secret-two", saved.Password)
	require.Contains(t, trace.String(), "INSERT")
	require.Contains(t, trace.String(), "UPDATE")
	require.NotContains(t, trace.String(), "test-secret")
}
