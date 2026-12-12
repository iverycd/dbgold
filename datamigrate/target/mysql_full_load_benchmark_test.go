package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strconv"
	"strings"
	"testing"

	"dbgold/datamigrate/valueconv"
)

// This sink measures writer and database/sql overhead only. It neither
// simulates network latency nor estimates MySQL server throughput.
type mysqlLoadSink struct {
	driver.Connector
	execs, commits int
}

func (s *mysqlLoadSink) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *mysqlLoadSink) Close() error                                 { return nil }
func (s *mysqlLoadSink) Begin() (driver.Tx, error)                    { return s, nil }
func (s *mysqlLoadSink) Commit() error                                { s.commits++; return nil }
func (s *mysqlLoadSink) Rollback() error                              { return nil }
func (s *mysqlLoadSink) Prepare(query string) (driver.Stmt, error) {
	return &mysqlLoadStatement{sink: s, inputs: strings.Count(query, "?")}, nil
}
func (s *mysqlLoadSink) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &mysqlLoadSettings{}, nil
}

type mysqlLoadSettings struct{ read bool }

func (*mysqlLoadSettings) Columns() []string { return []string{"sql_mode", "max_allowed_packet"} }
func (*mysqlLoadSettings) Close() error      { return nil }
func (r *mysqlLoadSettings) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	dest[0], dest[1] = fullLoadModes, int64(4<<20)
	return nil
}

type mysqlLoadStatement struct {
	driver.Stmt
	sink   *mysqlLoadSink
	inputs int
}

func (s *mysqlLoadStatement) NumInput() int { return s.inputs }
func (s *mysqlLoadStatement) Close() error  { return nil }
func (s *mysqlLoadStatement) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.sink.execs++
	return driver.RowsAffected(len(args) / 2), nil
}

func BenchmarkMySQLFullLoad(b *testing.B) {
	rows := make([][]any, 20000)
	for i := range rows {
		rows[i] = []any{int64(i), "row-" + strconv.Itoa(i)}
	}
	cols, types := []string{"id", "tag"}, []string{"BIGINT", "VARCHAR"}
	for _, mode := range []string{"scalar", "batch"} {
		b.Run(mode, func(b *testing.B) {
			sink := &mysqlLoadSink{}
			db := sql.OpenDB(sink)
			defer db.Close()
			w := &MySQLWriter{db: db, schema: "dst", srcType: "dameng", valueConv: valueconv.NewMySQL()}
			ctx := b.Context()
			expected := len(rows)
			if mode == "batch" {
				ctx = WithMySQLFullLoad(ctx)
				expected /= mysqlInsertMaxRows
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := w.CopyData(ctx, "T", cols, types, rows); err != nil {
					b.Fatal(err)
				}
			}
			if sink.execs != b.N*expected || sink.commits != b.N {
				b.Fatalf("for %d pages got %d executes and %d commits", b.N, sink.execs, sink.commits)
			}
			b.ReportMetric(float64(sink.execs)/float64(b.N), "inserts/page")
		})
	}
}
