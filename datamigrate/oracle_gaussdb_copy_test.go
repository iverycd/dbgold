package datamigrate

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type oracleCopyReader struct {
	*fullScanTestReader
	batch   int
	readErr error
}

func (*oracleCopyReader) DBType() string { return "oracle" }

func (r *oracleCopyReader) StreamOracleRows(ctx context.Context, table string, keys []string, pageSize, budget int, consume func([]string, []string, [][]any) error) error {
	if !slices.Equal(keys, []string{"Id"}) || budget != 8<<20 {
		return fmt.Errorf("unexpected order %v or byte budget %d", keys, budget)
	}
	r.streams++
	rows := r.rows[table]
	for len(rows) > 0 {
		n := min(r.batch, len(rows), pageSize)
		if err := consume([]string{"Id"}, []string{"INT"}, rows[:n]); err != nil {
			return err
		}
		rows = rows[n:]
	}
	if r.readErr != nil {
		return r.readErr
	}
	return ctx.Err()
}

type oracleCopyWriter struct {
	*mockWriter
	mu                  sync.Mutex
	active, peak, calls int
	colType             string
	pages               [][]int
	beforeRead          func(context.Context) error
	commit              func(context.Context, int) error
}

func (*oracleCopyWriter) DBType() string { return "gaussdb" }

func (w *oracleCopyWriter) CopyOraclePage(ctx context.Context, table string, cols, types []string, next func() ([][]any, error)) (target.OracleCopyTiming, error) {
	timing := target.OracleCopyTiming{Send: time.Millisecond}
	if table != "t" || !slices.Equal(cols, []string{"id"}) || !slices.Equal(types, []string{w.colType}) {
		return timing, fmt.Errorf("unexpected page metadata %s %v %v", table, cols, types)
	}
	w.mu.Lock()
	w.calls++
	w.active++
	w.peak = max(w.peak, w.active)
	w.mu.Unlock()
	defer func() { w.mu.Lock(); w.active--; w.mu.Unlock() }()
	if w.beforeRead != nil {
		if err := w.beforeRead(ctx); err != nil {
			return timing, err
		}
	}
	var ids []int
	for {
		batch, err := next()
		if err != nil {
			return timing, err
		}
		if batch == nil {
			break
		}
		for _, row := range batch {
			ids = append(ids, row[0].(int))
		}
	}
	if len(ids) == 0 {
		return timing, errors.New("empty transaction")
	}
	if w.commit != nil {
		if err := w.commit(ctx, ids[0]); err != nil {
			return timing, err
		}
	}
	w.mu.Lock()
	w.pages = append(w.pages, ids)
	w.mu.Unlock()
	return timing, nil
}

func oracleCopyFixture(n int) (*Migrator, *oracleCopyReader, *oracleCopyWriter) {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{i + 1}
	}
	r := &oracleCopyReader{fullScanTestReader: &fullScanTestReader{mockReader: &mockReader{
		tables: []string{"T"}, pk: map[string][]string{"T": {"Id"}}, rows: map[string][][]any{"T": rows},
	}}, batch: 7001}
	w := &oracleCopyWriter{mockWriter: &mockWriter{}, colType: "INT"}
	m, _ := newTestMigrator(r, w)
	m.cfg.PageSize, m.cfg.IntraTableParallel = 20000, 1
	m.cfg.LowerCaseNames, m.cfg.OracleReadStrategy = true, "stream"
	m.prepareOracleGaussCopies(r.tables, nil)
	return m, r, w
}

type oracleTestLOBReader struct {
	*oracleCopyReader
	colType  string
	lobPages int
}

func (r *oracleTestLOBReader) ReadPage(ctx context.Context, table string, keys []string, offset, limit int64) ([]string, []string, [][]any, error) {
	cols, _, rows, err := r.oracleCopyReader.ReadPage(ctx, table, keys, offset, limit)
	return cols, []string{r.colType}, rows, err
}

func (r *oracleTestLOBReader) ReadLOBPage(ctx context.Context, table string, keys []string, offset, limit int64) ([]string, []string, [][]any, error) {
	r.mu.Lock()
	r.lobPages++
	r.mu.Unlock()
	return r.ReadPage(ctx, table, keys, offset, limit)
}

func TestOracleGaussDBCopyLOBPagesRequireKeysAndMultipleParallelBatches(t *testing.T) {
	for _, tc := range []struct {
		typ            string
		key            bool
		parallel, want int
	}{
		{"LONGVARCHAR", true, 2, 2}, {"LONGRAW", true, 2, 2}, {"CLOB", true, 2, 2},
		{"OCICLOBLOCATOR", true, 2, 2}, {"OCIBLOBLOCATOR", true, 2, 2},
		{"BLOB", false, 2, 0}, {"VARCHAR2", true, 2, 0}, {"NCLOB", true, 3, 0},
		{"LONGVARCHAR", true, 8, 0}, {"CLOB", true, 1, 0},
	} {
		m, r, w := oracleCopyFixture(5)
		reader := &oracleTestLOBReader{oracleCopyReader: r, colType: tc.typ}
		m.reader, w.colType = reader, tc.typ
		m.cfg.PageSize, m.cfg.IntraTableParallel, m.cfg.OracleReadStrategy = 2, tc.parallel, "offset"
		if !tc.key {
			delete(r.pk, "T")
		}
		require.NoError(t, m.migrateTableData(t.Context(), "T"))
		require.Equal(t, tc.want, reader.lobPages, "%s, parallel=%d", tc.typ, tc.parallel)
		require.Equal(t, 3, r.pages)
		require.EqualValues(t, 5, m.oracleGaussCopies["T"].committed)
	}
}

func TestOracleGaussDBCopyTransactionBoundaries(t *testing.T) {
	for _, n := range []int{0, 1, 19999, 20000, 20001, 236179} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			m, r, w := oracleCopyFixture(n)
			ctx, metrics := testMetrics(t, "data")
			require.NoError(t, m.migrateTableData(ctx, "T"))
			require.Equal(t, 1, r.streams)
			require.Zero(t, r.counts+r.pages)
			require.Equal(t, (n+19999)/20000, w.calls)
			require.Len(t, w.pages, w.calls)
			pos := 0
			for _, page := range w.pages {
				require.Len(t, page, min(n-pos, 20000))
				for _, id := range page {
					pos++
					if id != pos {
						t.Fatalf("row %d got %d", pos, id)
					}
				}
			}
			require.Equal(t, n, pos)
			s := m.oracleGaussCopies["T"]
			require.Equal(t, time.Duration(w.calls)*time.Millisecond, s.timing.Send)
			require.Equal(t, min(n, 1), s.peakWrites)
			require.Zero(t, s.activeWrites)
			if n > 0 {
				require.Positive(t, s.inputWait)
			}
			require.EqualValues(t, n, s.committed)
			snap := metrics.snapshot()
			require.EqualValues(t, n, snap.Rows)
			require.EqualValues(t, n*8, snap.Bytes)
			require.Len(t, snap.Copies, 1)
			require.Equal(t, snap.Rows, snap.Copies[0].Rows)
			require.Equal(t, snap.Bytes, snap.Copies[0].Bytes)
		})
	}
}

func TestOracleGaussDBCopyLogUsesAcknowledgedRows(t *testing.T) {
	for _, strategy := range []string{"offset", "stream"} {
		t.Run(strategy, func(t *testing.T) {
			m, _, w := oracleCopyFixture(3)
			m.cfg.PageSize, m.cfg.OracleReadStrategy = 2, strategy
			ch := make(chan string, 12)
			m.log = NewLogger(ch)
			w.commit = func(_ context.Context, id int) error {
				if id == 3 {
					return errors.New("commit acknowledgement lost")
				}
				return nil
			}
			require.Error(t, m.migrateTableData(t.Context(), "T"))
			close(ch)
			var summaries []string
			for line := range ch {
				if strings.Contains(line, "复制速度") {
					summaries = append(summaries, line)
				}
			}
			require.Len(t, summaries, 1)
			require.Contains(t, summaries[0], strategy+" 已提交 2 行")
			require.Contains(t, summaries[0], "并发 COPY 峰值=1")
			require.Contains(t, summaries[0], "写端等待数据=")
		})
	}
}

func TestOracleGaussDBCopyFailedPage(t *testing.T) {
	for _, strategy := range []string{"", "offset", "stream"} {
		for _, page := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/page%d", strategy, page), func(t *testing.T) {
				m, _, w := oracleCopyFixture(60001)
				m.cfg.OracleReadStrategy = strategy
				local := errors.New("SQLSTATE 22001 value too long")
				w.commit = func(_ context.Context, id int) error {
					if id == 1+(page-1)*20000 {
						return local
					}
					return nil
				}
				ctx, metrics := testMetrics(t, "data")
				parent, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)
				err := m.migrateTableData(context.WithValue(parent, oracleDamengTaskKey{}, cancel), "T")
				require.ErrorIs(t, err, local)
				require.ErrorContains(t, err, fmt.Sprintf("第 %d 页", page))
				require.NoError(t, parent.Err())
				s := m.oracleGaussCopies["T"]
				require.Equal(t, page, s.failedPage)
				require.Equal(t, page, w.calls)
				require.Len(t, w.pages, page-1)
				require.EqualValues(t, (page-1)*20000, s.committed)
				require.Equal(t, s.committed, metrics.snapshot().Rows)
			})
		}
	}
}

func TestOracleGaussDBCopyReadErrorRollsBackPartialPage(t *testing.T) {
	m, r, w := oracleCopyFixture(30001)
	r.readErr = errors.New("unexpected Oracle read failure")
	err := m.migrateTableData(t.Context(), "T")
	require.ErrorIs(t, err, r.readErr)
	require.ErrorContains(t, err, "第 2 页读取失败")
	require.Equal(t, 2, w.calls)
	require.Len(t, w.pages, 1)
	require.EqualValues(t, 20000, m.oracleGaussCopies["T"].committed)
	require.Equal(t, 2, m.oracleGaussCopies["T"].failedPage)
	require.Zero(t, w.active)
}

func TestOracleGaussDBCopyCancelBlocked(t *testing.T) {
	for _, wait := range []string{"handoff", "slot"} {
		t.Run(wait, func(t *testing.T) {
			m, _, w := oracleCopyFixture(60001)
			m.cfg.IntraTableParallel = 2
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan struct{}, 2)
			hold := func(ctx context.Context) error {
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			want := 1
			if wait == "handoff" {
				w.beforeRead = hold
			} else {
				want = 2
				w.commit = func(ctx context.Context, _ int) error { return hold(ctx) }
			}
			done := make(chan error, 1)
			go func() { done <- m.migrateTableData(ctx, "T") }()
			for range want {
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("writer never started")
				}
			}
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(3 * time.Second):
				t.Fatal("worker failed to exit")
			}
			require.Equal(t, want, w.peak)
			require.Zero(t, w.active)
			require.Empty(t, w.pages)
			require.Zero(t, m.oracleGaussCopies["T"].committed)
		})
	}
}

// Page 2 can fail while page 1 has been sent but its COMMIT acknowledgement
// is still in transit. Preserve the actual outcome of both operations.
func TestOracleGaussDBCopyConcurrentFailure(t *testing.T) {
	for _, strategy := range []string{"stream", "offset"} {
		for _, fatal := range []bool{false, true} {
			t.Run(strategy+fmt.Sprint(fatal), func(t *testing.T) {
				m, _, w := oracleCopyFixture(60001)
				m.cfg.IntraTableParallel = 2
				m.cfg.OracleReadStrategy = strategy
				ctx, metrics := testMetrics(t, "data")
				ctx, timeout := context.WithTimeout(ctx, 5*time.Second)
				defer timeout()
				parent, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)
				cause := errors.New("SQLSTATE 22001")
				if fatal {
					cause = driver.ErrBadConn
				}
				firstReady := make(chan struct{})
				w.commit = func(ctx context.Context, id int) error {
					if id == 1 {
						close(firstReady)
						<-ctx.Done()
						return nil
					}
					select {
					case <-firstReady:
						return cause
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				err := m.migrateTableData(context.WithValue(parent, oracleDamengTaskKey{}, cancel), "T")
				require.ErrorIs(t, err, cause)
				require.ErrorContains(t, err, "第 2 页写入失败")
				require.Equal(t, fatal, parent.Err() != nil)
				require.Equal(t, 2, w.calls)
				require.Equal(t, 2, w.peak)
				require.Zero(t, w.active)
				require.Len(t, w.pages, 1)
				s := m.oracleGaussCopies["T"]
				require.Equal(t, 2, s.failedPage)
				require.Equal(t, 2, s.peakWrites)
				require.Zero(t, s.activeWrites)
				if strategy == "offset" {
					require.Zero(t, s.inputWait)
				}
				require.EqualValues(t, 20000, s.committed)
				require.Equal(t, s.committed, metrics.snapshot().Rows)
			})
		}
	}

}

func TestOracleGaussDBCopyPagedAndCDC(t *testing.T) {
	for _, cdc := range []bool{false, true} {
		m, r, w := oracleCopyFixture(5)
		m.cfg.IntraTableParallel, m.cfg.PageSize = 2, 2
		if cdc {
			m.cfg.MigrationPurpose = "cdc"
			m.cfg.IntraTableParallel = 1
		} else {
			m.cfg.OracleReadStrategy = ""
		}
		require.NoError(t, m.migrateTableData(t.Context(), "T"))
		require.Zero(t, r.streams)
		require.Equal(t, 3, r.pages)
		if cdc {
			require.Zero(t, w.calls)
			require.Len(t, w.copied, 3)
		} else {
			require.Equal(t, 1, r.counts)
			require.Len(t, w.pages, 3)
			require.EqualValues(t, 5, m.oracleGaussCopies["T"].committed)
		}
	}
}

func TestOracleGaussDBCopyDirectDefaults(t *testing.T) {
	_, r, w := oracleCopyFixture(1)
	m := NewMigrator(r, w, &Job{}, Config{OracleReadStrategy: "stream"})
	require.Equal(t, 20000, m.cfg.PageSize)
	require.Equal(t, 10, m.cfg.MaxParallel)
}
