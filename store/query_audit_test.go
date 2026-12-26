package store

import (
	"dbgold/config"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestQueryAuditTargetUpgrade(t *testing.T) {
	cfg := &config.Config{SQLitePath: filepath.Join(t.TempDir(), "old.db")}
	legacy, err := gorm.Open(sqlite.Open(cfg.SQLitePath), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, legacy.Exec(`CREATE TABLE query_audits (
		id integer PRIMARY KEY AUTOINCREMENT, owner_id integer NOT NULL, connection_id integer NOT NULL,
		connection_name text NOT NULL, db_type text NOT NULL, catalog text, namespace text, sql_text text NOT NULL,
		statement_type text NOT NULL, risk_level text NOT NULL, confirmed numeric NOT NULL, status text NOT NULL,
		duration_ms integer, row_count integer, affected_rows integer, truncated numeric, error_text text,
		client_ip text, created_at datetime NOT NULL)`).Error)
	require.NoError(t, legacy.Exec(`INSERT INTO query_audits
		(owner_id,connection_id,connection_name,db_type,sql_text,statement_type,risk_level,confirmed,status,created_at)
		VALUES (1,17,'old','mysql','SELECT 1','select','readonly',0,'success',CURRENT_TIMESTAMP),
		       (1,17,'old','mysql','SELECT missing','select','readonly',0,'failed',CURRENT_TIMESTAMP)`).Error)
	db, err := legacy.DB()
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, InitWithError(cfg))
	t.Cleanup(func() { require.NoError(t, Close()) })
	rows, err := ListQueryAudits(QueryAuditFilter{OwnerID: 1})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "SELECT missing", rows[0].SQLText)
	require.Equal(t, "SELECT 1", rows[1].SQLText)
	require.Nil(t, rows[0].TargetToken)
	require.Nil(t, rows[1].TargetToken)
}

func TestQueryAuditVisibilityAndCleanup(t *testing.T) {
	Init(&config.Config{SQLitePath: ":memory:"})
	userA := User{Username: "query-a", Password: "hash", Enabled: true}
	userB := User{Username: "query-b", Password: "hash", Enabled: true}
	require.NoError(t, DB.Create(&userA).Error)
	require.NoError(t, DB.Create(&userB).Error)

	old := QueryAudit{OwnerID: userA.ID, ConnectionID: 1, ConnectionName: "old", DBType: "mysql", SQLText: "SELECT 1", StatementType: "select", RiskLevel: "readonly", Status: "success", CreatedAt: time.Now().Add(-100 * 24 * time.Hour)}
	recentA := QueryAudit{OwnerID: userA.ID, ConnectionID: 1, ConnectionName: "a", DBType: "postgres", SQLText: "SELECT 2", StatementType: "select", RiskLevel: "readonly", Status: "success", CreatedAt: time.Now()}
	recentB := QueryAudit{OwnerID: userB.ID, ConnectionID: 2, ConnectionName: "b", DBType: "gaussdb", SQLText: "UPDATE t SET v=1", StatementType: "update", RiskLevel: "write", Status: "failed", CreatedAt: time.Now()}
	for _, audit := range []*QueryAudit{&old, &recentA, &recentB} {
		require.NoError(t, CreateQueryAudit(audit))
	}

	mine, err := ListQueryAudits(QueryAuditFilter{OwnerID: userA.ID, Limit: 50})
	require.NoError(t, err)
	require.Len(t, mine, 2)
	require.Equal(t, "query-a", mine[0].Username)

	all, err := ListQueryAudits(QueryAuditFilter{AllOwners: true, Limit: 50})
	require.NoError(t, err)
	require.Len(t, all, 3)

	deleted, err := CleanupExpiredQueryAudits(time.Now().Add(-90 * 24 * time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
}
