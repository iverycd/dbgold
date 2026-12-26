//go:build integration

package handler

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/cdc"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Keep one transaction deliberately above the configured limit. The keyless
// insert makes accidental chunk commits and duplicate recovery easy to detect.
func TestCDCTransactionLimitIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated matrix fixtures")
	}
	gin.SetMode(gin.TestMode)
	for _, target := range []string{"postgres", "gaussdb", "dameng"} {
		t.Run(target, func(t *testing.T) {
			t.Setenv("DBGOLD_CDC_MAX_TRANSACTION_BYTES", "2048")
			f := newCutoverFixture(t, target, "gtid")
			f.start("incremental_only", "gtid")
			before := f.queryState(20)
			f.submitMixed(900, 128)
			failed := f.wait("failed")
			require.Contains(t, failed.LastError, "DBGOLD_CDC_MAX_TRANSACTION_BYTES")
			cfg := configFromIncremental(failed, f.src, f.dst)
			after, ok, err := cdc.LoadTargetCheckpoint(f.ctx, cfg)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, before, after)
			f.checkMixed(20, 3)
			t.Setenv("DBGOLD_CDC_MAX_TRANSACTION_BYTES", "1048576")
			f.call(ResumeIncremental, gin.H{}, 200)
			f.wait("running")
			waitIncrementalDamengCheckpoint(t, f.ctx, f.source, cfg)
			f.checkMixed(900, 131)
			f.call(PauseIncremental, gin.H{}, 200)
			f.wait("paused_manual")
		})
	}
}

func (f *cutoverFixture) submitMixed(amount, rows int) time.Time {
	f.t.Helper()
	tx, err := f.source.BeginTx(f.ctx, nil)
	require.NoError(f.t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, "UPDATE orders SET amount=? WHERE id=1", amount)
	require.NoError(f.t, err)
	if rows > 0 {
		values := strings.TrimSuffix(strings.Repeat(fmt.Sprintf("(%d),", amount), rows), ",")
		_, err = tx.ExecContext(f.ctx, "INSERT INTO ledger VALUES "+values)
		require.NoError(f.t, err)
	}
	start := time.Now()
	require.NoError(f.t, tx.Commit())
	return start
}

func (f *cutoverFixture) checkMixed(last, wantRows int) {
	f.t.Helper()
	var amount, count int
	q := f.schema + "."
	require.NoError(f.t, f.target.QueryRowContext(f.ctx, "SELECT amount,(SELECT COUNT(*) FROM "+q+"ledger) FROM "+q+"orders WHERE id=1").Scan(&amount, &count))
	require.Equal(f.t, last, amount)
	require.Equal(f.t, wantRows, count)
}

// This optional smoke workload measures local end-to-end observation times.
// A 1 ms poll can coalesce commits; these are upper bounds, not DB timings.
func TestCDCMixedLoadIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" || os.Getenv("CDC_PERF_INTEGRATION") != "1" {
		t.Skip("set CDC_MATRIX_INTEGRATION=1 CDC_PERF_INTEGRATION=1 on isolated fixtures")
	}
	gin.SetMode(gin.TestMode)
	for _, target := range []string{"postgres", "gaussdb", "dameng"} {
		options := []string{"serial", "prepare"}
		if target == "postgres" {
			options = append(options, "batch")
		}
		for _, option := range options {
			t.Run(target+"/"+option, func(t *testing.T) {
				prepare := "0"
				if option == "prepare" {
					prepare = "1"
				}
				t.Setenv("DBGOLD_CDC_DM_PREPARE", prepare)
				t.Setenv("DBGOLD_CDC_PG_PREPARE", prepare)
				t.Setenv("DBGOLD_CDC_PG_BATCH", "0")
				if option == "batch" {
					t.Setenv("DBGOLD_CDC_PG_BATCH", "1")
				}
				f := newCutoverFixture(t, target, "gtid")
				f.start("incremental_only", "gtid")
				f.runMixedRound(0, 8)
				for round := 1; round <= 3; round++ {
					f.runMixedRound(round, 64)
				}
				f.call(PrepareIncrementalCutover, gin.H{}, 200)
				ready := f.wait("ready_to_cutover")
				require.Equal(t, "passed", ready.ContentValidationState)
				require.Positive(t, ready.PeakBufferedBytes)
				t.Logf("peak estimated transaction bytes=%d", ready.PeakBufferedBytes)
				f.call(StopIncremental, gin.H{}, 200)
				f.wait("stopped")
			})
		}
	}
}

func (f *cutoverFixture) runMixedRound(round, n int) {
	f.t.Helper()
	base := 1000 * (round + 1)
	observed := make([]time.Time, n)
	commits := make([]time.Time, n)
	done := make(chan error, 1)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	begin := time.Now()
	go func() {
		for next := 0; next < n; {
			var latest int
			err := f.target.QueryRowContext(f.ctx, "SELECT amount FROM "+f.schema+".orders WHERE id=1").Scan(&latest)
			if err != nil {
				done <- err
				return
			}
			now := time.Now()
			for next < n && latest >= base+next {
				observed[next] = now
				next++
			}
			if next < n {
				time.Sleep(time.Millisecond)
			}
		}
		done <- nil
	}()
	for i := range n {
		rows := 0
		if i%8 == 0 {
			rows = 64
		}
		commits[i] = f.submitMixed(base+i, rows)
	}
	submitted := time.Now()
	require.NoError(f.t, <-done)
	elapsed := observed[n-1].Sub(begin)
	runtime.ReadMemStats(&after)
	latency := make([]time.Duration, n)
	for i := range n {
		latency[i] = observed[i].Sub(commits[i])
	}
	slices.Sort(latency)
	if round > 0 {
		f.t.Logf("round=%d tx/s=%.1f row/s=%.1f observed_p95=%s observed_p99=%s catch_up=%s go_total_alloc_delta=%d", round, float64(n)/elapsed.Seconds(), float64(n*9)/elapsed.Seconds(), latency[(n*95-1)/100], latency[(n*99-1)/100], max(time.Duration(0), observed[n-1].Sub(submitted)), after.TotalAlloc-before.TotalAlloc)
	}
	f.checkMixed(base+n-1, 3+64+round*512)
}

// The dedicated login belongs to this test and cannot be reused from a prior
// run. Never terminate a thread found solely by command, host or server ID.
func TestCDCReconnectIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated matrix fixtures")
	}
	gin.SetMode(gin.TestMode)
	for _, target := range []string{"postgres", "gaussdb", "dameng"} {
		for _, mode := range []string{"gtid", "file"} {
			t.Run(target+"/"+mode, func(t *testing.T) {
				f := newCutoverFixture(t, target, mode)
				login := f.src.Database
				account := "'" + login + "'@'%'"
				password := "Test_9" + login
				_, err := f.source.ExecContext(f.ctx, "CREATE USER "+account+" IDENTIFIED BY '"+password+"'")
				require.NoError(t, err)
				t.Cleanup(func() { _, err := f.source.Exec("DROP USER " + account); require.NoError(t, err) })
				f.exec(f.source, "GRANT SELECT, RELOAD, REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO "+account)
				f.src.Username, f.src.Password = login, password
				require.NoError(t, store.UpdateConnection(f.src.ID, map[string]any{"username": login, "password": password}))
				f.start("incremental_only", mode)
				previous := f.queryState(20)
				threadID := func() uint64 {
					t.Helper()
					var count int
					var id uint64
					err := f.source.QueryRowContext(f.ctx, "SELECT COUNT(*),COALESCE(MIN(PROCESSLIST_ID),0) FROM performance_schema.threads WHERE PROCESSLIST_USER=? AND PROCESSLIST_COMMAND LIKE 'Binlog Dump%'", login).Scan(&count, &id)
					require.NoError(t, err)
					require.Equal(t, 1, count)
					require.Positive(t, id)
					return id
				}
				old := threadID()
				f.exec(f.source, fmt.Sprintf("KILL CONNECTION %d", old))
				f.submitMixed(53, 3)
				var j *store.IncrementalMigrationJob
				require.Eventually(t, func() bool {
					j, err = store.GetIncrementalJob(f.id)
					return err == nil && (j.Status == "failed" || j.ReconnectCount > 0 && j.Status == "running")
				}, 15*time.Second, 30*time.Millisecond)
				require.Equal(t, "running", j.Status, j.LastError)
				require.Positive(t, j.ReconnectCount)
				// The reconnect counter can be published while the replacement
				// dump connection is still starting. Wait for its first commit.
				cfg := configFromIncremental(j, f.src, f.dst)
				waitIncrementalDamengCheckpoint(t, f.ctx, f.source, cfg)
				require.NotEqual(t, old, threadID())
				after, ok, err := cdc.LoadTargetCheckpoint(f.ctx, cfg)
				require.NoError(t, err)
				require.True(t, ok)
				require.False(t, cdc.PositionEquivalent(previous, after))
				f.checkMixed(53, 6)
				f.call(PrepareIncrementalCutover, gin.H{}, 200)
				ready := f.wait("ready_to_cutover")
				require.Equal(t, "passed", ready.ContentValidationState)
				f.call(StopIncremental, gin.H{}, 200)
				f.wait("stopped")
			})
		}
	}
}
