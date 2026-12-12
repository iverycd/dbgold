package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

type nativeStreamFixture struct {
	*mockReader
	strategy string
	third    chan struct{}
}

func (r *nativeStreamFixture) StreamNativeMySQLRows(ctx context.Context, table string, cols []source.ColumnInfo, strategy string, size int, consume func([]string, []string, [][]any) error) error {
	if table != "Mixed" || len(cols) != 1 || cols[0].Name != "Value" || size != 20000 {
		return fmt.Errorf("wrong stream plan: %s %+v %d", table, cols, size)
	}
	r.strategy = strategy
	for page := 1; page <= 3; page++ {
		if page == 3 {
			close(r.third)
		}
		if err := consume([]string{"Value"}, []string{"mysql-native:int"}, [][]any{{page}, {page}}); err != nil {
			return err
		}
	}
	return nil
}

type nativeWriterFixture struct {
	*mockWriter
	calls atomic.Int32
	exec  func(context.Context, int) error
}

func (*nativeWriterFixture) DBType() string { return "mysql" }
func (w *nativeWriterFixture) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	w.calls.Add(1)
	if table != "mixed" || !slices.Equal(cols, []string{"value"}) || !slices.Equal(types, []string{"mysql-native:int"}) {
		return fmt.Errorf("wrong target: %s %v %v", table, cols, types)
	}
	return w.exec(ctx, rows[0][0].(int))
}

func TestNativeMySQLCopyCommittedPages(t *testing.T) {
	for _, test := range []struct {
		part     bool
		strategy string
		parallel int
	}{{false, "offset", 1}, {true, "stream", 2}} {
		t.Run(test.strategy, func(t *testing.T) {
			r := &nativeStreamFixture{mockReader: &mockReader{}, third: make(chan struct{})}
			w := &nativeWriterFixture{mockWriter: &mockWriter{}}
			m, job := newTestMigrator(r, w)
			defer job.Cancel()
			m.cfg.PageSize, m.cfg.IntraTableParallel, m.cfg.LowerCaseNames, m.cfg.MySQLReadStrategy = 0, test.parallel, true, "offset"
			plan := &nativeMySQLTable{
				Target:  "mixed",
				Columns: []source.ColumnInfo{{Name: "Value", DataType: "int", Extra: "INVISIBLE"}, {Name: "Computed", Generated: "Value+1"}},
			}
			m.mysqlNative = &nativeMySQLRun{tables: map[string]*nativeMySQLTable{"Mixed": plan}}
			if test.part {
				m.partitionState = &partitionRunState{tables: map[string]*PartitionTableResult{"Mixed": {Plan: &partition.Plan{}}}}
			}
			first := make(chan struct{})
			duplicate := errors.New("duplicate key")
			w.exec = func(ctx context.Context, page int) error {
				switch page {
				case 1:
					close(first)
					if test.parallel > 1 {
						// Simulate a successful commit whose acknowledgement arrives
						// after the second writer cancels the stream.
						<-ctx.Done()
					}
					return nil
				case 2:
					if test.parallel > 1 {
						select {
						case <-first:
						case <-ctx.Done():
							return ctx.Err()
						}
						select {
						case <-r.third:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return duplicate
				default:
					return errors.New("third page should never be written")
				}
			}
			parent, metrics := testMetrics(t, "data")
			ctx, cancel := context.WithTimeout(parent, 5*time.Second)
			defer cancel()
			committed, page, err := m.copyNativeMySQLTable(ctx, "Mixed")
			require.ErrorIs(t, err, duplicate)
			require.EqualValues(t, 2, committed)
			require.Equal(t, committed, metrics.snapshot().Rows)
			require.EqualValues(t, 16, metrics.snapshot().Bytes)
			require.Equal(t, 2, page)
			require.EqualValues(t, 2, w.calls.Load())
			require.Equal(t, test.strategy, r.strategy)
			require.NoError(t, ctx.Err())
		})
	}
}
