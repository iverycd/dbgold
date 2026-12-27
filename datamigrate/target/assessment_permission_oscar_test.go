package target

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOscarAssessmentTableExists(t *testing.T) {
	w, bridge := newOscarPartitionFixture()
	w.schema = "Mi'X"
	const query = `SELECT c.RELKIND FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 WHERE n.NSPNAME='Mi''X' AND c.RELNAME='A''B'`
	for _, tc := range []struct {
		rows            [][]any
		exists, unknown bool
	}{
		{nil, false, false},
		{[][]any{{"r"}}, true, false},
		{[][]any{{"f"}}, true, false},
		{[][]any{{"v"}}, false, true},
		{[][]any{{"r"}, {"f"}}, false, true},
	} {
		bridge.results[query] = tc.rows
		got, err := AssessmentTableExists(t.Context(), w, "A'B")
		require.Equal(t, tc.unknown, err != nil)
		require.Equal(t, tc.exists, got)
	}
	bridge.closeError = errors.New("private")
	_, err := AssessmentTableExists(t.Context(), w, "A'B")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	require.Equal(t, len(bridge.queries), bridge.closes)
}

func TestOscarAssessmentSchemaProbe(t *testing.T) {
	const query = `SELECT INFO_SCHEM.HAS_SCHEMA_PRIVILEGE(n.OID,'CREATE')
 FROM INFO_SCHEM.V_SYS_NAMESPACE n WHERE n.NSPNAME='Mi''X'`
	for _, tc := range []struct {
		answer any
		want   string
	}{
		{true, "passed"}, {false, "blocked"}, {nil, "unchecked"}, {"unknown", "unchecked"},
	} {
		w, bridge := newOscarPartitionFixture()
		bridge.results[oscarPermissionFunctions] = [][]any{{"HAS_SCHEMA_PRIVILEGE"}}
		bridge.results[query] = [][]any{{tc.answer}}
		p := NewAssessmentPermissions(w, "Mi'X")
		require.Equal(t, tc.want, p.CanCreate(t.Context()).Status)
		require.Equal(t, "unchecked", p.CanWrite(t.Context(), AssessmentWrite{Table: "ORDERS", NewTable: true}).Status)
		require.Equal(t, []string{oscarPermissionFunctions, query}, bridge.queries)
		require.Equal(t, 2, bridge.closes)
	}
}

func TestOscarAssessmentColumnGrants(t *testing.T) {
	w, bridge := newOscarPartitionFixture()
	bridge.results[oscarPermissionFunctions] = nil
	p := NewAssessmentPermissions(w, "MiX")
	require.Equal(t, "unchecked", p.CanCreate(t.Context()).Status)
	const query = `SELECT DISTINCT COLUMN_NAME FROM V_SYS_COLUMN_PRIVILEGES
 WHERE TABLE_SCHEM='MiX' AND TABLE_NAME='A''B' AND GRANTEE=CURRENT_USER AND PRIVILEGE='INSERT'`
	op := AssessmentWrite{Table: "A'B", Columns: []string{"ID", "NAME"}}
	bridge.results[query] = [][]any{{"ID"}, {"Name"}}
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), op).Status)
	bridge.results[query] = [][]any{{"ID"}, {"NAME"}}
	require.Equal(t, "passed", p.CanWrite(t.Context(), op).Status)
	bridge.closeError = errors.New("private")
	result := p.CanWrite(t.Context(), op)
	require.Equal(t, "unchecked", result.Status)
	require.NotContains(t, result.Reason, "private")
	require.Equal(t, []string{oscarPermissionFunctions, query, query, query}, bridge.queries)
	require.Equal(t, len(bridge.queries), bridge.closes)
}

func TestOscarAssessmentTablePermission(t *testing.T) {
	w, bridge := newOscarPartitionFixture()
	bridge.results[oscarPermissionFunctions] = [][]any{{"HAS_TABLE_PRIVILEGE"}}
	const query = `SELECT INFO_SCHEM.HAS_TABLE_PRIVILEGE(c.OID,'INSERT')
 FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 WHERE c.RELKIND IN ('r','f') AND n.NSPNAME='MiX' AND c.RELNAME='ORDERS'`
	bridge.results[query] = [][]any{{true}}
	p := NewAssessmentPermissions(w, "MiX")
	op := AssessmentWrite{Table: "ORDERS"}
	require.Equal(t, "passed", p.CanWrite(t.Context(), op).Status)
	bridge.results[query] = [][]any{{false}}
	require.Equal(t, "unchecked", p.CanWrite(t.Context(), op).Status)
	require.Equal(t, []string{oscarPermissionFunctions, query, query}, bridge.queries)
}

func TestOscarAssessmentEffectiveColumns(t *testing.T) {
	const table = `SELECT INFO_SCHEM.HAS_TABLE_PRIVILEGE(c.OID,'INSERT')
 FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 WHERE c.RELKIND IN ('r','f') AND n.NSPNAME='MiX' AND c.RELNAME='ORDERS'`
	const columns = `SELECT v.COLUMN_NAME,INFO_SCHEM.HAS_COLUMN_PRIVILEGE(c.OID,v.COLUMN_NAME,'INSERT')
 FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE
 JOIN INFO_SCHEM.V_SYS_COLUMNS v ON v.TABLE_SCHEM=n.NSPNAME AND v.TABLE_NAME=c.RELNAME
 WHERE c.RELKIND IN ('r','f') AND n.NSPNAME='MiX' AND c.RELNAME='ORDERS' AND v.ORDINAL_POSITION>0`
	const grants = `SELECT DISTINCT COLUMN_NAME FROM V_SYS_COLUMN_PRIVILEGES
 WHERE TABLE_SCHEM='MiX' AND TABLE_NAME='ORDERS' AND GRANTEE=CURRENT_USER AND PRIVILEGE='INSERT'`
	w, bridge := newOscarPartitionFixture()
	bridge.results[oscarPermissionFunctions] = [][]any{{"HAS_TABLE_PRIVILEGE"}, {"HAS_COLUMN_PRIVILEGE"}}
	bridge.results[grants] = [][]any{{"ID"}}
	p := NewAssessmentPermissions(w, "MiX")
	op := AssessmentWrite{Table: "ORDERS", Columns: []string{"ID", "NAME"}}
	for _, tc := range []struct {
		table any
		rows  [][]any
		want  string
	}{
		{false, [][]any{{"ID", true}, {"NAME", true}, {"UNUSED", false}}, "passed"},
		{false, [][]any{{"ID", true}, {"NAME", false}}, "blocked"},
		{false, [][]any{{"ID", true}, {"NAME", nil}}, "unchecked"},
		{nil, [][]any{{"ID", true}, {"NAME", false}}, "unchecked"},
		{false, [][]any{{"ID", false}}, "unchecked"},
	} {
		bridge.results[table] = [][]any{{tc.table}}
		bridge.results[columns] = tc.rows
		require.Equal(t, tc.want, p.CanWrite(t.Context(), op).Status)
	}
	require.Equal(t, len(bridge.queries), bridge.closes)
	before := len(bridge.queries)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, "unchecked", p.CanWrite(ctx, op).Status)
	require.Len(t, bridge.queries, before)
}
