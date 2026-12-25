package datamigrate

import (
	"context"
	"errors"
	"maps"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"

	"github.com/stretchr/testify/require"
)

type gbase8aPartitionFixture struct {
	spec    *source.PartitionSpec
	rows    map[string]int64
	streams []string
}

func (*gbase8aPartitionFixture) Schema() string { return "dst" }
func (f *gbase8aPartitionFixture) PartitionMetadata(context.Context, string) (*source.PartitionSpec, error) {
	return f.spec, nil
}
func (f *gbase8aPartitionFixture) GBase8aPartitionMetadata(context.Context, string) (*source.PartitionSpec, error) {
	return f.spec, nil
}
func (f *gbase8aPartitionFixture) GBase8aLeafCounts(context.Context, string, *source.PartitionSpec) (map[string]int64, error) {
	return maps.Clone(f.rows), nil
}
func (f *gbase8aPartitionFixture) StreamGBase8aRows(_ context.Context, _ string, leaf string, _ []source.ColumnInfo, _ int, consume func([][]any) error) error {
	f.streams = append(f.streams, leaf)
	key := leaf
	if key != "" {
		key = "src." + leaf
	}
	var batch [][]any
	for range f.rows[key] {
		batch = append(batch, []any{leaf})
	}
	if len(batch) == 0 {
		return nil
	}
	return consume(batch)
}

func newGBase8aPartitionFixture(t *testing.T) (*gbase8aPartitionPlan, *gbase8aPartitionFixture, *gbase8aPartitionFixture) {
	t.Helper()
	s := &source.PartitionSpec{Method: "LIST COLUMNS", Keys: []source.PartitionKey{{Column: "id", DataType: "int"}}, RowMovement: "enabled", Partitions: []source.Partition{
		{Schema: "src", Name: "A", Ordinal: 1, Values: [][]source.PartitionValue{{{Kind: "number", Text: "1"}}}},
		{Schema: "src", Name: "B", Ordinal: 2, Values: [][]source.PartitionValue{{{Kind: "number", Text: "2"}}}},
		{Schema: "src", Name: "Empty", Ordinal: 3, Values: [][]source.PartitionValue{{{Kind: "number", Text: "3"}}}},
	}}
	p, err := planGBase8aPartitions(&source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{{Name: "id", DataType: "int"}}, Partition: s}, false, nil)
	require.NoError(t, err)
	require.NoError(t, p.Bind("dst", []dialect.Statement{{SQL: "CREATE TABLE orders (id INT)" + p.Clause}}))
	require.NotEmpty(t, p.Report().Plan.Fingerprint)
	r := &gbase8aPartitionFixture{spec: s, rows: map[string]int64{"src.A": 2, "src.B": 1, "src.Empty": 0}}
	w := &gbase8aPartitionFixture{spec: source.ClonePartitionSpec(p.Plan.Target), rows: map[string]int64{"dst.a": 7, "dst.b": 5, "dst.empty": 1}}
	return p, r, w
}

func TestGBase8aPartitionAppendCounts(t *testing.T) {
	for _, test := range []string{"ok", "wrong leaf", "wrong commits", "moved boundary", "missing count"} {
		t.Run(test, func(t *testing.T) {
			p, r, w := newGBase8aPartitionFixture(t)
			n, err := p.Copy(t.Context(), r, w, "orders", nil, 10, func(_ string, _ int64, rows [][]any) (int64, int64, error) {
				if rows[0][0] == "A" {
					w.rows["dst.a"] += 2
				} else {
					w.rows["dst.b"]++
				}
				return int64(len(rows)), 0, nil
			})
			require.NoError(t, err)
			require.Equal(t, int64(3), n)
			require.Equal(t, []string{"A", "B", "Empty"}, r.streams)
			require.Equal(t, int64(13), p.AppendBaseline)
			require.Equal(t, int64(7), p.Baseline["dst.a"])
			switch test {
			case "wrong leaf":
				w.rows["dst.a"]--
				w.rows["dst.b"]++
			case "wrong commits":
				p.committedByLeaf["src.A"]--
				p.committedByLeaf["src.B"]++
			case "moved boundary":
				w.spec.Partitions[1].Values[0][0].Text = "99"
			case "missing count":
				delete(w.rows, "dst.empty")
			}
			count, err := p.Verify(t.Context(), r, w, "orders")
			if test == "ok" {
				require.NoError(t, err)
				require.Equal(t, TableRowCount{Table: "orders", Src: 3, Dst: 3, Match: true}, count)
			} else {
				require.Error(t, err)
				require.False(t, count.Match)
				if test == "wrong leaf" || test == "wrong commits" {
					require.Equal(t, TableRowCount{Table: "orders", Src: 3, Dst: 3}, count)
					require.ErrorContains(t, err, "分区 A")
				}
			}
		})
	}
}

func TestGBase8aPartitionDriftStopsBeforeWrite(t *testing.T) {
	for _, test := range []string{"missing baseline", "ordinary target", "changed source", "changed target", "missing source"} {
		t.Run(test, func(t *testing.T) {
			p, r, w := newGBase8aPartitionFixture(t)
			switch test {
			case "missing baseline":
				delete(w.rows, "dst.empty")
			case "ordinary target":
				w.spec = nil
			case "changed source":
				r.spec.Keys[0].DataType = "bigint"
			case "changed target":
				w.spec.Partitions[0].Name = "other"
			case "missing source":
				r.spec = nil
			}
			n, err := p.Copy(t.Context(), r, w, "orders", nil, 10, func(_ string, _ int64, rows [][]any) (int64, int64, error) {
				t.Fatal("unexpected target write")
				return 0, 0, nil
			})
			require.Error(t, err)
			require.Zero(t, n)
			require.Empty(t, r.streams)
		})
	}
}

func TestGBase8aPartialBatchCannotSucceed(t *testing.T) {
	p, r, w := newGBase8aPartitionFixture(t)
	sentinel := errors.New("second statement failed")
	n, err := p.Copy(t.Context(), r, w, "orders", nil, 10, func(string, int64, [][]any) (int64, int64, error) { return 1, 0, sentinel })
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, int64(1), n)
	require.Equal(t, []string{"A"}, r.streams)
	require.Equal(t, int64(1), p.CommittedRows)
	count, err := p.Verify(t.Context(), r, w, "orders")
	require.Error(t, err)
	require.False(t, count.Match)
}

func TestGBase8aOrdinaryTableAppend(t *testing.T) {
	p, err := planGBase8aPartitions(&source.TableDDLInfo{TableName: "Orders"}, true, nil)
	require.NoError(t, err)
	require.Nil(t, p.Report())
	r := &gbase8aPartitionFixture{rows: map[string]int64{"": 3}}
	w := &gbase8aPartitionFixture{rows: map[string]int64{"": 7}}
	n, err := p.Copy(t.Context(), r, w, "orders", nil, 10, func(_ string, _ int64, rows [][]any) (int64, int64, error) {
		w.rows[""] += int64(len(rows))
		return int64(len(rows)), 0, nil
	})
	require.NoError(t, err)
	require.Equal(t, int64(3), n)
	require.Equal(t, int64(7), p.AppendBaseline)
	count, err := p.Verify(t.Context(), r, w, "orders")
	require.NoError(t, err)
	require.Equal(t, TableRowCount{Table: "orders", Src: 3, Dst: 3, Match: true}, count)
}
