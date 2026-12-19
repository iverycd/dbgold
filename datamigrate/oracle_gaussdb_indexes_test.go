package datamigrate

import (
	"context"
	"errors"
	"slices"
	"testing"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type gaussDBIndexReader struct {
	*partitionFlowReader
	product          string
	queries          [][]string
	partitionQueries []string
	unscoped         int
	failReads        int
	cancel           context.CancelFunc
}

func (r *gaussDBIndexReader) DBType() string { return r.product }

func (r *gaussDBIndexReader) GetIndexes(ctx context.Context) ([]source.IndexInfo, error) {
	r.unscoped++
	return r.partitionFlowReader.GetIndexes(ctx)
}

func (r *gaussDBIndexReader) PartitionIndexes(_ context.Context, table string) ([]source.IndexInfo, error) {
	r.partitionQueries = append(r.partitionQueries, table)
	return nil, nil
}

func (r *gaussDBIndexReader) GetIndexesForTables(_ context.Context, tables []string) ([]source.IndexInfo, error) {
	r.queries = append(r.queries, slices.Clone(tables))
	if r.cancel != nil {
		r.cancel()
	}
	if len(r.queries) <= r.failReads {
		return []source.IndexInfo{{TableName: "Orders", IndexName: "Partial", Columns: []string{"Id"}}}, errors.New("index catalog denied")
	}
	var result []source.IndexInfo
	for _, idx := range r.indexes {
		if slices.Contains(tables, idx.TableName) {
			result = append(result, idx)
		}
	}
	return result, nil
}

func newGaussDBIndexRun(t *testing.T, product string) (*Migrator, *gaussDBIndexReader, *indexReportWriter) {
	t.Helper()
	m, reader, inspector := newPartitionFlow(t, "Accounts", "Orders")
	r := &gaussDBIndexReader{partitionFlowReader: reader, product: product}
	t.Cleanup(func() {
		if m.writer.DBType() == "gaussdb" {
			require.Zero(t, r.unscoped, "unexpected schema-wide index lookup")
		}
	})
	r.rows = nil
	idType, codeType := "NUMBER", "VARCHAR2"
	if product == "sqlserver" {
		idType, codeType = "bigint", "varchar"
	}
	for _, table := range r.tables {
		r.ddl[table].Columns = []source.ColumnInfo{{Name: "Id", DataType: idType}, {Name: "Code", DataType: codeType, Length: 20}}
	}
	r.indexes = []source.IndexInfo{
		{TableName: "Accounts", IndexName: "UQ_Account", Columns: []string{"Code", "Id"}, IsUnique: true},
		{TableName: "Orders", IndexName: "IX_Order", Columns: []string{"Code"}},
	}
	inspector.profile = partition.Profile{
		Product: "gaussdb", Version: "test", Schema: "Dst",
		Features: map[string]bool{"inline_gauss": true, partition.FeatureRange: true},
	}
	w := &indexReportWriter{}
	m.reader = r
	m.writer = &struct {
		*indexReportWriter
		target.PartitionInspector
	}{w, inspector}
	m.cfg.Content, m.cfg.TargetDBType = "schema_only", "gaussdb"
	m.cfg.LowerCaseNames, m.cfg.CaptureRepair = true, true
	return m, r, w
}

func TestOracleGaussDBIndexesReusePreparedDefinitions(t *testing.T) {
	testGaussDBIndexesReusePreparedDefinitions(t, "oracle")
}

func testGaussDBIndexesReusePreparedDefinitions(t *testing.T, product string) {
	m, r, w := newGaussDBIndexRun(t, product)
	r.fks = []source.FKInfo{{
		TableName: "Orders", ConstraintName: "FK_Account", Columns: []string{"Code", "Id"},
		RefTable: "Accounts", RefColumns: []string{"Code", "Id"}, OnDelete: "NO ACTION", OnUpdate: "NO ACTION",
	}}
	var initial RepairManifest
	m.cfg.RepairSink = func(manifest RepairManifest) error {
		if initial.Objects == nil {
			initial = manifest
			// Change the source catalog after preparation, before post-DDL.
			r.indexes[0].IndexName = "Changed"
			r.indexes = r.indexes[:1]
		}
		return nil
	}
	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "tables=%+v indexes=%+v constraints=%+v", report.Tables, report.Indexes, report.Constraints)
	require.Equal(t, [][]string{{"Accounts", "Orders"}}, r.queries)
	require.Equal(t, 2, report.Indexes.Success)
	require.Equal(t, []source.IndexInfo{
		{TableName: "accounts", IndexName: "uq_account", Columns: []string{"code", "id"}, IsUnique: true},
		{TableName: "orders", IndexName: "ix_order", Columns: []string{"code"}},
	}, w.indexes)
	require.Equal(t, []string{"Code", "Id"}, r.indexes[0].Columns)
	ddl := map[string]string{}
	var dependencies []string
	for _, obj := range initial.Objects {
		switch obj.Kind {
		case "index":
			ddl[obj.SourceName] = obj.DDL
		case "foreign_key":
			dependencies = obj.Dependencies
		}
	}
	require.Contains(t, ddl["UQ_Account"], `CREATE UNIQUE INDEX IF NOT EXISTS "uq_account" ON "Dst"."accounts" ("code", "id")`)
	require.Contains(t, ddl["IX_Order"], `CREATE INDEX IF NOT EXISTS "ix_order" ON "Dst"."orders" ("code")`)
	require.Contains(t, dependencies, repairID("index", "accounts", "uq_account"))
}

func TestOracleGaussDBIndexesPartitionScopeAndPreflightLifetime(t *testing.T) {
	testGaussDBIndexesPartitionScopeAndPreflightLifetime(t, "oracle")
}

func testGaussDBIndexesPartitionScopeAndPreflightLifetime(t *testing.T, product string) {
	m, r, w := newGaussDBIndexRun(t, product)
	m.cfg.LowerCaseNames = false
	r.specs["Accounts"] = partitionFlowSpec()
	r.specs["Accounts"].Method = "RANGE"
	preflight := m.PreflightPartitions(t.Context())
	require.True(t, preflight.Ready, "%+v", preflight.Issues)
	require.Equal(t, [][]string{{"Accounts"}}, r.queries)
	require.Nil(t, m.sourceDDLCache.indexes)

	r.indexes[0].IndexName = "UQ_Current"
	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "tables=%+v indexes=%+v", report.Tables, report.Indexes)
	require.Equal(t, [][]string{{"Accounts"}, {"Accounts"}, {"Orders"}}, r.queries)
	require.Equal(t, []string{"Accounts", "Accounts"}, r.partitionQueries)
	require.Equal(t, r.indexes, w.indexes)
}

func TestOracleGaussDBIndexesKeepKnownPartitionDependency(t *testing.T) {
	testGaussDBIndexesKeepKnownPartitionDependency(t, "oracle")
}

func testGaussDBIndexesKeepKnownPartitionDependency(t *testing.T, product string) {
	m, r, w := newGaussDBIndexRun(t, product)
	m.cfg.LowerCaseNames = false
	r.specs["Accounts"] = partitionFlowSpec()
	r.specs["Accounts"].Method = "RANGE"
	// The unique key does not cover the partition key Id. This is only
	// discovered after loading the indexes of Accounts.
	r.indexes[0].Columns = []string{"Code"}
	report := m.Run(t.Context())
	require.Equal(t, 1, report.Tables.Failed)
	require.Equal(t, [][]string{{"Accounts"}, {"Orders"}}, r.queries)
	require.Equal(t, r.indexes[1:], w.indexes)
	require.Equal(t, 1, report.Indexes.Success)
	require.Len(t, report.Indexes.Items, 1)
	require.Equal(t, "dependency", report.Indexes.Items[0].Stage)
	require.Equal(t, "UQ_Account", report.Indexes.Items[0].Name)
}

func TestOracleGaussDBIndexesScope(t *testing.T) {
	testGaussDBIndexesScope(t, "oracle")
}

func testGaussDBIndexesScope(t *testing.T, product string) {
	for _, mode := range []string{"include", "exclude", "indexes", "no repair", "empty indexes", "both", "data only", "primary keys only", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			m, r, w := newGaussDBIndexRun(t, product)
			m.cfg.Mode, m.cfg.Filter = "include", "Orders"
			switch mode {
			case "exclude":
				m.cfg.Mode, m.cfg.Filter = "exclude", "Accounts"
			case "indexes":
				m.cfg.Mode, m.cfg.Filter = "all", ""
				m.cfg.Objects, m.cfg.TableNames = []string{"indexes"}, []string{"Orders"}
			case "no repair":
				m.cfg.CaptureRepair = false
			case "empty indexes":
				r.indexes = nil
			case "both":
				m.cfg.Content = "both"
			case "data only":
				m.cfg.Content = "data_only"
			case "primary keys only":
				m.cfg.Objects = []string{"primary_keys"}
			case "blocked":
				m.cfg.Mode, m.cfg.Filter = "all", ""
				r.metadataErrors["Accounts"] = errors.New("cannot inspect partition metadata")
			}
			report := m.Run(t.Context())
			require.Equal(t, mode == "blocked", report.HasFailures(), "tables=%+v indexes=%+v", report.Tables, report.Indexes)
			if mode == "data only" || mode == "primary keys only" {
				require.Empty(t, r.queries)
				require.Empty(t, w.indexes)
				return
			}
			require.Equal(t, [][]string{{"Orders"}}, r.queries)
			if mode == "empty indexes" {
				require.Zero(t, report.Indexes.Total)
				require.Empty(t, w.indexes)
				return
			}
			require.Len(t, w.indexes, 1)
			require.Equal(t, "ix_order", w.indexes[0].IndexName)
			require.Equal(t, 1, report.Indexes.Success)
		})
	}
}

func TestOracleGaussDBIndexesRetryFailedRead(t *testing.T) {
	testGaussDBIndexesRetryFailedRead(t, "oracle")
}

func testGaussDBIndexesRetryFailedRead(t *testing.T, product string) {
	for name, failures := range map[string]int{"retry succeeds": 1, "retry fails": 2} {
		t.Run(name, func(t *testing.T) {
			m, r, w := newGaussDBIndexRun(t, product)
			m.cfg.Mode, m.cfg.Filter = "include", "Orders"
			r.failReads = failures
			report := m.Run(t.Context())
			require.Equal(t, [][]string{{"Orders"}, {"Orders"}}, r.queries)
			if failures == 1 {
				require.False(t, report.HasFailures())
				require.Len(t, w.indexes, 1)
				require.Equal(t, "ix_order", w.indexes[0].IndexName)
				return
			}
			require.Empty(t, w.indexes)
			require.True(t, report.Indexes.TotalUnknown)
			require.Len(t, report.Indexes.Items, 1)
			require.Equal(t, "metadata", report.Indexes.Items[0].Stage)
			require.Contains(t, report.Indexes.Items[0].Error, "index catalog denied")
		})
	}
}

func TestOracleGaussDBIndexesRefreshBetweenRuns(t *testing.T) {
	testGaussDBIndexesRefreshBetweenRuns(t, "oracle")
}

func testGaussDBIndexesRefreshBetweenRuns(t *testing.T, product string) {
	m, r, w := newGaussDBIndexRun(t, product)
	m.cfg.Mode, m.cfg.Filter = "include", "Orders"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.cancel = cancel
	m.Run(ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Nil(t, m.sourceDDLCache.indexes)
	require.Empty(t, w.created)
	require.Empty(t, w.indexes)

	r.cancel = nil
	for _, name := range []string{"first", "next"} {
		r.indexes[1].IndexName = name
		report := m.Run(t.Context())
		require.False(t, report.HasFailures())
		require.Nil(t, m.sourceDDLCache.indexes)
		require.Len(t, w.indexes, 1)
		require.Equal(t, name, w.indexes[0].IndexName)
		w.indexes = nil
	}
	require.Len(t, r.queries, 3)
}

func TestOracleGaussDBIndexesReportFailedTableDependency(t *testing.T) {
	testGaussDBIndexesReportFailedTableDependency(t, "oracle")
}

func testGaussDBIndexesReportFailedTableDependency(t *testing.T, product string) {
	m, r, w := newGaussDBIndexRun(t, product)
	m.cfg.Mode, m.cfg.Filter = "include", "Orders"
	w.createTableFail = true
	report := m.Run(t.Context())
	require.Equal(t, 1, report.Tables.Failed)
	require.Equal(t, [][]string{{"Orders"}}, r.queries)
	require.Empty(t, w.indexes)
	require.Len(t, report.Indexes.Items, 1)
	require.Equal(t, "dependency", report.Indexes.Items[0].Stage)
	require.Equal(t, "IX_Order", report.Indexes.Items[0].Name)
}
