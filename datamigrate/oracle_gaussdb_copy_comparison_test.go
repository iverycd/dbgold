//go:build darwin || linux

package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
	"github.com/stretchr/testify/require"
)

// Use only disposable databases. The Oracle account owns the generated tables.
// The target schema must already exist. No existing user tables are modified.
type oracleScanConfig struct {
	srcDSN, dstDSN, schema, prefix string
	rows, pageSize, parallel       int
	tableParallel                  int
	compact                        bool
}

func oracleScanSettings(t *testing.T) oracleScanConfig {
	t.Helper()
	c := oracleWriteSettings(t)
	c.srcDSN = os.Getenv("DBGOLD_ORACLE_SCAN_SOURCE_DSN")
	if c.srcDSN == "" {
		t.Skip("requires DBGOLD_ORACLE_SCAN_SOURCE_DSN on a disposable database")
	}
	return c
}

func oracleWriteSettings(t *testing.T) oracleScanConfig {
	t.Helper()
	c := oracleScanConfig{
		dstDSN: os.Getenv("DBGOLD_ORACLE_SCAN_GAUSS_DSN"),
		schema: os.Getenv("DBGOLD_ORACLE_SCAN_GAUSS_SCHEMA"),
		prefix: "DGO" + strings.ToUpper(strconv.FormatInt(time.Now().UnixNano(), 36)),
	}
	if c.dstDSN == "" || os.Getenv("DBGOLD_ORACLE_SCAN_ALLOW_DDL") != "1" {
		t.Skip("requires DBGOLD_ORACLE_SCAN_GAUSS_DSN and DBGOLD_ORACLE_SCAN_ALLOW_DDL=1 on disposable databases")
	}
	if c.schema == "" {
		c.schema = "public"
	}
	positive := func(key string, fallback int) int {
		value := os.Getenv("DBGOLD_ORACLE_SCAN_" + key)
		if value == "" {
			return fallback
		}
		n, err := strconv.Atoi(value)
		require.NoError(t, err)
		require.Positive(t, n, key)
		return n
	}
	c.rows, c.pageSize, c.parallel = positive("ROWS", 4001), positive("PAGE_SIZE", 1000), positive("PARALLEL", 2)
	c.tableParallel = positive("TABLE_PARALLEL", 1)
	c.compact = os.Getenv("DBGOLD_ORACLE_SCAN_COMPACT") == "1"
	return c
}

type oracleScanTable struct {
	kind                                     string
	rows                                     int
	oracleDDL, gaussDDL, projection, matches string
}

func (c oracleScanConfig) tables() []oracleScanTable {
	// Five 1,000-byte CLOB values per row give about 1.1 GiB at 236,179 rows.
	lob := oracleScanTable{"LOB", c.rows, "ID NUMBER(10) PRIMARY KEY", "id bigint PRIMARY KEY", "n", "TRUE"}
	for _, col := range []string{"a", "b", "c", "d", "e"} {
		lob.oracleDDL += ", " + col + " CLOB"
		lob.gaussDDL += ", " + col + " text"
		lob.projection += fmt.Sprintf(", RPAD('%s',990,'%s') || TO_CHAR(n,'FM0000000000')", col, col)
		lob.matches += fmt.Sprintf(" AND %s = repeat('%s',990) || lpad(id::text,10,'0')", col, col)
	}
	tables := []oracleScanTable{
		lob,
		{"KEYLESS", min(c.rows, 40001), "ID NUMBER(10), BIN BLOB, LABEL VARCHAR2(64)", "id bigint, bin bytea, label varchar(64)",
			"n, TO_BLOB(HEXTORAW('00FF095C0A')), CASE WHEN MOD(n,11) <> 0 THEN 'text' || CHR(9) || CHR(92) || CHR(10) END",
			"bin = decode('00FF095C0A','hex') AND CASE WHEN mod(id,11)=0 THEN label IS NULL ELSE label = 'text' || chr(9) || chr(92) || chr(10) END"},
		{"NARROW", c.rows, "ID NUMBER(10) PRIMARY KEY, TAG VARCHAR2(32)", "id bigint PRIMARY KEY, tag varchar(32)",
			"n, 'row-' || TO_CHAR(n,'FM9999999990')", "tag = 'row-' || id::text"},
		{"EMPTY", 0, "ID NUMBER(10)", "id bigint", "", "TRUE"},
	}
	if c.compact {
		// Four-table profile used for large, isolated measurements.
		return tables
	}
	// Keep the workload identical for serial and parallel trials. Only the
	// main LOB table scales to the requested five-column payload size.
	tables = append(tables, oracleScanTable{"LARGELOB", 137, "ID NUMBER(10) PRIMARY KEY, PAYLOAD CLOB", "id bigint PRIMARY KEY, payload text",
		"n, RPAD(TO_CLOB('x'),65536,'x') || TO_CHAR(n,'FM0000000000')",
		"payload = repeat('x',65536) || lpad(id::text,10,'0')"})
	for i := range 5 {
		tables = append(tables, oracleScanTable{fmt.Sprintf("SMALL%d", i), min(c.rows, 4001),
			"ID NUMBER(10) PRIMARY KEY, VAL NUMBER(10)", "id bigint PRIMARY KEY, val bigint",
			fmt.Sprintf("n, n+%d", i), fmt.Sprintf("val = id+%d", i)})
	}
	return tables
}

func (c oracleScanConfig) targetTable(table oracleScanTable) string {
	return source.QuotePGIdent(c.schema) + "." + source.QuotePGIdent(strings.ToLower(c.prefix+"_"+table.kind))
}

func execOracleScanSQL(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query)
	require.NoError(t, err, query)
}

// The parent process owns DDL and verification on separate connections. Cleanup
// is registered only after each CREATE succeeds, including for a failed trial.
func (c oracleScanConfig) seed(t *testing.T, tables []oracleScanTable) (*sql.DB, string) {
	t.Helper()
	ora, err := sql.Open("oracle", c.srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ora.Close() })
	dst, err := sql.Open("opengauss", c.dstDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dst.Close() })
	var owner string
	require.NoError(t, ora.QueryRowContext(t.Context(), "SELECT USER FROM DUAL").Scan(&owner))
	drop := func(db *sql.DB, query string) {
		t.Cleanup(func() { _, e := db.Exec(query); require.NoError(t, e, query) })
	}
	for _, table := range tables {
		name := c.prefix + "_" + table.kind
		targetName := c.targetTable(table)
		execOracleScanSQL(t, ora, "CREATE TABLE "+name+" ("+table.oracleDDL+")")
		drop(ora, "DROP TABLE "+name+" PURGE")
		execOracleScanSQL(t, dst, "CREATE TABLE "+targetName+" ("+table.gaussDDL+")")
		drop(dst, "DROP TABLE "+targetName)
		if table.rows > 0 {
			execOracleScanSQL(t, ora, fmt.Sprintf("INSERT INTO %s SELECT %s FROM (SELECT LEVEL n FROM DUAL CONNECT BY LEVEL <= %d)", name, table.projection, table.rows))
		}
		var count int
		require.NoError(t, ora.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+name).Scan(&count))
		require.Equal(t, table.rows, count)
	}
	return dst, owner
}

// Every expected ID must occur exactly once, even on the keyless table.
// Count positive matches so an unexpected NULL never passes a comparison.
func (c oracleScanConfig) verify(t *testing.T, dst *sql.DB, table oracleScanTable) {
	t.Helper()
	query := fmt.Sprintf("SELECT count(*), count(DISTINCT id), count(CASE WHEN id BETWEEN 1 AND %d AND (%s) THEN 1 END) FROM %s", table.rows, table.matches, c.targetTable(table))
	var total, distinct, matches int
	require.NoError(t, dst.QueryRowContext(t.Context(), query).Scan(&total, &distinct, &matches))
	require.Equal(t, table.rows, total, table.kind)
	require.Equal(t, table.rows, distinct, table.kind)
	require.Equal(t, table.rows, matches, table.kind)
}

func (c oracleScanConfig) migrator(t *testing.T, owner, strategy string, tables []oracleScanTable) (*Migrator, *source.OracleReader, *target.GaussDBWriter) {
	t.Helper()
	r, err := source.NewOracle(c.srcDSN, owner, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	w, err := target.NewGaussDB(c.dstDSN, c.schema, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 512)}, Config{
		Mode: "all", Content: "data_only", TargetDBType: "gaussdb", TargetSchema: c.schema,
		LowerCaseNames: true, PageSize: c.pageSize, MaxParallel: c.tableParallel, IntraTableParallel: c.parallel, OracleReadStrategy: strategy,
	})
	names := make([]string, len(tables))
	for i, table := range tables {
		names[i] = c.prefix + "_" + table.kind
	}
	m.prepareOracleGaussCopies(names, nil)
	return m, r, w
}

type oracleScanTableResult struct {
	Rows, Bytes                                  int64
	PeakWrites                                   int
	InputWaitMS                                  float64
	WallMS, CountMS, ReadMS, HandoffWaitMS       float64
	BeginMS, ConvertMS, SendMS, SyncMS, CommitMS float64
}

func (state *oracleGaussCopy) scanTableResult(wallMS float64) oracleScanTableResult {
	return oracleScanTableResult{
		Rows: state.committed, Bytes: state.bytes, WallMS: wallMS,
		PeakWrites: state.peakWrites, InputWaitMS: scanMS(state.inputWait),
		CountMS: scanMS(state.countTime), ReadMS: scanMS(state.readTime), HandoffWaitMS: scanMS(state.waitTime),
		BeginMS: scanMS(state.timing.Begin), ConvertMS: scanMS(state.timing.Convert), SendMS: scanMS(state.timing.Send),
		SyncMS: scanMS(state.timing.Sync), CommitMS: scanMS(state.timing.Commit),
	}
}

type oracleScanResult struct {
	Round, PageSize, Parallel int
	TableParallel, PeakTables int
	Strategy                  string
	CopyMS, PeakRSSMiB, CPUMS float64
	SourcePool, TargetPool    scanTrialPool
	Tables                    map[string]oracleScanTableResult
}

func (c oracleScanConfig) trial(t *testing.T, owner, strategy string) oracleScanResult {
	t.Helper()
	tables := c.tables()
	m, r, w := c.migrator(t, owner, strategy, tables)
	ctx, metrics := testMetrics(t, "data")
	metrics.plan("data", len(tables))
	result := oracleScanResult{Strategy: strategy, PageSize: c.pageSize, Parallel: c.parallel, TableParallel: c.tableParallel, Tables: map[string]oracleScanTableResult{}}
	slots := make(chan struct{}, min(c.tableParallel, len(tables)))
	elapsed := make([]float64, len(tables))
	errs := make([]error, len(tables))
	var workers sync.WaitGroup
	var mu sync.Mutex
	var active int
	srcStart, dstStart := r.PoolStats(), w.PoolStats()
	start := time.Now()
	for i, table := range tables {
		slots <- struct{}{}
		workers.Go(func() {
			defer func() { <-slots }()
			mu.Lock()
			active++
			result.PeakTables = max(result.PeakTables, active)
			mu.Unlock()
			tableStart := time.Now()
			errs[i] = m.migrateTableData(ctx, c.prefix+"_"+table.kind)
			elapsed[i] = scanMS(time.Since(tableStart))
			mu.Lock()
			active--
			mu.Unlock()
		})
	}
	workers.Wait()
	result.CopyMS = scanMS(time.Since(start))
	copies := make(map[string]TableCopy)
	for _, item := range metrics.snapshot().Copies {
		copies[item.Table] = item
	}
	require.Len(t, copies, len(tables))
	for i, table := range tables {
		name := c.prefix + "_" + table.kind
		require.NoError(t, errs[i], table.kind)
		require.Contains(t, copies, name)
		require.EqualValues(t, table.rows, copies[name].Rows)
		state := m.oracleGaussCopies[name]
		require.NotNil(t, state)
		require.EqualValues(t, table.rows, state.committed)
		require.Zero(t, state.failedPage)
		require.EqualValues(t, copies[name].Bytes, state.bytes)
		require.Zero(t, state.activeWrites)
		result.Tables[table.kind] = state.scanTableResult(elapsed[i])
	}
	srcEnd, dstEnd := r.PoolStats(), w.PoolStats()
	require.Zero(t, srcEnd.InUse)
	require.Zero(t, dstEnd.InUse)
	result.SourcePool, result.TargetPool = poolDelta(srcStart, srcEnd), poolDelta(dstStart, dstEnd)
	return result
}

// Each copy runs in its own process so RSS excludes seeding, validation and past
// trials. Strategies use the same immutable source and the same target indexes.
func TestOracleGaussDBScanComparison(t *testing.T) {
	c := oracleScanSettings(t)
	if prefix := os.Getenv("DBGOLD_ORACLE_SCAN_CHILD_PREFIX"); prefix != "" {
		require.Regexp(t, "^DGO[A-Z0-9]+$", prefix)
		c.prefix = prefix
		strategy := os.Getenv("DBGOLD_ORACLE_SCAN_CHILD_STRATEGY")
		require.Contains(t, []string{"offset", "stream"}, strategy)
		trial := c.trial(t, os.Getenv("DBGOLD_ORACLE_SCAN_CHILD_OWNER"), strategy)
		data, err := json.Marshal(trial)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(os.Getenv("DBGOLD_ORACLE_SCAN_CHILD_FILE"), data, 0600))
		return
	}
	tables := c.tables()
	dst, owner := c.seed(t, tables)
	exe, err := os.Executable()
	require.NoError(t, err)
	var results []oracleScanResult
	dir := t.TempDir()
	for round, order := range [][]string{{"offset", "stream"}, {"stream", "offset"}, {"offset", "stream"}} {
		for _, strategy := range order {
			t.Logf("round %d starting %s, wide rows %d, page %d, parallel %d, table parallel %d", round+1, strategy, c.rows, c.pageSize, c.parallel, c.tableParallel)
			for _, table := range tables {
				execOracleScanSQL(t, dst, "TRUNCATE TABLE "+c.targetTable(table))
			}
			file := filepath.Join(dir, fmt.Sprintf("%d-%s.json", round, strategy))
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$", "-test.timeout=1h")
			cmd.Env = append(os.Environ(), "DBGOLD_ORACLE_SCAN_CHILD_PREFIX="+c.prefix, "DBGOLD_ORACLE_SCAN_CHILD_OWNER="+owner,
				"DBGOLD_ORACLE_SCAN_CHILD_STRATEGY="+strategy, "DBGOLD_ORACLE_SCAN_CHILD_FILE="+file)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			var result oracleScanResult
			require.NoError(t, json.Unmarshal(data, &result))
			result.Round = round + 1
			result.CPUMS = scanMS(cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime())
			result.PeakRSSMiB = float64(cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss) / 1024
			if runtime.GOOS == "darwin" {
				result.PeakRSSMiB /= 1024
			}
			for _, table := range tables {
				c.verify(t, dst, table)
			}
			results = append(results, result)
			data, err = json.Marshal(result)
			require.NoError(t, err)
			t.Logf("ORACLE_SCAN_TRIAL %s", data)
		}
	}
	if path := os.Getenv("DBGOLD_ORACLE_SCAN_RESULTS"); path != "" {
		data, err := json.MarshalIndent(results, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
}

func TestOracleGaussDBFailureIntegration(t *testing.T) {
	c := oracleScanSettings(t)
	c.pageSize, c.parallel = 20000, 1
	bad := oracleScanTable{"FAIL", 22001, "ID NUMBER(10) PRIMARY KEY, TAG VARCHAR2(16)", "id bigint PRIMARY KEY, tag varchar(2)",
		"n, CASE WHEN n = 22001 THEN 'too-long' ELSE 'ok' END", "tag = 'ok'"}
	good := oracleScanTable{"GOOD", 3, "ID NUMBER(10) PRIMARY KEY", "id bigint PRIMARY KEY", "n", "TRUE"}
	tables := []oracleScanTable{bad, good}
	dst, owner := c.seed(t, tables)
	for _, strategy := range []string{"offset", "stream"} {
		t.Run(strategy, func(t *testing.T) {
			for _, table := range tables {
				execOracleScanSQL(t, dst, "TRUNCATE TABLE "+c.targetTable(table))
			}
			m, _, _ := c.migrator(t, owner, strategy, tables)
			ctx, metrics := testMetrics(t, "data")
			name := c.prefix + "_" + bad.kind
			m.cfg.Mode, m.cfg.Filter = "include", name+","+c.prefix+"_"+good.kind
			m.cfg.MaxParallel = 1
			report := m.Run(ctx)
			require.Equal(t, 1, report.Data.Success, "%+v", report.Data.Items)
			require.Equal(t, 1, report.Data.Failed)
			require.Len(t, report.Data.Items, 1)
			item := report.Data.Items[0]
			require.NotNil(t, item.DriverError, "%s", item.Error)
			require.Equal(t, "22001", item.DriverError.SQLState, "%s", item.Error)
			require.Equal(t, 2, item.FailedPage)
			require.EqualValues(t, c.pageSize, item.CommittedRows)
			require.EqualValues(t, c.pageSize, m.oracleGaussCopies[name].committed)
			require.Equal(t, 2, m.oracleGaussCopies[name].failedPage)
			retained := bad
			retained.rows = c.pageSize
			c.verify(t, dst, retained)
			c.verify(t, dst, good)
			require.EqualValues(t, c.pageSize+good.rows, metrics.snapshot().Rows)
			t.Logf("%s SQLSTATE %s: %d confirmed rows, failed page fully rolled back, independent table copied", strategy, item.DriverError.SQLState, c.pageSize)
		})
	}
}

// Oracle 18c+ with CREATE PROCEDURE, SELECT on SYS.V_$SESSION and access to
// DBMS_SESSION.SLEEP. Observe a real server wait after COPY has started, so
// cancellation cannot pass by racing with setup or the first query.
func TestOracleGaussDBCancelIntegration(t *testing.T) {
	c := oracleScanSettings(t)
	c.pageSize, c.parallel, c.tableParallel = 20000, 1, 1
	// Keep the delayed row outside the initial prefetch even when the normal
	// comparison uses a large fetch size. No comparison DSN is modified.
	dsn, err := url.Parse(c.srcDSN)
	require.NoError(t, err)
	opts := dsn.Query()
	for key := range opts {
		if strings.EqualFold(key, "PREFETCH_ROWS") {
			opts.Del(key)
		}
	}
	opts.Set("PREFETCH_ROWS", "128")
	dsn.RawQuery = opts.Encode()
	c.srcDSN = dsn.String()
	observer, err := sql.Open("oracle", c.srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = observer.Close() })
	fn := c.prefix + "_DELAY"
	// 4095 x 3000 bytes exceeds the 8 MiB read budget but fits in one page.
	// The wait is finite even if the driver cannot interrupt an ongoing fetch.
	execOracleScanSQL(t, observer, fmt.Sprintf(`CREATE FUNCTION %s (n NUMBER) RETURN VARCHAR2 DETERMINISTIC IS
BEGIN
  IF n = 4096 THEN
    DBMS_APPLICATION_INFO.SET_ACTION('%s');
    DBMS_SESSION.SLEEP(4);
  END IF;
  RETURN RPAD('x',3000,'x');
END;`, fn, c.prefix))
	t.Cleanup(func() { _, e := observer.Exec("DROP FUNCTION " + fn); require.NoError(t, e) })
	blocked := oracleScanTable{"BLOCKED", 4096, "ID NUMBER(10) PRIMARY KEY", "id bigint PRIMARY KEY, payload text", "n", "TRUE"}
	good := oracleScanTable{"GOOD", 3, "ID NUMBER(10) PRIMARY KEY", "id bigint PRIMARY KEY", "n", "TRUE"}
	tables := []oracleScanTable{blocked, good}
	dst, owner := c.seed(t, tables)
	name := c.prefix + "_" + blocked.kind
	execOracleScanSQL(t, observer, "ALTER TABLE "+name+" ADD (PAYLOAD AS ("+fn+"(ID)) VIRTUAL)")
	m, r, w := c.migrator(t, owner, "stream", tables)
	parent, metrics := testMetrics(t, "data")
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	var copyErr error
	go func() {
		defer close(done)
		copyErr = m.migrateTableData(ctx, name)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			t.Error("copy worker did not release after cancellation")
		}
	}()
	poll, stop := context.WithTimeout(parent, 15*time.Second)
	defer stop()
	for {
		var waiting int
		err := observer.QueryRowContext(poll, `SELECT COUNT(*) FROM V$SESSION
WHERE USERNAME = :1 AND ACTION = :2 AND STATE = 'WAITING' AND EVENT = 'PL/SQL lock timer'`, owner, c.prefix).Scan(&waiting)
		require.NoError(t, err)
		if waiting == 1 && w.PoolStats().InUse == 1 {
			break
		}
		select {
		case <-done:
			t.Fatalf("migration finished before observing a blocked fetch during COPY: %v", copyErr)
		case <-poll.Done():
			t.Fatal("timed out waiting for a blocked Oracle fetch during COPY")
		case <-time.After(25 * time.Millisecond):
		}
	}
	start := time.Now()
	cancel()
	select {
	case <-done:
		t.Logf("cancellation during 4s Oracle wait returned in %s", time.Since(start))
	case <-time.After(10 * time.Second):
		t.Fatal("canceled migration did not return after the bounded Oracle wait")
	}
	require.ErrorIs(t, copyErr, context.Canceled)
	require.Zero(t, metrics.snapshot().Rows)
	require.Zero(t, m.oracleGaussCopies[name].committed)
	require.Eventually(t, func() bool { return r.PoolStats().InUse == 0 && w.PoolStats().InUse == 0 }, 3*time.Second, 25*time.Millisecond)
	blocked.rows = 0
	c.verify(t, dst, blocked)
	require.NoError(t, m.migrateTableData(parent, c.prefix+"_"+good.kind))
	c.verify(t, dst, good)
}

// Exercise real preflight, append baselines and final verification together.
// The benchmark times only data copy and runs its own independent checks.
func TestOracleGaussDBAppendIntegration(t *testing.T) {
	c := oracleScanSettings(t)
	c.pageSize, c.parallel, c.tableParallel = 20000, 2, 1
	table := oracleScanTable{"APPEND", 20001, "ID NUMBER(10) PRIMARY KEY, TAG VARCHAR2(32)", "id bigint PRIMARY KEY, tag varchar(32)",
		"n, 'row-' || TO_CHAR(n,'FM9999999990')", "tag = 'row-' || id::text"}
	tables := []oracleScanTable{table}
	dst, owner := c.seed(t, tables)
	for _, strategy := range []string{"offset", "stream"} {
		t.Run(strategy, func(t *testing.T) {
			execOracleScanSQL(t, dst, "TRUNCATE TABLE "+c.targetTable(table))
			execOracleScanSQL(t, dst, "INSERT INTO "+c.targetTable(table)+" VALUES (20002, 'row-20002')")
			m, _, _ := c.migrator(t, owner, strategy, tables)
			m.cfg.Mode, m.cfg.Filter = "include", c.prefix+"_"+table.kind
			m.cfg.ValidateData = true
			ctx, metrics := testMetrics(t, "data")
			report := m.Run(ctx)
			require.False(t, report.HasFailures(), "data issues: %+v, tables: %+v, data: %+v", report.DataIssues, report.Tables.Items, report.Data.Items)
			require.Equal(t, 1, report.Data.Success)
			require.EqualValues(t, table.rows, metrics.snapshot().Rows)
			require.Len(t, report.RowCounts, 1)
			rc := report.RowCounts[0]
			require.True(t, rc.Match)
			require.EqualValues(t, table.rows, rc.Src)
			require.Equal(t, rc.Src, rc.Dst)
			require.NotNil(t, report.DataValidation)
			require.Equal(t, validation.StatusPassed, report.DataValidation.Status)
			after := table
			after.rows++
			c.verify(t, dst, after)
		})
	}
}

func TestOracleGaussDBLargeRowIntegration(t *testing.T) {
	c := oracleScanSettings(t)
	c.parallel = 1
	// The middle CLOB alone exceeds the normal 8 MiB handoff budget.
	table := oracleScanTable{"BIGROW", 3, "ID NUMBER(10) PRIMARY KEY, PAYLOAD CLOB", "id bigint PRIMARY KEY, payload text",
		"n, RPAD(TO_CLOB('x'), CASE WHEN n=2 THEN 9437184 ELSE 15 END,'x') || TO_CHAR(n,'FM0')",
		"payload = repeat('x', CASE WHEN id=2 THEN 9437184 ELSE 15 END) || id::text"}
	tables := []oracleScanTable{table}
	dst, owner := c.seed(t, tables)
	for _, strategy := range []string{"offset", "stream"} {
		t.Run(strategy, func(t *testing.T) {
			execOracleScanSQL(t, dst, "TRUNCATE TABLE "+c.targetTable(table))
			c.pageSize, c.parallel = 20000, 1
			if strategy == "offset" {
				c.pageSize, c.parallel = 1, 2 // read the 9 MiB value through the second-page query
			}
			m, _, _ := c.migrator(t, owner, strategy, tables)
			name := c.prefix + "_" + table.kind
			require.NoError(t, m.migrateTableData(t.Context(), name))
			require.EqualValues(t, table.rows, m.oracleGaussCopies[name].committed)
			c.verify(t, dst, table)
		})
	}
}

func TestOracleGaussDBLOBPageIntegration(t *testing.T) {
	c := oracleScanSettings(t)
	// Physical insertion order differs from composite key order. The tail page
	// and the full pages include NULLs and embedded binary zero bytes.
	table := oracleScanTable{"KEYS", 17,
		`ID NUMBER(10), "Group" NUMBER(10), TXT CLOB, BIN BLOB, PRIMARY KEY ("Group", ID)`,
		`id bigint, "group" bigint, txt text, bin bytea`,
		`n, MOD(n,3), CASE WHEN MOD(n,2)=0 THEN TO_CLOB('测试-'||n) END, TO_BLOB(HEXTORAW('0001FF'))`, "TRUE"}
	tables := []oracleScanTable{table}
	_, owner := c.seed(t, tables)
	_, r, _ := c.migrator(t, owner, "offset", tables)
	name := c.prefix + "_" + table.kind
	keys := []string{"Group", "ID"}
	wantCols, wantTypes, wantRows, err := r.ReadPage(t.Context(), name, keys, 0, 20)
	require.NoError(t, err)
	require.Len(t, wantRows, table.rows)
	for offset := 0; offset < 20; offset += 4 {
		cols, types, rows, err := r.ReadLOBPage(t.Context(), name, keys, int64(offset), 4)
		require.NoError(t, err)
		require.Equal(t, wantCols, cols)
		require.Equal(t, wantTypes, types)
		require.Equal(t, wantRows[offset:min(offset+4, table.rows)], rows)
	}
}
