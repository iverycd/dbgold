//go:build darwin || linux

package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

const nativeBenchmarkRows = 1_000_000
const nativeBenchmarkPage = 20_000
const nativeBenchmarkParallel = 8

type nativeBenchmarkResult struct {
	Group                                         string
	CopyMS, EndToEndMS, RowsPerSecond, PeakRSSMiB float64
}

// TestNativeMySQLCopyComparison creates one static fixture and a disposable
// destination per trial. Separate child processes isolate peak RSS. The test
// requires a dedicated MySQL instance and is intentionally opt-in.
func TestNativeMySQLCopyComparison(t *testing.T) {
	dsn := os.Getenv("DBGOLD_NATIVE_MYSQL_BENCH_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_NATIVE_MYSQL_BENCH_DSN to an isolated MySQL instance")
	}
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	if name := os.Getenv("DBGOLD_NATIVE_MYSQL_BENCH_SOURCE"); name != "" {
		require.Regexp(t, "^dbgold_native_source_[0-9]+$", name)
		nativeBenchmarkTrial(t, db, dsn, name, os.Getenv("DBGOLD_NATIVE_MYSQL_BENCH_GROUP"))
		return
	}
	ctx := t.Context()
	var version string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version))
	t.Logf("MySQL %s, %d rows, page=%d, parallel=%d", version, nativeBenchmarkRows, nativeBenchmarkPage, nativeBenchmarkParallel)
	name := fmt.Sprintf("dbgold_native_source_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, "CREATE DATABASE "+name+" CHARACTER SET utf8mb4")
	require.NoError(t, err)
	defer func() { _, err := db.Exec("DROP DATABASE " + name); require.NoError(t, err) }()
	table := name + ".dense"
	_, err = db.ExecContext(ctx, "CREATE TABLE "+table+" (id BIGINT PRIMARY KEY, tag VARCHAR(32) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+table+" VALUES (0,'row-0')")
	require.NoError(t, err)
	for i := 1; i < nativeBenchmarkRows; i *= 2 {
		_, err = db.ExecContext(ctx, "INSERT INTO "+table+" SELECT id+?,CONCAT('row-',id+?) FROM "+table+" WHERE id<?", i, i, min(i, nativeBenchmarkRows-i))
		require.NoError(t, err)
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	outfile := filepath.Join(t.TempDir(), "trial.json")
	results := make(map[string][]nativeBenchmarkResult)
	for round, order := range []string{"ABDC", "BCAD", "CDBA"} {
		for _, group := range order {
			t.Logf("round %d starting %c", round+1, group)
			cmd := exec.CommandContext(ctx, binary, "-test.run=^TestNativeMySQLCopyComparison$", "-test.timeout=15m")
			cmd.Env = append(os.Environ(), "DBGOLD_NATIVE_MYSQL_BENCH_SOURCE="+name, "DBGOLD_NATIVE_MYSQL_BENCH_GROUP="+string(group), "DBGOLD_NATIVE_MYSQL_BENCH_FILE="+outfile)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			buf, err := os.ReadFile(outfile)
			require.NoError(t, err)
			var trial nativeBenchmarkResult
			require.NoError(t, json.Unmarshal(buf, &trial))
			peak := float64(cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss) / 1024
			if runtime.GOOS == "darwin" {
				peak /= 1024
			}
			trial.PeakRSSMiB = peak
			results[trial.Group] = append(results[trial.Group], trial)
			t.Logf("round %d %+v", round+1, trial)
		}
	}
	for _, g := range []string{"A", "B", "C", "D"} {
		median := func(get func(nativeBenchmarkResult) float64) float64 {
			v := results[g]
			nums := []float64{get(v[0]), get(v[1]), get(v[2])}
			slices.Sort(nums)
			return nums[1]
		}
		t.Logf("median %s copy_ms=%.3f end_to_end_ms=%.3f rows_per_s=%.0f peak_rss_mib=%.2f", g,
			median(func(v nativeBenchmarkResult) float64 { return v.CopyMS }),
			median(func(v nativeBenchmarkResult) float64 { return v.EndToEndMS }),
			median(func(v nativeBenchmarkResult) float64 { return v.RowsPerSecond }),
			median(func(v nativeBenchmarkResult) float64 { return v.PeakRSSMiB }))
	}
}

func nativeBenchmarkTrial(t *testing.T, db *sql.DB, dsn, srcName, group string) {
	require.Contains(t, []string{"A", "B", "C", "D"}, group)
	dstName := fmt.Sprintf("dbgold_native_trial_%d", time.Now().UnixNano())
	ctx := validation.WithNativeMySQL(t.Context())
	_, err := db.ExecContext(ctx, "CREATE DATABASE "+dstName+" CHARACTER SET utf8mb4")
	require.NoError(t, err)
	defer func() { _, err := db.Exec("DROP DATABASE " + dstName); require.NoError(t, err) }()
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	cfg.DBName = srcName
	r, err := source.NewMySQL(cfg.FormatDSN(), srcName, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	w, err := target.NewMySQL(dsn, dstName, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	w.SetSourceType("mysql")
	start := time.Now()
	info, err := r.GetTableDDLInfo(ctx, "dense")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE "+dstName+".dense (id BIGINT PRIMARY KEY, tag VARCHAR(32) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	require.NoError(t, w.CheckMySQLLoad(ctx, "dense"))
	copyStart := time.Now()
	require.NoError(t, nativeBenchmarkCopy(ctx, r, w, info.Columns, group))
	copyTime := time.Since(copyStart)
	n, err := r.CountRows(ctx, "dense")
	require.NoError(t, err)
	require.EqualValues(t, nativeBenchmarkRows, n)
	dst, err := w.CountRows(ctx, "dense")
	require.NoError(t, err)
	require.Equal(t, n, dst)
	result := validation.Validate(ctx, r, w, validation.Plan{SourceTable: "dense", TargetTable: "dense"})
	require.Equal(t, validation.StatusPassed, result.Status, "%+v", result)
	require.Equal(t, n, result.SourceRows)
	require.Equal(t, n, result.TargetRows)
	trial := nativeBenchmarkResult{Group: group, CopyMS: float64(copyTime) / 1e6, EndToEndMS: float64(time.Since(start)) / 1e6, RowsPerSecond: float64(n) / copyTime.Seconds()}
	buf, err := json.Marshal(trial)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("DBGOLD_NATIVE_MYSQL_BENCH_FILE"), buf, 0600))
}

// A/C use the original PK lookup and parallel OFFSET reader. B/D stream the
// same source. Only the fixed fixture's BIGINT and VARCHAR values are used to
// compare the two writers; neither requires a special binding.
func nativeBenchmarkCopy(ctx context.Context, r *source.MySQLReader, w *target.MySQLWriter, cols []source.ColumnInfo, group string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, nativeBenchmarkParallel)
	run := func(work func() error) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := work(); err != nil {
				cancel(err)
			}
		})
		return nil
	}
	types := []string{"BIGINT", "VARCHAR"}
	if group == "C" || group == "D" {
		types = []string{source.NativeMySQLTypePrefix + "bigint", source.NativeMySQLTypePrefix + "varchar"}
	}
	if group == "A" || group == "C" {
		keys, err := r.GetPrimaryKey(ctx, "dense")
		if err != nil {
			return err
		}
		total, err := r.CountRows(ctx, "dense")
		if err != nil {
			return err
		}
		for offset := int64(0); offset < total; offset += nativeBenchmarkPage {
			if err := run(func() error {
				names, _, rows, err := r.ReadPage(ctx, "dense", keys, offset, nativeBenchmarkPage)
				if err != nil {
					return err
				}
				return w.CopyData(ctx, "dense", names, types, rows)
			}); err != nil {
				break
			}
		}
	} else {
		err := r.StreamNativeMySQLRows(ctx, "dense", cols, "stream", nativeBenchmarkPage, func(names, _ []string, rows [][]any) error {
			return run(func() error { return w.CopyData(ctx, "dense", names, types, rows) })
		})
		if err != nil {
			cancel(err)
		}
	}
	wg.Wait()
	return context.Cause(ctx)
}
