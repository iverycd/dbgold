//go:build darwin || linux

package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// No Oracle connection or input generation in the timed region. Match the
// decoded types used by the ordinary table path, including COPY escaping.
func (c oracleScanConfig) writeFixture(t *testing.T, kind string) (oracleScanTable, []string, []string, [][]any) {
	t.Helper()
	tables := c.tables()
	table := tables[0]
	if kind == "narrow" {
		table = tables[2]
	} else if kind == "mixed" {
		table.matches = "TRUE"
		for _, col := range []string{"a", "b", "c", "d", "e"} {
			table.matches += fmt.Sprintf(" AND %s = repeat('%s', 495+mod(id,2)::integer*1024) || '汉' || chr(9) || chr(92) || chr(10) || lpad(id::text,10,'0')", col, col)
		}
	} else if kind != "fixed" {
		t.Fatalf("invalid write sample %q", kind)
	}
	// With inline LOBs the Oracle driver returns text for NUMBER(10), NCHAR
	// for the tag and LongVarChar for each CLOB (uppercased by OracleReader).
	cols, types := []string{"id", "tag"}, []string{"NUMBER", "NCHAR"}
	if table.kind == "LOB" {
		cols = []string{"id", "a", "b", "c", "d", "e"}
		types = []string{"NUMBER", "LONGVARCHAR", "LONGVARCHAR", "LONGVARCHAR", "LONGVARCHAR", "LONGVARCHAR"}
	}
	rows := make([][]any, table.rows)
	var prefixes [2][]string
	for parity := range prefixes {
		for _, col := range cols[1:] {
			base := strings.Repeat(col, 990)
			if kind == "mixed" {
				base = strings.Repeat(col, 495+parity*1024) + "汉\t\\\n"
			}
			prefixes[parity] = append(prefixes[parity], base)
		}
	}
	for i := range rows {
		n := i + 1
		if table.kind == "NARROW" {
			id := strconv.Itoa(n)
			rows[i] = []any{id, "row-" + id}
			continue
		}
		row := make([]any, len(cols))
		row[0] = strconv.Itoa(n)
		suffix := fmt.Sprintf("%010d", n)
		for j, prefix := range prefixes[n%2] {
			row[j+1] = prefix + suffix
		}
		rows[i] = row
	}
	return table, cols, types, rows
}

func TestOracleGaussDBCopyWriteSamples(t *testing.T) {
	c := oracleScanConfig{rows: 2}
	for _, kind := range []string{"narrow", "mixed", "fixed"} {
		table, cols, types, rows := c.writeFixture(t, kind)
		require.Len(t, rows, table.rows)
		require.Len(t, types, len(cols))
		for i, row := range rows {
			require.Len(t, row, len(cols))
			require.Equal(t, strconv.Itoa(i+1), row[0])
			switch kind {
			case "mixed":
				require.Contains(t, row[1], "汉\t\\\n")
				require.EqualValues(t, 1+5*(511+(1-i)*1024), EstimateRowBytes(row))
			case "fixed":
				require.EqualValues(t, 5001, EstimateRowBytes(row))
			case "narrow":
				require.Equal(t, "row-"+strconv.Itoa(i+1), row[1])
			}
		}
	}
}

// Run once per process so peak RSS is comparable. As in the scan comparison,
// the independent verifier owns and drops only the table it created.
func TestOracleGaussDBWriteComparison(t *testing.T) {
	c := oracleWriteSettings(t)
	kind := os.Getenv("DBGOLD_ORACLE_WRITE_SAMPLE")
	if kind == "" {
		kind = "mixed"
	}
	table, cols, types, rows := c.writeFixture(t, kind)
	name := strings.ToLower(c.prefix + "_" + table.kind)
	dst, err := sql.Open("opengauss", c.dstDSN)
	require.NoError(t, err)
	defer dst.Close()
	execOracleScanSQL(t, dst, "CREATE TABLE "+c.targetTable(table)+" ("+table.gaussDDL+")")
	defer func() { _, dropErr := dst.Exec("DROP TABLE " + c.targetTable(table)); require.NoError(t, dropErr) }()
	w, err := target.NewGaussDB(c.dstDSN, c.schema, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	w.SetSourceType("oracle")
	var size int64
	for _, row := range rows {
		size += EstimateRowBytes(row)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var workers sync.WaitGroup
	var state oracleGaussCopy
	var pages atomic.Int64
	slots := make(chan struct{}, min(c.parallel, len(rows)))
	runtime.GC()
	usage := func() (int64, float64) {
		var u syscall.Rusage
		require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &u))
		rss := float64(u.Maxrss) / 1024
		if runtime.GOOS == "darwin" {
			rss /= 1024
		}
		return u.Utime.Nano() + u.Stime.Nano(), rss
	}
	before := w.PoolStats()
	cpu0, rss0 := usage()
	start := time.Now()
	for i := 0; i < len(rows); i += c.pageSize {
		page := rows[i : i+min(c.pageSize, len(rows)-i)]
		slots <- struct{}{}
		if ctx.Err() != nil {
			<-slots
			break
		}
		workers.Go(func() {
			defer func() { <-slots }()
			pending := page
			timing, e := state.copyPage(ctx, w, name, cols, types, func() ([][]any, error) {
				batch := pending
				pending = nil
				return batch, nil
			})
			if e != nil {
				cancel(e)
				return
			}
			state.record(ctx, len(page), 0, timing, 0, nil)
			pages.Add(1)
		})
	}
	workers.Wait()
	elapsed := time.Since(start)
	cpu1, rss1 := usage()
	after := w.PoolStats()
	require.NoError(t, context.Cause(ctx))
	require.EqualValues(t, len(rows), state.committed)
	require.Zero(t, state.activeWrites)
	require.Positive(t, state.peakWrites)
	require.LessOrEqual(t, state.peakWrites, c.parallel)
	require.EqualValues(t, (len(rows)-1)/c.pageSize+1, pages.Load())
	require.Zero(t, after.InUse)
	c.verify(t, dst, table)
	result := state.scanTableResult(scanMS(elapsed))
	result.Bytes = size
	data, err := json.Marshal(map[string]any{
		"sample": kind, "pageSize": c.pageSize, "copy": result, "parallel": c.parallel, "pages": pages.Load(), "pool": poolDelta(before, after),
		"cpuMS": float64(cpu1-cpu0) / 1e6, "inputPeakMiB": rss0, "peakMiB": rss1,
		"rowsPerSec": float64(result.Rows) / elapsed.Seconds(), "MiBPerSec": float64(result.Bytes) / (1 << 20) / elapsed.Seconds(),
	})
	require.NoError(t, err)
	t.Logf("ORACLE_WRITE_TRIAL %s", data)
}
