package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type mongoRunReader struct {
	*mockReader
	spec                *source.PartitionSpec
	counts              map[string]int64
	described, scanned  []string
	closed, wholeCounts int
}

func (s *mongoRunReader) DescribeValidationTable(_ context.Context, name string) (validation.Table, error) {
	s.described = append(s.described, name)
	return validation.Table{
		Columns:    []validation.Column{{Name: "Id", DatabaseType: "bigint", Kind: validation.Number, Precision: 19}},
		PrimaryKey: []string{"Id"},
	}, nil
}

func (s *mongoRunReader) CountRows(_ context.Context, name string) (int64, error) {
	s.wholeCounts++
	return int64(len(s.rows[name])), nil
}
func (s *mongoRunReader) PartitionMetadata(context.Context, string) (*source.PartitionSpec, error) {
	return s.spec, nil
}
func (*mongoRunReader) PartitionRoots(context.Context) (map[string]string, error) { return nil, nil }
func (*mongoRunReader) StreamPartitionRows(context.Context, string, int, func([]string, []string, [][]any) error) error {
	return errors.New("unexpected SQL migration scanner")
}
func (s *mongoRunReader) CountPartitionRows(context.Context, string, *source.PartitionSpec) (map[string]int64, error) {
	return s.counts, nil
}

type mongoRunStream struct {
	contentTestStream
	reader *mongoRunReader
}

func (s *mongoRunStream) Close() error { s.reader.closed++; return nil }
func (s *mongoRunReader) open(name string) (validation.RowStream, error) {
	s.scanned = append(s.scanned, name)
	return &mongoRunStream{contentTestStream{rows: s.rows[name]}, s}, nil
}
func (s *mongoRunReader) OpenValidationScan(_ context.Context, name string, _ []validation.Column) (validation.RowStream, error) {
	return s.open(name)
}
func (s *mongoRunReader) OpenPartitionValidationScan(_ context.Context, _ string, location validation.PartitionLocation, _ []validation.Column) (validation.RowStream, error) {
	return s.open(location.Name)
}

type mongoRunCollection struct {
	id    string
	count int64
}

// Renaming really moves the simulated UUID, even when the response is lost.
// Callbacks let tests inject external collection changes at I/O boundaries.
type mongoRunTarget struct {
	required                              []string
	indexes                               []mongoUniqueIndex
	collections                           map[string]*mongoRunCollection
	indexed, inspected, created, dropped  []string
	inserts, renames                      int
	afterCount, afterInsert               func(string)
	renameFailure, renameReply, dropError error
	shortAck                              bool
}

func (d *mongoRunTarget) inspect(ctx context.Context, name string) (mongoCollection, error) {
	d.inspected = append(d.inspected, name)
	if c := d.collections[name]; c != nil {
		return mongoCollection{id: c.id, validator: true, required: d.required}, ctx.Err()
	}
	return mongoCollection{}, ctx.Err()
}
func (d *mongoRunTarget) uniqueIndexes(ctx context.Context, name string) ([]mongoUniqueIndex, error) {
	d.indexed = append(d.indexed, name)
	return d.indexes, ctx.Err()
}
func (d *mongoRunTarget) count(ctx context.Context, name string) (int64, error) {
	n := d.collections[name].count
	if d.afterCount != nil {
		d.afterCount(name)
	}
	return n, ctx.Err()
}
func (d *mongoRunTarget) create(_ context.Context, name string) error {
	if d.collections[name] != nil {
		return errors.New("collection exists")
	}
	d.collections[name] = &mongoRunCollection{id: "new-" + name}
	d.created = append(d.created, name)
	return nil
}
func (d *mongoRunTarget) insert(_ context.Context, name string, docs []bson.Raw) (int64, error) {
	d.inserts++
	n := int64(len(docs))
	for _, doc := range docs {
		if !doc.Lookup("_id").Equal(doc.Lookup("Id")) {
			return 0, errors.New("lost original primary key")
		}
	}
	d.collections[name].count += n
	if d.afterInsert != nil {
		d.afterInsert(name)
	}
	if d.shortAck {
		n--
	}
	return n, nil
}
func (d *mongoRunTarget) rename(_ context.Context, from, to string, replace bool) error {
	d.renames++
	if d.renameFailure != nil {
		return d.renameFailure
	}
	if !replace && d.collections[to] != nil {
		return errors.New("target exists")
	}
	d.collections[to] = d.collections[from]
	delete(d.collections, from)
	return d.renameReply
}
func (d *mongoRunTarget) drop(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.dropped = append(d.dropped, name)
	if d.dropError != nil {
		return d.dropError
	}
	delete(d.collections, name)
	return nil
}

func mongoRunFixture(mode string) (*mongoRun, *mongoRunReader, *mongoRunTarget) {
	s := &mongoRunReader{mockReader: &mockReader{tables: []string{"Orders"}, rows: map[string][][]any{"Orders": {{1}, {2}}}}}
	d := &mongoRunTarget{indexes: []mongoUniqueIndex{{Name: "unique_email", Key: bson.D{{Key: "Id", Value: 1}}}}, collections: map[string]*mongoRunCollection{"Orders": {id: "old", count: 8}}}
	m := &mongoRun{cfg: MongoConfig{Mode: "all", WriteMode: mode, PageSize: 2, MaxParallel: 1}, src: s, dst: d, log: NewLogger(nil),
		preflight: &MongoPreflight{Database: "test", WriteMode: mode}}
	return m, s, d
}

func TestMongoRunCancelReleasesCursorAndStaging(t *testing.T) {
	m, s, d := mongoRunFixture("overwrite")
	m.cfg.PageSize = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.afterInsert = func(string) { cancel() }
	r := m.run(ctx)
	require.True(t, r.HasFailures())
	tr := r.MongoPreflight.Tables[0]
	require.Equal(t, "cancelled", tr.Status)
	require.Equal(t, 1, s.closed)
	require.Equal(t, 1, d.inserts)
	require.Equal(t, int64(1), tr.Committed)
	require.Zero(t, tr.Added)
	require.Empty(t, tr.TemporaryCollection)
	require.Len(t, d.created, 1)
	require.True(t, strings.HasPrefix(d.created[0], "dbgold_tmp_"))
	require.Equal(t, d.created, d.dropped)
	require.Zero(t, d.renames)
	require.Equal(t, map[string]*mongoRunCollection{"Orders": {id: "old", count: 8}}, d.collections)
}

func TestMongoRunOverwriteIdentityAndRecovery(t *testing.T) {
	t.Run("rename rejected by database", func(t *testing.T) {
		m, _, d := mongoRunFixture("overwrite")
		d.renameFailure = errors.New("operation denied")
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		require.Equal(t, 1, d.renames)
		require.Equal(t, d.created, d.dropped)
		require.Equal(t, mongoRunCollection{"old", 8}, *d.collections["Orders"])
		tr := r.MongoPreflight.Tables[0]
		require.Contains(t, tr.Error, "operation denied")
		require.Zero(t, tr.Added)
	})
	t.Run("destination replaced during copy", func(t *testing.T) {
		m, _, d := mongoRunFixture("overwrite")
		d.afterInsert = func(string) { d.collections["Orders"] = &mongoRunCollection{"replacement", 30} }
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		require.Contains(t, r.MongoPreflight.Tables[0].Error, "身份")
		require.Equal(t, mongoRunCollection{"replacement", 30}, *d.collections["Orders"])
		require.Zero(t, d.renames)
		require.Equal(t, d.created, d.dropped)
	})
	t.Run("staging name reused", func(t *testing.T) {
		m, _, d := mongoRunFixture("overwrite")
		d.afterInsert = func(name string) { d.collections[name].id = "unrelated" }
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		tr := r.MongoPreflight.Tables[0]
		require.Contains(t, strings.Join(tr.Warnings, ""), "清理失败")
		require.Equal(t, "unrelated", d.collections[tr.TemporaryCollection].id)
		require.Equal(t, "old", d.collections["Orders"].id)
		require.Empty(t, d.dropped)
		require.Zero(t, d.renames)
	})
	t.Run("rename succeeded but response lost", func(t *testing.T) {
		m, _, d := mongoRunFixture("overwrite")
		d.renameReply = errors.New("connection lost")
		r := m.run(t.Context())
		require.False(t, r.HasFailures())
		require.Equal(t, 1, d.renames)
		require.Empty(t, d.dropped)
		require.Equal(t, "new-"+d.created[0], d.collections["Orders"].id)
		tr := r.MongoPreflight.Tables[0]
		require.Empty(t, tr.TemporaryCollection)
		require.Contains(t, strings.Join(tr.Warnings, ""), "UUID")
		require.Equal(t, int64(2), tr.Added)
	})
	t.Run("cleanup failed", func(t *testing.T) {
		m, s, d := mongoRunFixture("overwrite")
		s.rows["Orders"] = [][]any{{nil}}
		d.dropError = errors.New("drop denied")
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		tr := r.MongoPreflight.Tables[0]
		require.Equal(t, d.created[0], tr.TemporaryCollection)
		require.Contains(t, strings.Join(tr.Warnings, ""), "drop denied")
		require.Equal(t, "old", d.collections["Orders"].id)
		require.Zero(t, d.renames)
		require.Equal(t, 1, s.closed)
	})
}

func TestMongoRunPartitionCounts(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		m, s, d := mongoRunFixture("append")
		s.spec = &source.PartitionSpec{Partitions: []source.Partition{{Name: "p1", Ordinal: 1}, {Name: "p2", Ordinal: 2}}}
		s.counts = map[string]int64{"p1": 1, "p2": 1}
		s.rows["p1"], s.rows["p2"] = [][]any{{1}}, [][]any{{2}}
		if mismatch {
			// Same table total, different per-partition distribution.
			s.rows["p1"], s.rows["p2"] = s.rows["Orders"], nil
		}
		r := m.run(t.Context())
		require.Equal(t, mismatch, r.HasFailures())
		require.Zero(t, s.wholeCounts)
		require.Len(t, r.RowCounts, 1)
		require.Equal(t, TableRowCount{Table: "Orders", Src: 2, Dst: 2, Match: !mismatch}, r.RowCounts[0])
		require.Equal(t, int64(10), d.collections["Orders"].count)
		if mismatch {
			require.Equal(t, []string{"p1"}, s.scanned)
			require.Contains(t, r.MongoPreflight.Tables[0].Error, "p1")
			require.Equal(t, rowCountMismatch, r.DataIssues[0].Kind)
		} else {
			require.Equal(t, []string{"p1", "p2"}, s.scanned)
		}
		require.Equal(t, len(s.scanned), s.closed)
	}
}

func TestMongoRunEmptyPartitionInventory(t *testing.T) {
	for _, empty := range []bool{true, false} {
		m, s, d := mongoRunFixture("overwrite")
		s.spec = &source.PartitionSpec{}
		if empty {
			s.rows["Orders"] = nil
		}
		r := m.run(t.Context())
		require.Equal(t, !empty, r.HasFailures())
		require.NotZero(t, s.wholeCounts)
		if !empty {
			require.Empty(t, d.created)
			require.Zero(t, d.renames)
			require.Equal(t, "old", d.collections["Orders"].id)
		}
	}
}

func TestMongoRunAppendChecks(t *testing.T) {
	t.Run("baseline drift between partitions", func(t *testing.T) {
		m, s, d := mongoRunFixture("append")
		s.spec = &source.PartitionSpec{Partitions: []source.Partition{{Name: "p1", Ordinal: 1}, {Name: "p2", Ordinal: 2}}}
		s.counts = map[string]int64{"p1": 1, "p2": 1}
		s.rows["p1"], s.rows["p2"] = [][]any{{1}}, [][]any{{2}}
		d.afterCount = func(name string) {
			if d.collections[name].count == 9 {
				d.collections[name].count++
			}
		}
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		require.Equal(t, []string{"p1"}, s.scanned)
		require.Equal(t, 1, d.inserts)
		require.Contains(t, r.MongoPreflight.Tables[0].Error, "p2")
	})
	t.Run("baseline drift before first insert", func(t *testing.T) {
		m, s, d := mongoRunFixture("append")
		d.afterCount = func(name string) { d.collections[name].count++; d.afterCount = nil }
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		require.Contains(t, r.MongoPreflight.Tables[0].Error, "基线")
		require.Empty(t, s.scanned)
		require.Zero(t, d.inserts)
	})
	t.Run("missing acknowledgement despite equal counts", func(t *testing.T) {
		m, s, d := mongoRunFixture("append")
		d.shortAck = true
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		tr := r.MongoPreflight.Tables[0]
		require.Equal(t, int64(8), tr.Baseline)
		require.Equal(t, int64(1), tr.Committed)
		require.Equal(t, int64(2), tr.Added)
		require.Equal(t, 1, tr.FailedBatch)
		require.Equal(t, 1, s.closed)
		require.Equal(t, []TableRowCount{{Table: "Orders", Src: 2, Dst: 2, Match: false}}, r.RowCounts)
	})
	t.Run("collection replaced between batches", func(t *testing.T) {
		m, _, d := mongoRunFixture("append")
		m.cfg.PageSize = 1
		d.afterInsert = func(name string) { d.collections[name] = &mongoRunCollection{"replacement", 9} }
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		require.Equal(t, 1, d.inserts)
		require.Equal(t, int64(9), d.collections["Orders"].count)
	})
}

func TestMongoRunSelectsOnlyEligibleTables(t *testing.T) {
	for _, mode := range []string{"all", "exclude", "include"} {
		t.Run(mode, func(t *testing.T) {
			m, s, d := mongoRunFixture("append")
			m.cfg.Mode = mode
			if mode != "all" {
				s.tables = append(s.tables, "Unselected")
			}
			if mode == "include" {
				m.cfg.Filter = "Orders"
			} else if mode == "exclude" {
				m.cfg.Filter = "Unselected"
			}
			r := m.run(t.Context())
			require.False(t, r.HasFailures())
			require.Len(t, r.MongoPreflight.Tables, 1)
			require.NotContains(t, d.inspected, "Unselected")
			require.NotContains(t, s.described, "Unselected")
			w := strings.Join(r.MongoPreflight.Tables[0].Warnings, "")
			if mode == "include" {
				require.Empty(t, d.indexed)
				require.NotContains(t, w, "文档校验")
				require.NotContains(t, w, "unique_email")
			} else {
				require.Equal(t, []string{"Orders"}, d.indexed)
				require.Contains(t, w, "文档校验")
				require.Contains(t, w, "unique_email")
			}
		})
	}
	t.Run("protect stops checking blocked tables and migrates remaining", func(t *testing.T) {
		m, s, d := mongoRunFixture("protect")
		m.cfg.Mode, m.cfg.Filter = "include", "Orders,New"
		s.tables = append(s.tables, "New")
		s.rows["New"] = [][]any{{5}}
		r := m.run(t.Context())
		require.True(t, r.HasFailures())
		require.Equal(t, 1, r.Tables.Success)
		require.Equal(t, 1, r.Tables.Failed)
		require.Equal(t, "blocked", r.MongoPreflight.Tables[0].Status)
		require.NotContains(t, s.described, "Orders")
		require.Equal(t, []string{"New"}, s.scanned)
		require.Equal(t, int64(8), d.collections["Orders"].count)
		require.Equal(t, int64(1), d.collections["New"].count)
	})
	t.Run("all blocked or no matching tables", func(t *testing.T) {
		for filter, reason := range map[string]string{"Orders": "全部", "Missing": "没有匹配"} {
			m, s, d := mongoRunFixture("protect")
			m.cfg.Mode, m.cfg.Filter = "include", filter
			r := m.run(t.Context())
			require.True(t, r.HasFailures())
			require.Contains(t, r.MongoPreflight.Error, reason)
			require.Empty(t, s.described)
			require.Empty(t, d.created)
			require.Zero(t, d.inserts)
		}
	})
}

func TestMongoRunAppendConstraints(t *testing.T) {
	for _, mode := range []string{"all", "exclude", "include"} {
		for _, kind := range []string{"required", "unique", "sparse", "partial", "nested", "empty"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				m, s, d := mongoRunFixture("append")
				m.cfg.Mode, m.cfg.Filter = mode, "Orders"
				if mode == "exclude" {
					m.cfg.Filter = "Unselected"
				}
				key := &d.indexes[0]
				key.Key[0].Key = "missing"
				switch kind {
				case "required":
					d.required = []string{"_id", "Id", "missing"}
				case "sparse":
					key.Sparse = true
				case "partial":
					key.Partial = bson.Raw{5, 0, 0, 0, 0}
				case "nested":
					key.Key[0].Key = "Id.nested"
				case "empty":
					s.rows["Orders"] = nil
				}
				r := m.run(t.Context())
				blocked := mode != "include" && (kind == "required" || kind == "unique")
				require.Equal(t, blocked, r.HasFailures())
				if blocked {
					require.Empty(t, s.scanned)
					require.Zero(t, d.inserts)
					require.Equal(t, "blocked", r.MongoPreflight.Tables[0].Status)
				}
				if mode == "include" || kind == "required" {
					require.Empty(t, d.indexed)
				}
			})
		}
	}
}

func TestMongoSourceContracts(t *testing.T) {
	for _, reader := range []source.Reader{&source.MySQLReader{}, &source.SQLServerMySQLReader{},
		&source.OracleReader{}, &source.DaMengReader{}, &source.OscarReader{}, &source.PostgresReader{}} {
		require.Implements(t, (*mongoSource)(nil), reader)
	}
}
