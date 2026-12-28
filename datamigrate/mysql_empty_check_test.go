package datamigrate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type emptyCheckReader struct {
	*partitionFlowReader
	read    []string
	scans   [][]string
	found   string
	scanErr error
}

func (r *emptyCheckReader) GetTableDDLInfo(ctx context.Context, table string) (*source.TableDDLInfo, error) {
	r.read = append(r.read, table)
	return r.partitionFlowReader.GetTableDDLInfo(ctx, table)
}

func (r *emptyCheckReader) FirstMySQLEmptyColumn(_ context.Context, table string, cols []string) (string, error) {
	r.scans = append(r.scans, append([]string{table}, cols...))
	return r.found, r.scanErr
}

type emptyCheckOracle struct{ *mockWriter }

func (*emptyCheckOracle) DBType() string           { return "oracle" }
func (*emptyCheckOracle) Dialect() dialect.Dialect { return dialect.NewOracle() }

func emptyCheckFixture(t *testing.T) (*Migrator, *emptyCheckReader) {
	t.Helper()
	m, r, _ := newPartitionFlow(t, "risk", "normal", "unselected")
	reader := &emptyCheckReader{partitionFlowReader: r}
	m.reader = reader
	m.writer = &emptyCheckOracle{&mockWriter{}}
	m.cfg.Mode, m.cfg.Filter, m.cfg.TargetDBType = "include", "risk,normal", "oracle"
	r.ddl["risk"].Columns = []source.ColumnInfo{
		{Name: "a", DataType: "char", FormattedType: "CHAR(0)", IsNullable: true},
		{Name: "b", DataType: "varchar", FormattedType: "varchar(0)", IsNullable: true},
		{Name: "c", DataType: "char", FormattedType: "char(1)", Length: 1},
		{Name: "d", DataType: "varchar"},
	}
	return m, reader
}

func TestMySQLEmptyPreflightContent(t *testing.T) {
	for _, tc := range []struct {
		name, content, found string
		hasDefault, scan     bool
		blocked              string
	}{
		{"schema_default", "schema_only", "", true, false, "DEFAULT ''"},
		{"schema_ignore_rows", "schema_only", "a", false, false, ""},
		{"both_default_first", "both", "a", true, false, "DEFAULT ''"},
		{"both_value", "both", "b", false, true, "列 b 含空串"},
		{"both_all_null", "both", "", false, true, ""},
		{"data_ignore_default", "data_only", "", true, true, ""},
		{"data_value", "data_only", "a", true, true, "列 a 含空串"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, r := emptyCheckFixture(t)
			m.cfg.Content = tc.content
			r.found = tc.found
			if tc.hasDefault {
				empty := ""
				r.ddl["risk"].Columns[1].Default = &empty
			}
			p := m.PreflightPartitions(t.Context())
			require.True(t, p.CanStart)
			require.Equal(t, tc.blocked == "", p.Ready)
			require.Equal(t, []string{"risk", "normal"}, r.read)
			require.NotContains(t, r.metadataCalls, "unselected")
			if tc.scan {
				require.Equal(t, [][]string{{"risk", "a", "b"}}, r.scans)
			} else {
				require.Empty(t, r.scans)
			}
			if tc.blocked != "" {
				require.Len(t, p.Issues, 1)
				require.Equal(t, "risk", p.Issues[0].Object.Name)
				require.Contains(t, p.Issues[0].Reason, tc.blocked)
				require.Contains(t, p.Issues[0].Reason, "Oracle")
				require.Contains(t, p.Issues[0].Reason, "NULL")
			}
		})
	}
}

func TestMySQLEmptyPreflightScopeAndFreshRun(t *testing.T) {
	m, r := emptyCheckFixture(t)
	m.cfg.Filter = "risk"
	require.True(t, m.PreflightPartitions(t.Context()).Ready)
	r.found = "a"
	report := m.Run(t.Context())
	require.Len(t, r.scans, 2)
	require.Equal(t, []string{"risk", "risk"}, r.read)
	require.Equal(t, 1, report.Tables.Failed)
	require.Equal(t, "preflight", report.Tables.Items[0].Stage)
	require.Contains(t, report.Tables.Items[0].Error, "表 risk 列 a")
	logs := strings.Join(drainLogs(m.job), "\n")
	require.Contains(t, logs, "表 risk 列 a")
	require.Contains(t, logs, "没有可执行的表")
}

func TestMySQLEmptyPreflightStopsAfterFailure(t *testing.T) {
	m, r := emptyCheckFixture(t)
	r.scanErr = errors.New("read denied")
	p := m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart)
	require.False(t, p.Ready)
	require.Contains(t, p.Issues[0].Reason, "read denied")
	r.scans, r.read = nil, nil
	r.metadataErrors["risk"] = errors.New("unavailable")
	p = m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart)
	require.Equal(t, []string{"normal"}, r.read)
	require.Empty(t, r.scans)
}

func TestMySQLEmptyPreflightNoValueScans(t *testing.T) {
	for _, mode := range []string{"assessment", "view", "object"} {
		t.Run(mode, func(t *testing.T) {
			m, r := emptyCheckFixture(t)
			switch mode {
			case "assessment":
				m.assessment = &assessmentBuilder{scanSpecialValues: false}
			case "view":
				m.cfg.ViewNames = []string{"explicit"}
			case "object":
				m.cfg.Objects = []string{"indexes"}
			}
			m.PreflightPartitions(t.Context())
			require.Empty(t, r.scans)
		})
	}
}

func TestMySQLEmptyPreflightPreservesSQLServerNameScope(t *testing.T) {
	m, r, _ := newPartitionFlow(t, "Orders", "ORDERS", "Other")
	reader := &emptyCheckReader{partitionFlowReader: r, found: "flag"}
	empty := ""
	r.ddl["Orders"].Columns = append(r.ddl["Orders"].Columns, source.ColumnInfo{Name: "flag", DataType: "char", FormattedType: "char(0)", Default: &empty})
	_, w, _ := sqlServerFixture()
	w.nameCheck = func(names []string) error {
		if slices.Contains(names, "Orders") && slices.Contains(names, "ORDERS") {
			return &target.SQLServerNameError{Names: []string{"Orders", "ORDERS"}}
		}
		return nil
	}
	m.reader, m.writer = reader, w
	m.cfg.TargetDBType, m.cfg.TargetSchema, m.cfg.Content = "sqlserver", "dbo", "schema_only"
	p := m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart)
	require.Len(t, p.Issues, 2)
	require.Equal(t, []string{"Other"}, reader.read)
	require.Empty(t, reader.scans)
	report := m.Run(t.Context())
	require.Equal(t, 2, report.Tables.Failed)
	require.Equal(t, 1, report.Tables.Success)
	require.Len(t, w.createAttempts, 1)
	require.Contains(t, w.createAttempts[0], "[Other]")
}

type emptyCheckPG struct {
	*partitionFlowWriter
	product string
}

func (w *emptyCheckPG) DBType() string           { return w.product }
func (w *emptyCheckPG) Dialect() dialect.Dialect { return dialect.NewPostgres(w.product) }

// If the target cannot verify an empty default, only the affected table
// should enter the snapshot failure report.
func TestMySQLEmptyPreflightPGSnapshot(t *testing.T) {
	for _, product := range source.PGFamilyProducts() {
		t.Run(product, func(t *testing.T) {
			m, r, w := newPartitionFlow(t, "risk", "healthy")
			m.writer = &emptyCheckPG{w, product}
			m.cfg.TargetDBType, m.cfg.MigrationPurpose = product, "cdc"
			empty := ""
			r.ddl["risk"].Columns = append(r.ddl["risk"].Columns, source.ColumnInfo{
				Name: "flag", DataType: "char", FormattedType: "char(0)", Default: &empty,
			})
			report := m.Run(t.Context())
			require.Equal(t, 1, report.Tables.Failed)
			require.Equal(t, 1, report.Data.Success)
			require.Contains(t, report.Tables.Items[0].Error, "表 risk 列 flag 无法保留 DEFAULT ''")
			require.Len(t, w.created, 1)
			require.NotContains(t, w.created[0], "risk")
		})
	}
}
