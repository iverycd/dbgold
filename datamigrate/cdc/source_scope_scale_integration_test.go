//go:build integration

package cdc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"

	"github.com/stretchr/testify/require"
)

// This fixture accepts neither an external DSN nor a pre-existing container.
// The only server receiving DDL, FTWRL or logging changes is created here.
func sourceScaleFixture(t *testing.T, ctx context.Context) (*sql.DB, string) {
	t.Helper()
	password := rand.Text()
	cmd := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--detach", "--cpus=1", "--memory=1g",
		"--label=dbgold.test=source-scale", "--publish=127.0.0.1::3306",
		"--env=MYSQL_ROOT_PASSWORD="+password, "--env=MYSQL_DATABASE=cdc_scale",
		"mysql:8.4", "--server-id=104", "--log-bin=mysql-bin", "--gtid-mode=ON", "--enforce-gtid-consistency=ON",
		"--binlog-format=ROW", "--binlog-row-image=FULL", "--log-output=TABLE")
	id, err := cmd.Output()
	require.NoError(t, err)
	container := strings.TrimSpace(string(id))
	require.Regexp(t, "^[0-9a-f]{64}$", container)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		output, err := exec.CommandContext(cleanup, "docker", "rm", "-fv", container).CombinedOutput()
		require.NoError(t, err, "remove source scale fixture %s: %s", container, output)
	})
	mapping, err := exec.CommandContext(ctx, "docker", "port", container, "3306/tcp").Output()
	require.NoError(t, err)
	address := strings.TrimSpace(string(mapping))
	require.Regexp(t, `^127\.0\.0\.1:[0-9]+$`, address)
	dsn := "root:" + password + "@tcp(" + address + ")/cdc_scale?timeout=2s&parseTime=true"
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.Eventually(t, func() bool {
		return exec.CommandContext(ctx, "docker", "exec", container, "mysqladmin", "--protocol=tcp", "-h127.0.0.1", "ping").Run() == nil
	}, 90*time.Second, time.Second)
	require.NoError(t, db.PingContext(ctx))
	return db, dsn
}

type sourceScaleTiming struct{ discovery, capture, held time.Duration }

// Match runIncrementalBootstrap's frozen-table path, including metadata locks
// on the selected table and both directions of FK metadata.
func sourceScaleSample(ctx context.Context, t *testing.T, db *sql.DB, r *source.MySQLReader, uuid string, head Position, audit bool) sourceScaleTiming {
	t.Helper()
	var timing sourceScaleTiming
	before := time.Now()
	selected, err := LoadTables(ctx, db, "cdc_scale", "include", "focus")
	timing.discovery = time.Since(before)
	require.NoError(t, err)
	require.Equal(t, []string{"focus"}, tableNames(selected))
	names := tableNames(selected)
	var snapshot SourceSchemaSnapshot
	before = time.Now()
	pos, held, err := r.CaptureSelectedSnapshot(ctx, func(tx *sql.Tx) error {
		if err := CheckSourceIdentity(ctx, tx, uuid); err != nil {
			return err
		}
		tables, err := LoadExactTables(ctx, tx, "cdc_scale", names)
		if err != nil {
			return err
		}
		if err = r.PinSnapshotTables(ctx, tableNames(tables)); err != nil {
			return err
		}
		if err = LoadSourceInboundForeignKeys(ctx, tx, "cdc_scale", tables); err != nil {
			return err
		}
		snapshot, err = NewSourceSchemaWithDependencies(ctx, tx, "cdc_scale", tables)
		return err
	})
	timing.capture = time.Since(before)
	timing.held = held
	require.NoError(t, err)
	require.Positive(t, held)
	require.LessOrEqual(t, held, timing.capture)
	require.Equal(t, head, Position{File: pos.File, Pos: pos.Pos, GTID: pos.GTID})
	require.NoError(t, snapshot.Validate("cdc_scale"))
	require.Len(t, snapshot.Tables, 1)
	require.Equal(t, "focus", snapshot.Tables[0].Name)
	require.Len(t, snapshot.Tables[0].Columns, 3)
	require.Len(t, snapshot.Tables[0].Indexes, 1)
	require.Len(t, snapshot.Tables[0].InboundForeignKeys, 1)
	require.Equal(t, "focus", snapshot.Tables[0].InboundForeignKeys[0].Table)
	require.True(t, snapshot.DependenciesKnown)
	require.Empty(t, snapshot.Dependencies)
	if audit {
		var locks string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(DISTINCT OBJECT_NAME ORDER BY OBJECT_NAME) FROM performance_schema.metadata_locks
          WHERE OBJECT_TYPE='TABLE' AND OBJECT_SCHEMA='cdc_scale' AND LOCK_STATUS='GRANTED'`).Scan(&locks))
		require.Equal(t, "focus", locks, "table metadata locks retained after global unlock")
	}
	require.NoError(t, r.FinishSnapshot())
	return timing
}

// Audit a separate iteration. General logging must remain off for all timings.
// Cross-check syntax errors via Performance Schema, since the general log
// omits failed probes. Exclude the observer and driver prepare/close calls.
func auditSourceScale(t *testing.T, ctx context.Context, admin *sql.Conn, sample func()) (int, int) {
	t.Helper()
	syntaxErrors := func() int {
		var n int
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT SUM_ERRORS FROM performance_schema.events_statements_summary_global_by_event_name
            WHERE EVENT_NAME='statement/sql/error'`).Scan(&n))
		return n
	}
	initial := syntaxErrors()
	_, err := admin.ExecContext(ctx, "SET @scale_since=NOW(6)")
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, "SET GLOBAL general_log=ON")
	require.NoError(t, err)
	sample()
	_, err = admin.ExecContext(ctx, "SET GLOBAL general_log=OFF")
	require.NoError(t, err)
	failed := syntaxErrors() - initial
	require.Zero(t, failed, "no legacy probe on MySQL 8.4")
	rows, err := admin.QueryContext(ctx, `SELECT argument FROM mysql.general_log
        WHERE thread_id<>CONNECTION_ID() AND event_time>=@scale_since AND command_type IN ('Query','Execute')
        ORDER BY event_time`)
	require.NoError(t, err)
	defer rows.Close()
	var discovery, snapshot, scoped, names, pin, view, position, unlock int
	capturing := false
	for rows.Next() {
		var sqlText string
		require.NoError(t, rows.Scan(&sqlText))
		q := strings.Join(strings.Fields(strings.ToLower(sqlText)), " ")
		if strings.Contains(q, "performance_schema.metadata_locks") {
			continue
		}
		if q == "flush tables with read lock" {
			capturing = true
		}
		if capturing {
			snapshot++
		} else {
			discovery++
		}
		require.NotContains(t, q, "noise_")
		switch {
		case strings.HasPrefix(q, "select table_name from information_schema.tables "):
			require.False(t, capturing, "name discovery leaked under FTWRL")
			require.Contains(t, q, "table_name in ('focus')")
			names++
		case strings.Contains(q, "information_schema."):
			require.Contains(t, q, "table_name in (")
			require.Contains(t, q, "'focus'")
			if capturing {
				scoped++
			}
		case strings.HasPrefix(q, "select * from "):
			require.Equal(t, "select * from `cdc_scale`.`focus` limit 0", q)
			pin++
		case strings.HasPrefix(q, "select 1 from "):
			require.Equal(t, "select 1 from `focus` limit 1", q)
			view++
		case q == "show binary log status":
			position++
		case q == "unlock tables":
			unlock++
		}
	}
	require.NoError(t, rows.Err())
	require.Equal(t, 1, names)
	require.Equal(t, 4, discovery)
	require.Equal(t, 6, scoped)
	require.Equal(t, 1, pin)
	require.Equal(t, 1, view)
	require.Equal(t, 1, position)
	require.Equal(t, 1, unlock)
	require.Equal(t, 15, snapshot)
	return discovery, snapshot + failed
}

func TestSourceScopeScaleIntegration(t *testing.T) {
	if os.Getenv("CDC_SOURCE_SCALE") != "1" {
		t.Skip("set CDC_SOURCE_SCALE=1 to launch an isolated local MySQL 8.4 container")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	db, dsn := sourceScaleFixture(t, ctx)
	admin, err := db.Conn(ctx)
	require.NoError(t, err)
	defer admin.Close()
	reader, err := source.NewMySQLForPGCDC(dsn, "cdc_scale", source.ConnPoolConfig{MaxOpenConns: 4, MaxIdleConns: 2})
	require.NoError(t, err)
	defer reader.Close()
	var version, uuid string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT VERSION(),@@GLOBAL.server_uuid").Scan(&version, &uuid))
	require.True(t, strings.HasPrefix(version, "8.4."), version)
	t.Logf("MySQL %s, one warmup and 21 timed iterations per scale", version)
	var created, expectedSQL int
	for _, size := range []int{1, 100, 1000, 3000} {
		for created < size {
			name := fmt.Sprintf("noise_%04d", created)
			if created == 0 {
				name = "focus"
			}
			_, err = admin.ExecContext(ctx, "CREATE TABLE "+name+
				" (id BIGINT PRIMARY KEY, code BIGINT NOT NULL UNIQUE, parent_id BIGINT, FOREIGN KEY (parent_id) REFERENCES "+name+"(id)) ENGINE=InnoDB")
			require.NoError(t, err)
			created++
		}
		var total int
		require.NoError(t, admin.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA='cdc_scale' AND TABLE_TYPE='BASE TABLE'").Scan(&total))
		require.Equal(t, size, total)
		head, err := CurrentPosition(ctx, db)
		require.NoError(t, err)
		require.NotEmpty(t, head.GTID)
		sample := func(audit bool) sourceScaleTiming { return sourceScaleSample(ctx, t, db, reader, uuid, head, audit) }
		sample(false)
		var discovery, capture, held []time.Duration
		for range 21 {
			timing := sample(false)
			discovery = append(discovery, timing.discovery)
			capture = append(capture, timing.capture)
			held = append(held, timing.held)
		}
		preflightSQL, snapshotSQL := auditSourceScale(t, ctx, admin, func() { sample(true) })
		if size == 1 {
			expectedSQL = snapshotSQL
		}
		require.Equal(t, expectedSQL, snapshotSQL)
		pair := func(values []time.Duration) string {
			slices.Sort(values)
			return fmt.Sprintf("%.3f/%.3f", float64(values[10])/1e6, float64(values[19])/1e6)
		}
		t.Logf("tables=%d selected=1 SQL(discovery/snapshot)=%d/%d ms(p50/p95) discovery=%s capture=%s FTWRL-held=%s",
			size, preflightSQL, snapshotSQL, pair(discovery), pair(capture), pair(held))
	}
}
