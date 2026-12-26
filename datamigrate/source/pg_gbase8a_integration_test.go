package source

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Set DBGOLD_PG_GBASE8A_DSN to a disposable PostgreSQL database. The test
// owns only the two unique schemas it creates and needs no target connection.
func TestPGGBase8aSourceIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PG_GBASE8A_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_PG_GBASE8A_DSN for a disposable PostgreSQL source")
	}
	ctx := t.Context()
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	schema := fmt.Sprintf("pg8a_%d", time.Now().UnixNano())
	q, other := QuotePGIdent(schema), QuotePGIdent(schema+"_other")
	exec := func(statement string) { t.Helper(); _, err := db.ExecContext(ctx, statement); require.NoError(t, err) }
	exec("CREATE SCHEMA " + q)
	defer func() { _, err := db.Exec("DROP SCHEMA " + q + " CASCADE"); require.NoError(t, err) }()
	exec("CREATE SCHEMA " + other)
	defer func() { _, err := db.Exec("DROP SCHEMA " + other + " CASCADE"); require.NoError(t, err) }()
	exec(`CREATE TABLE ` + q + `.parent (k int PRIMARY KEY);
CREATE TABLE ` + q + `.items (
	id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, owner_id int REFERENCES ` + q + `.parent,
	label varchar(100) DEFAULT 'a''b', amount numeric(30,0), rate numeric DEFAULT 0.001234567890,
	flag boolean DEFAULT true, token uuid, j json, jb jsonb, raw bytea, instant timestamptz, local_value timestamp, mask bit(5),
	CHECK (owner_id>0)
);
COMMENT ON TABLE ` + q + `.items IS '测试表';
COMMENT ON COLUMN ` + q + `.items.label IS '名称';
CREATE INDEX idx_label ON ` + q + `.items(label);
CREATE INDEX idx_filtered ON ` + q + `.items(label) WHERE label IS NOT NULL;
INSERT INTO ` + q + `.parent VALUES(3);
INSERT INTO ` + q + `.items(owner_id,amount,rate,token,j,jb,raw,instant,local_value,mask) VALUES
(3,123456789012345678901234567890,0.000012345,'12345678-1234-5678-90ab-123456789abc','{ "n": 1 }','{"n":1}',decode('00ff01','hex'),'2025-07-01 01:02:03.123456+08','2025-07-01 01:02:03.123456',B'00101'),
(3,0,1.00,NULL,NULL,NULL,decode('','hex'),NULL,NULL,NULL),
(3,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL);
CREATE TABLE ` + q + `.serials (id serial PRIMARY KEY, n bigint);
INSERT INTO ` + q + `.serials(n) VALUES (9223372036854775807);
CREATE TABLE ` + q + `.root(k int NOT NULL, v text) PARTITION BY RANGE(k);
CREATE TABLE ` + other + `.high (v text,k int NOT NULL);
ALTER TABLE ` + q + `.root ATTACH PARTITION ` + other + `.high FOR VALUES FROM (0) TO (MAXVALUE);
CREATE TABLE ` + q + `.low PARTITION OF ` + q + `.root FOR VALUES FROM (MINVALUE) TO (0);
INSERT INTO ` + q + `.root VALUES (-2,'low'), (2,'high');
CREATE TABLE ` + q + `.unsupported(a integer[]);
CREATE TABLE ` + q + `.secured(a int);
ALTER TABLE ` + q + `.secured ENABLE ROW LEVEL SECURITY;
CREATE TABLE ` + q + `.unbounded(k numeric NOT NULL) PARTITION BY LIST(k);
CREATE TABLE ` + q + `.unbounded_one PARTITION OF ` + q + `.unbounded FOR VALUES IN (1);
CREATE TABLE ` + q + `.bounded(k numeric(8,0) NOT NULL) PARTITION BY RANGE(k);
CREATE TABLE ` + q + `.bounded_lo PARTITION OF ` + q + `.bounded FOR VALUES FROM (MINVALUE) TO (-5);
CREATE TABLE ` + q + `.bounded_hi PARTITION OF ` + q + `.bounded FOR VALUES FROM (-5) TO (MAXVALUE);
CREATE TABLE ` + q + `.shared (id serial PRIMARY KEY);
CREATE VIEW ` + other + `.also_uses_seq AS SELECT nextval('` + schema + `.shared_id_seq'::regclass);`)
	reader, err := NewPostgresForGBase8aContext(ctx, dsn, schema, ConnPoolConfig{})
	require.NoError(t, err)
	defer reader.Close()
	r := NewPGGBase8aReader(reader, false)
	_, err = r.CheckGBase8aSource(ctx)
	require.NoError(t, err)
	tables, err := r.ListTablesByName(ctx, []string{"items", "root", "low", "high"})
	require.NoError(t, err)
	require.Equal(t, []string{"items", "root"}, tables)
	ddl, err := r.GetTableSourceDDL(ctx, "items")
	require.NoError(t, err)
	for _, want := range []string{"GENERATED ALWAYS AS IDENTITY", "PRIMARY KEY (id)", "FOREIGN KEY (owner_id)", "CHECK ((owner_id > 0))", "CREATE INDEX idx_label", "numeric(30,0)"} {
		require.Contains(t, ddl, want)
	}
	info, err := r.GBase8aTable(ctx, "items")
	require.NoError(t, err)
	require.Equal(t, "测试表", info.Comment)
	require.Equal(t, "名称", info.Columns[2].Comment)
	require.Equal(t, "a'b", *info.Columns[2].Default)
	require.Equal(t, int64(11), info.Columns[4].Scale)
	require.Equal(t, "1", *info.Columns[5].Default)
	require.Equal(t, "auto_increment", info.Columns[0].Extra)
	require.Contains(t, strings.Join(r.GBase8aWarnings("items"), " "), "GENERATED ALWAYS")
	pk, err := r.GetPrimaryKey(ctx, "items")
	require.NoError(t, err)
	require.Equal(t, []string{"id"}, pk)
	indexes, err := r.PartitionIndexes(ctx, "items")
	require.NoError(t, err)
	require.Len(t, indexes, 3)
	for _, idx := range indexes {
		if idx.IndexName == "idx_filtered" {
			require.NotEmpty(t, idx.Unsupported)
		}
	}
	keys, err := r.GBase8aForeignKeys(ctx, "items")
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, "parent", keys[0].RefTable)
	checks, err := r.PartitionHasChecks(ctx, "items")
	require.NoError(t, err)
	require.True(t, checks)
	lo, hi, next, err := r.GBase8aAutoValues(ctx, "items", "id", ddl)
	require.NoError(t, err)
	require.Equal(t, []string{"1", "3", "4"}, []string{lo, hi, next})
	_, _, next, err = r.GBase8aAutoValues(ctx, "serials", "id", "")
	require.NoError(t, err)
	require.Equal(t, "2", next)
	maxRow, err := r.GBase8aAutoRow(ctx, "serials", "id", "1", []ColumnInfo{{Name: "n"}})
	require.NoError(t, err)
	require.Equal(t, []any{"9223372036854775807"}, maxRow)
	_, _, _, err = r.GBase8aAutoValues(ctx, "shared", "id", "")
	require.ErrorContains(t, err, "共享")
	rows := map[string][]any{}
	err = r.StreamGBase8aRows(ctx, "items", "", info.Columns, 2, func(batch [][]any) error {
		for _, row := range batch {
			rows[row[0].(string)] = row
		}
		return nil
	})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, []any{"3", "a'b", "123456789012345678901234567890", "0.000012345", int64(1), "12345678-1234-5678-90ab-123456789abc", `{ "n": 1 }`, `{"n": 1}`, []byte{0, 255, 1}}, rows["1"][1:10])
	require.Equal(t, "2025-06-30 17:02:03.123456", rows["1"][10].(time.Time).Format("2006-01-02 15:04:05.999999"))
	require.Equal(t, "2025-07-01 01:02:03.123456", rows["1"][11].(time.Time).Format("2006-01-02 15:04:05.999999"))
	require.Equal(t, "00101", rows["1"][12])
	require.Equal(t, []byte{}, rows["2"][9])
	require.Nil(t, rows["3"][9])
	parts, err := r.GBase8aTable(ctx, "root")
	require.NoError(t, err)
	require.Empty(t, parts.Partition.Unsupported)
	require.Equal(t, "high", parts.Partition.Partitions[0].Name)
	counts, err := r.GBase8aLeafCounts(ctx, "root", parts.Partition)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{schema + ".low": 1, schema + "_other.high": 1}, counts)
	for leaf, k := range map[string]string{"high": "2", "low": "-2"} {
		var got [][]any
		err := r.StreamGBase8aRows(ctx, "root", leaf, parts.Columns, 1, func(batch [][]any) error { got = append(got, batch...); return nil })
		require.NoError(t, err)
		require.Equal(t, [][]any{{k, leaf}}, got)
	}
	_, err = r.GBase8aTable(ctx, "unsupported")
	require.ErrorContains(t, err, "integer[]")
	_, err = r.GBase8aTable(ctx, "secured")
	require.ErrorContains(t, err, "行级安全")
	bounded, err := r.GBase8aTable(ctx, "bounded")
	require.NoError(t, err)
	require.Equal(t, PartitionValue{Kind: "number", Text: "-5"}, bounded.Partition.Partitions[0].Upper[0])
	recheck, err := r.PartitionMetadata(ctx, "bounded")
	require.NoError(t, err)
	require.Equal(t, bounded.Partition, ClonePartitionSpec(recheck))
	exec("ALTER TABLE " + q + ".bounded_hi ENABLE ROW LEVEL SECURITY")
	recheck, err = r.PartitionMetadata(ctx, "bounded")
	require.NoError(t, err)
	require.Contains(t, recheck.Unsupported, "行级安全")
	for _, dataOnly := range []bool{false, true} {
		reader8a := NewPGGBase8aReader(reader, dataOnly)
		bad, err := reader8a.GBase8aTable(ctx, "unbounded")
		require.NoError(t, err)
		require.Contains(t, bad.Partition.Unsupported, "无界 NUMERIC")
	}
}
