//go:build integration

package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/config"
	"dbgold/datamigrate/cdc"
	"dbgold/datamigrate/cdc/testdata/fixture"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Matrix fixtures own a fresh database and schema. Never use saved connections
// or the application's SQLite database, even for discovery.
type cutoverFixture struct {
	t                  *testing.T
	ctx                context.Context
	source, target     *sql.DB
	src, dst           *store.Connection
	schema, id, sqlite string
}

func newCutoverFixture(t *testing.T, target, mode string) *cutoverFixture {
	t.Helper()
	f := &cutoverFixture{t: t}
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	t.Cleanup(cancel)
	f.ctx = ctx
	name := fmt.Sprintf("itcdc_%x", time.Now().UnixNano())
	port := fixture.MySQLPort
	require.NotEmpty(t, os.Getenv("CDC_MYSQL_PORT"))
	if mode == "file" {
		require.NotEmpty(t, os.Getenv("CDC_MYSQL_FILE_PORT"))
		port = fixture.Port("CDC_MYSQL_FILE_PORT", 0)
	}
	f.src = &store.Connection{DBType: "mysql", OwnerID: 1, Name: "isolated source", Host: "127.0.0.1", Port: port, Database: "cdc_source", Username: "root", Password: "rootpass"}
	admin := openJournalIntegrationDB(t, "mysql", buildDSN(f.src))
	t.Cleanup(func() { admin.Close() })
	var gtid, version, zone, charset string
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT @@global.gtid_mode,version(),@@session.time_zone,@@character_set_server").Scan(&gtid, &version, &zone, &charset))
	require.Equal(t, mode == "gtid", gtid == "ON")
	t.Logf("source=%s charset=%s tz=%s gtid=%s", version, charset, zone, gtid)
	f.exec(admin, "CREATE DATABASE "+name)
	t.Cleanup(func() { _, e := admin.Exec("DROP DATABASE " + name); require.NoError(t, e) })
	f.src.Database = name
	f.source = openJournalIntegrationDB(t, "mysql", buildDSN(f.src))
	t.Cleanup(func() { f.source.Close() })
	f.schema = name
	var auth string
	driver := pgCompatibleDriverName(target)
	if target == "dameng" {
		u, err := url.Parse(os.Getenv("CDC_DAMENG_DSN"))
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1", u.Hostname())
		require.Equal(t, "SYSDBA", u.User.Username())
		password, _ := u.User.Password()
		port, err := strconv.Atoi(u.Port())
		require.NoError(t, err)
		f.dst = &store.Connection{DBType: target, Host: "127.0.0.1", Name: "isolated DM", Port: port, Username: "SYSDBA", Password: password}
		auth, driver, f.schema = " AUTHORIZATION SYSDBA", "dm", strings.ToUpper(name)
	} else {
		if target == "postgres" {
			require.NotEmpty(t, os.Getenv("CDC_POSTGRES_PORT"))
		}
		f.dst = matrixPGConnection(t, target)
	}
	f.dst.OwnerID = 1
	f.target = openJournalIntegrationDB(t, driver, buildDSN(f.dst))
	t.Cleanup(func() { f.target.Close() })
	f.exec(f.target, "CREATE SCHEMA "+f.schema+auth)
	t.Cleanup(func() { _, e := f.target.Exec("DROP SCHEMA " + f.schema + " CASCADE"); require.NoError(t, e) })
	if target == "dameng" {
		var compat string
		require.NoError(t, f.target.QueryRowContext(ctx, "SELECT PARA_VALUE FROM V$DM_INI WHERE PARA_NAME='COMPATIBLE_MODE'").Scan(&compat))
		require.NoError(t, f.target.QueryRowContext(ctx, "SELECT BANNER FROM V$VERSION WHERE ROWNUM=1").Scan(&version))
		require.NoError(t, f.target.QueryRowContext(ctx, "SELECT SF_GET_UNICODE_FLAG(), DBTIMEZONE FROM DUAL").Scan(&charset, &zone))
		t.Logf("target=%s mode=%s charset_flag=%s tz=%s", version, compat, charset, zone)
	} else {
		require.NoError(t, f.target.QueryRowContext(ctx, "SELECT version(),current_setting('server_encoding'),current_setting('TimeZone')").Scan(&version, &charset, &zone))
		t.Logf("target=%s charset=%s tz=%s", version, charset, zone)
		if target == "gaussdb" {
			var compat string
			require.NoError(t, f.target.QueryRowContext(ctx, "SHOW sql_compatibility").Scan(&compat))
			t.Logf("sql_compatibility=%s", compat)
		}
	}
	f.sqlite = filepath.Join(t.TempDir(), "matrix.sqlite")
	require.NoError(t, store.InitWithError(&config.Config{SQLitePath: f.sqlite}))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.CreateConnection(f.src))
	require.NoError(t, store.CreateConnection(f.dst))
	return f
}

func (f *cutoverFixture) exec(db *sql.DB, sqlText string) {
	f.t.Helper()
	_, err := db.ExecContext(f.ctx, sqlText)
	require.NoError(f.t, err, sqlText)
}

func (f *cutoverFixture) createTables(prepared bool) {
	for _, q := range []string{
		"CREATE TABLE orders (id INT AUTO_INCREMENT PRIMARY KEY, amount INT NOT NULL) ENGINE=InnoDB",
		"CREATE TABLE items (oid INT NOT NULL,line_no INT NOT NULL, PRIMARY KEY (oid,line_no), CONSTRAINT item_fk FOREIGN KEY (oid) REFERENCES orders(id)) ENGINE=InnoDB",
		"CREATE TABLE ledger (amount INT) ENGINE=InnoDB",
		"CREATE TABLE unrelated (n INT) ENGINE=InnoDB",
		"INSERT INTO orders(amount) VALUES (10)",
		"INSERT INTO items VALUES(1,1)",
		"INSERT INTO ledger VALUES (1),(1)",
	} {
		f.exec(f.source, q)
	}
	if !prepared {
		return
	}
	key := "serial"
	if f.dst.DBType == "dameng" {
		key = "INT IDENTITY(1,1)"
	}
	q := f.schema + "."
	for _, statement := range []string{
		"CREATE TABLE " + q + "orders (id " + key + " PRIMARY KEY, amount INT NOT NULL)",
		"CREATE TABLE " + q + "items (oid INT NOT NULL,line_no INT NOT NULL, PRIMARY KEY (oid,line_no), CONSTRAINT item_fk FOREIGN KEY (oid) REFERENCES " + q + "orders(id))",
		"CREATE TABLE " + q + "ledger (amount INT)",
		"INSERT INTO " + q + "orders(amount) VALUES(10)",
		"INSERT INTO " + q + "items VALUES(1,1)",
		"INSERT INTO " + q + "ledger VALUES(1)",
		"INSERT INTO " + q + "ledger VALUES(1)",
	} {
		if f.dst.DBType == "dameng" {
			statement = strings.ToUpper(statement)
		}
		f.exec(f.target, statement)
	}
}

func (f *cutoverFixture) call(action gin.HandlerFunc, body any, expected int) []byte {
	f.t.Helper()
	r := incrementalDamengHandler(f.t, f.ctx, action, f.id, body)
	require.Equal(f.t, expected, r.Code, r.Body.String())
	if f.id == "" {
		var result struct {
			Job string `json:"job_id"`
		}
		require.NoError(f.t, json.Unmarshal(r.Body.Bytes(), &result))
		require.NotEmpty(f.t, result.Job)
		f.id = result.Job
		f.t.Cleanup(func() {
			cdc.Registry.Cancel(f.id, "abort")
			require.Eventually(f.t, func() bool { return !cdc.Registry.Running(f.id) }, 5*time.Second, 25*time.Millisecond)
		})
	}
	return r.Body.Bytes()
}

func (f *cutoverFixture) wait(status string) *store.IncrementalMigrationJob {
	f.t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for {
		j, err := store.GetIncrementalJob(f.id)
		require.NoError(f.t, err)
		if j.Status == status {
			return j
		}
		if time.Now().After(deadline) || f.ctx.Err() != nil || j.Status == "failed" || j.Status == "paused_row_conflict" || j.Status == "cutover_blocked" || j.Status == "paused_ddl" || j.Status == "ready_with_warnings" {
			f.t.Fatalf("wanted %s, got %s (%s): %s, %s, %s", status, j.Status, j.Summary, j.LastError, j.ConflictError, j.ValidationJSON+" "+j.BootstrapReport)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (f *cutoverFixture) changes() {
	f.t.Helper()
	tx, err := f.source.BeginTx(f.ctx, nil)
	require.NoError(f.t, err)
	defer tx.Rollback()
	for _, q := range []string{
		"UPDATE orders SET amount=20 WHERE id=1",
		"INSERT INTO ledger VALUES (2)",
		"UPDATE ledger SET amount=3 WHERE amount=1 LIMIT 1",
		"INSERT INTO orders VALUES (500,50)",
		"DELETE FROM orders WHERE id=500",
	} {
		_, err := tx.ExecContext(f.ctx, q)
		require.NoError(f.t, err)
	}
	require.NoError(f.t, tx.Commit())
	rollback, err := f.source.BeginTx(f.ctx, nil)
	require.NoError(f.t, err)
	defer rollback.Rollback()
	_, err = rollback.ExecContext(f.ctx, "INSERT INTO ledger VALUES (99)")
	require.NoError(f.t, err)
	require.NoError(f.t, rollback.Rollback())
}

func (f *cutoverFixture) queryState(amount int) cdc.Position {
	f.t.Helper()
	j := f.wait("running")
	cfg := configFromIncremental(j, f.src, f.dst)
	waitIncrementalDamengCheckpoint(f.t, f.ctx, f.source, cfg)
	cp, ok, e := cdc.LoadTargetCheckpoint(f.ctx, cfg)
	require.NoError(f.t, e)
	require.True(f.t, ok)
	q := f.schema + "."
	for _, check := range []struct {
		query string
		want  int
	}{
		{"SELECT COUNT(*) FROM " + q + "orders", 1},
		{"SELECT amount FROM " + q + "orders WHERE id=1", amount},
		{"SELECT COUNT(*) FROM " + q + "items WHERE oid=1 AND line_no=1", 1},
		{"SELECT COUNT(*) FROM " + q + "ledger", 3},
		{"SELECT COUNT(DISTINCT amount) FROM " + q + "ledger WHERE amount IN (1,2,3)", 3},
	} {
		var value int
		require.NoError(f.t, f.target.QueryRowContext(f.ctx, check.query).Scan(&value))
		require.Equal(f.t, check.want, value, check.query)
	}
	f.t.Logf("checkpoint=%+v order=%d items=1 ledger=[1,2,3]", cp, amount)
	return cp
}

func (f *cutoverFixture) start(start, mode string) {
	f.t.Helper()
	f.createTables(start == "incremental_only")
	req := incrementalRequest{SrcConnID: f.src.ID, DstConnID: f.dst.ID, SrcDatabase: f.src.Database, TargetSchema: f.schema,
		StartMode: start, MigrateMode: "include", TableFilter: "orders,items,ledger", LowerCaseNames: f.dst.DBType != "dameng", BootstrapPolicy: "fail_all"}
	if start == "incremental_only" {
		p, e := cdc.CurrentPosition(f.ctx, f.source)
		require.NoError(f.t, e)
		req.PositionMode = mode
		if mode == "gtid" {
			req.StartGTID = p.GTID
		} else {
			req.StartFile = p.File
			req.StartPosition = p.Pos
		}
		// The very first committed transaction after the supplied baseline must replay.
		f.changes()
	}
	f.call(StartIncremental, req, http.StatusOK)
	j := f.wait("running")
	require.Equal(f.t, mode, j.PositionMode)
	f.t.Logf("start=%s:%d GTID=%s", j.StartFile, j.StartPosition, j.StartGTID)
	if start == "full_then_cdc" {
		f.changes()
	}
	f.queryState(20)
}

func TestCDCMatrixIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("set CDC_MATRIX_INTEGRATION=1 on isolated fixtures")
	}
	gin.SetMode(gin.TestMode)
	n := 0
	for _, target := range []string{"dameng", "postgres", "gaussdb"} {
		for _, start := range []string{"full_then_cdc", "incremental_only"} {
			for _, mode := range []string{"gtid", "file"} {
				for _, scope := range []string{"instance", "tables"} {
					n++
					t.Run(fmt.Sprintf("%02d_%s_%s_%s_%s", n, target, start, mode, scope), func(t *testing.T) {
						f := newCutoverFixture(t, target, mode)
						f.start(start, mode)
						f.exerciseCutover(scope)
					})
				}
			}
		}
	}
}

func (f *cutoverFixture) preview(scope string) string {
	f.t.Helper()
	body := f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": scope, "preview": true}, 200)
	var p struct {
		Hash     string   `json:"scope_hash"`
		Tables   []string `json:"effective_tables"`
		Excluded []string `json:"excluded_tables"`
	}
	require.NoError(f.t, json.Unmarshal(body, &p))
	require.NotEmpty(f.t, p.Hash)
	require.ElementsMatch(f.t, []string{"orders", "items", "ledger"}, p.Tables)
	require.Empty(f.t, p.Excluded)
	require.Empty(f.t, f.wait("running").CutoverRound)
	return p.Hash
}

func (f *cutoverFixture) exerciseCutover(scope string) {
	t := f.t
	prepare := func() *store.IncrementalMigrationJob {
		hash := f.preview(scope)
		body := f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": scope, "scope_hash": hash}, 200)
		var prepared struct {
			Round string `json:"cutover_round"`
		}
		require.NoError(t, json.Unmarshal(body, &prepared))
		job := f.wait("ready_to_cutover")
		require.Equal(t, scope, job.CutoverScope)
		require.NotEmpty(t, job.CutoverRound)
		require.Equal(t, job.CutoverRound, prepared.Round)
		require.Equal(t, "passed", job.ValidationState)
		require.Equal(t, "passed", job.ContentValidationState)
		var report []cdc.CutoverTableValidation
		require.NoError(t, json.Unmarshal([]byte(job.ValidationJSON), &report))
		require.Len(t, report, 3)
		for _, r := range report {
			require.True(t, r.Match)
			require.NotNil(t, r.Content)
			require.Equal(t, "passed", r.Content.Status)
		}
		return job
	}
	round := func(j *store.IncrementalMigrationJob) gin.H { return gin.H{"cutover_round": j.CutoverRound} }
	// A transaction that started before preparation but committed afterwards
	// must be found even if its first change was on an unselected table.
	tx, err := f.source.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, "INSERT INTO unrelated VALUES (10)")
	require.NoError(t, err)
	_, err = tx.ExecContext(f.ctx, "UPDATE orders SET amount=30 WHERE id=1")
	require.NoError(t, err)
	first := prepare()
	require.NoError(t, tx.Commit())
	f.call(StopIncremental, round(first), 409)
	if scope == "tables" {
		blocked := f.wait("cutover_blocked")
		require.NotEmpty(t, blocked.LastError)
		require.Equal(t, "failed", blocked.ValidationState)
	} else {
		f.wait("ready_to_cutover")
	}
	f.assertBoundary(first)
	f.call(CancelIncrementalCutover, round(first), 200)
	f.queryState(30)
	second := prepare()
	require.NotEqual(t, first.CutoverRound, second.CutoverRound)
	f.call(StopIncremental, round(first), 409)
	f.call(CancelIncrementalCutover, round(first), 409)
	f.exec(f.source, "INSERT INTO unrelated VALUES(20)")
	if scope == "instance" {
		f.call(StopIncremental, round(second), 409)
		f.call(CancelIncrementalCutover, round(second), 200)
		f.queryState(30)
		second = prepare()
	}
	f.call(StopIncremental, round(second), 200)
	finished := f.wait("stopped")
	cp, exists, err := cdc.LoadTargetCheckpoint(f.ctx, configFromIncremental(finished, f.src, f.dst))
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, cutoverBoundary(second), cp)
	head, err := cdc.CurrentPosition(f.ctx, f.source)
	require.NoError(t, err)
	require.NotNil(t, finished.VerifiedAt)
	require.Equal(t, head.File, finished.VerifiedFile)
	require.Equal(t, head.Pos, finished.VerifiedPos)
	if scope == "tables" {
		require.False(t, cdc.PositionEquivalent(cp, head))
	}
	t.Logf("stop=%s:%d verified=%s:%d %s", cp.File, cp.Pos, finished.VerifiedFile, finished.VerifiedPos, finished.ValidationJSON)
	// A real implicit insert is confined to this disposable schema after stop.
	f.exec(f.target, "INSERT INTO "+f.schema+".orders(amount) VALUES(88)")
	var next int
	require.NoError(t, f.target.QueryRowContext(f.ctx, "SELECT id FROM "+f.schema+".orders WHERE amount=88").Scan(&next))
	require.Greater(t, next, 500)
	t.Logf("first implicit id=%d", next)
}

func (f *cutoverFixture) assertBoundary(job *store.IncrementalMigrationJob) {
	f.t.Helper()
	cfg := configFromIncremental(job, f.src, f.dst)
	cp, exists, err := cdc.LoadTargetCheckpoint(f.ctx, cfg)
	require.NoError(f.t, err)
	require.True(f.t, exists)
	require.Equal(f.t, cutoverBoundary(job), cp)
	require.NoError(f.t, cdc.CheckTargetSchemaOwner(f.ctx, cfg))
}

func (f *cutoverFixture) reopenStore() {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		_, validating := validationWorkers.Load(f.id)
		return !validating && !cdc.Registry.Running(f.id)
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(f.t, store.Close())
	require.NoError(f.t, store.InitWithError(&config.Config{SQLitePath: f.sqlite}))
	require.NoError(f.t, store.DiscardLegacyIncrementalJobs())
	require.NoError(f.t, store.PauseInterruptedIncrementalJobs())
}

func TestCDCStoreRecoveryIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated CDC matrix fixtures")
	}
	gin.SetMode(gin.TestMode)
	for _, target := range []string{"dameng", "postgres", "gaussdb"} {
		t.Run(target, func(t *testing.T) {
			t.Setenv("DBGOLD_CDC_PG_PREPARE", "1")
			f := newCutoverFixture(t, target, "gtid")
			f.start("full_then_cdc", "gtid")
			// Hold a future physical boundary to exercise cancellation with the
			// original replication connection still active on an idle source.
			head, err := cdc.CurrentPosition(f.ctx, f.source)
			require.NoError(t, err)
			head.GTID = ""
			head.Pos++
			require.NoError(t, store.UpdateIncrementalJob(f.id, map[string]any{
				"status": "cutting_over", "cutover_round": "in-flight", "cutover_file": head.File, "cutover_position": head.Pos,
			}))
			require.True(t, cdc.Registry.RequestCutover(f.id, head))
			f.call(CancelIncrementalCutover, gin.H{"cutover_round": "in-flight"}, 200)
			require.Empty(t, f.wait("running").CutoverRound)
			_, pending := cdc.Registry.CutoverBoundary(f.id)
			require.False(t, pending)
			hash := f.preview("tables")
			f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": "tables", "scope_hash": "stale"}, 409)
			f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": "tables", "scope_hash": hash}, 200)
			ready := f.wait("ready_to_cutover")
			require.NotEmpty(t, ready.CutoverRound)
			f.assertBoundary(ready)
			history, err := store.ListIncrementalMigrationLogs(f.id, 0, 0, 200)
			require.NoError(t, err)
			require.NotEmpty(t, history.Items)
			f.reopenStore()
			interrupted := f.wait("cutover_blocked")
			require.Equal(t, "interrupted", interrupted.ValidationState)
			require.Equal(t, ready.CutoverRound, interrupted.CutoverRound)
			require.Equal(t, ready.BootstrapReport, interrupted.BootstrapReport)
			require.Equal(t, ready.ValidationJSON, interrupted.ValidationJSON)
			retained, err := store.ListIncrementalMigrationLogs(f.id, 0, 0, 200)
			require.NoError(t, err)
			require.Equal(t, history.NewestID, retained.NewestID)
			f.assertBoundary(interrupted)
			// A legacy client must not confirm or cancel this interrupted round.
			f.call(StopIncremental, gin.H{}, 409)
			f.call(CancelIncrementalCutover, gin.H{}, 409)
			f.call(ResumeIncremental, gin.H{}, 409)
			t.Setenv("DBGOLD_CDC_PG_PREPARE", "0")
			f.exec(f.source, "UPDATE orders SET amount=25 WHERE id=1")
			f.call(CancelIncrementalCutover, gin.H{"cutover_round": ready.CutoverRound}, 200)
			f.queryState(25)
			f.call(PauseIncremental, gin.H{}, 200)
			paused := f.wait("paused_manual")
			require.Empty(t, paused.CutoverRound)
			require.Empty(t, paused.CutoverFile)
			f.reopenStore()
			f.wait("paused_manual")
			// An interrupted older runner could leave a cutover boundary alongside
			// a recoverable failure. A normal resume must not re-arm that boundary.
			require.NoError(t, store.UpdateIncrementalJob(f.id, map[string]any{
				"status": "failed", "cutover_scope": "tables", "cutover_round": ready.CutoverRound,
				"cutover_file": ready.CutoverFile, "cutover_position": ready.CutoverPos, "cutover_gtid": ready.CutoverGTID,
				"validation_state": "passed", "verified_file": ready.VerifiedFile,
			}))
			f.exec(f.source, "UPDATE orders SET amount=30 WHERE id=1")
			f.call(ResumeIncremental, gin.H{}, 200)
			f.queryState(30)
			resumed := f.wait("running")
			require.Empty(t, resumed.CutoverRound)
			require.Empty(t, resumed.CutoverFile)
			require.Empty(t, resumed.VerifiedFile)
			require.Empty(t, resumed.ValidationState)
			// Explicit instance confirmations also expire on restart.
			f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": "instance"}, 409)
			f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": "instance", "scope_hash": hash}, 409)
			f.call(PrepareIncrementalCutover, gin.H{"cutover_scope": "instance", "scope_hash": f.preview("instance")}, 200)
			instance := f.wait("ready_to_cutover")
			f.reopenStore()
			f.wait("cutover_blocked")
			f.call(StopIncremental, gin.H{"cutover_round": instance.CutoverRound}, 409)
			f.call(CancelIncrementalCutover, gin.H{"cutover_round": instance.CutoverRound}, 200)
			f.wait("running")
			// Omitting scope and round is the legacy instance-wide contract.
			f.call(PrepareIncrementalCutover, gin.H{}, 200)
			legacy := f.wait("ready_to_cutover")
			require.Equal(t, "instance", legacy.CutoverScope)
			require.Empty(t, legacy.CutoverRound)
			f.reopenStore()
			f.assertBoundary(f.wait("ready_to_cutover"))
			f.call(StopIncremental, gin.H{}, 200)
			f.wait("stopped")
		})
	}
}
