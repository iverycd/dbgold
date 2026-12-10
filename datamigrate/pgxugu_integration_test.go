package datamigrate

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Run only against designated integration databases. The PG schema and all
// object names in the supplied XuGu schema are unique to this invocation.
func TestPGXuguIntegration(t *testing.T) {
	srcDSN, dstDSN, schema := os.Getenv("PGXUGU_TEST_SOURCE_DSN"), os.Getenv("PGXUGU_TEST_TARGET_DSN"), os.Getenv("PGXUGU_TEST_SCHEMA")
	if srcDSN == "" || dstDSN == "" || schema == "" {
		t.Skip("requires PGXUGU_TEST_SOURCE_DSN, PGXUGU_TEST_TARGET_DSN and PGXUGU_TEST_SCHEMA")
	}
	product := os.Getenv("PGXUGU_TEST_PRODUCT")
	if product == "" {
		product = "postgres"
	}
	require.True(t, source.IsPGFamily(product), "unsupported source product %q", product)
	driver := "postgres"
	switch product {
	case "gaussdb":
		driver = "opengauss"
	case "highgo":
		driver = "highgo"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pg, err := sql.Open(driver, srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { pg.Close() })
	xg, err := sql.Open("xugu", dstDSN+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { xg.Close() })
	prefix := "gx" + strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	ns := source.QuotePGIdent(prefix)
	src := func(name string) string { return ns + "." + source.QuotePGIdent(name) }
	exec := func(t *testing.T, db *sql.DB, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	exec(t, pg, "CREATE SCHEMA "+ns)
	t.Cleanup(func() { _, err := pg.Exec("DROP SCHEMA " + ns + " CASCADE"); require.NoError(t, err) })
	r, err := source.NewPostgresProductForXuguContext(ctx, product, driver, srcDSN, prefix, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	w, err := target.NewXuguWriter(dstDSN, schema, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	var targetVersion string
	require.NoError(t, xg.QueryRowContext(ctx, "SELECT VERSION() FROM DUAL").Scan(&targetVersion))
	t.Logf("source=%s %s target=%s", product, r.PGProfile().Version, targetVersion)
	dst := func(name string) string { return w.Dialect().QualifyTable(schema, name) }
	cleanupTarget := func(t *testing.T, kind, name string) {
		t.Helper()
		t.Cleanup(func() {
			_, err := xg.Exec("DROP " + kind + " IF EXISTS " + dst(name))
			require.NoError(t, err)
		})
	}
	config := func(content string, tables ...string) Config {
		return Config{TargetDBType: "xugu", TargetSchema: schema, Content: content, Mode: "include", Filter: strings.Join(tables, ","),
			PageSize: 1, MaxParallel: 2, IntraTableParallel: 2}
	}
	migrator := func(cfg Config) *Migrator {
		return NewMigrator(r, w, &Job{LogCh: make(chan string, 1024)}, cfg)
	}
	count := func(t *testing.T, query string) int {
		t.Helper()
		var n int
		require.NoError(t, xg.QueryRowContext(ctx, query).Scan(&n), query)
		return n
	}

	t.Run("schema data numbering constraints and selected view", func(t *testing.T) {
		parent, child, view := prefix+"p", prefix+"c", prefix+"v"
		cleanupTarget(t, "TABLE", parent)
		cleanupTarget(t, "TABLE", child)
		cleanupTarget(t, "VIEW", view)
		exec(t, pg, "CREATE TABLE "+src(parent)+" (id serial PRIMARY KEY, amount numeric(22,4), payload bytea, label varchar(40), CONSTRAINT "+prefix+"ck CHECK (amount >= 0))")
		exec(t, pg, "CREATE TABLE "+src(child)+" (id integer PRIMARY KEY, parent_id integer REFERENCES "+src(parent)+"(id))")
		exec(t, pg, "CREATE INDEX "+prefix+"ix ON "+src(child)+" (parent_id)")
		exec(t, pg, "COMMENT ON COLUMN "+src(parent)+".label IS '文字'")
		exec(t, pg, "INSERT INTO "+src(parent)+" (amount, payload, label) VALUES (9007199254740993.0123, decode('00ff01','hex'), '中文'), (NULL, NULL, NULL)")
		exec(t, pg, "INSERT INTO "+src(child)+" VALUES (9,1)")
		exec(t, pg, "SELECT setval(pg_get_serial_sequence('"+src(parent)+"','id'), 99, true)")
		exec(t, pg, "CREATE VIEW "+src(view)+" AS SELECT id, label FROM "+src(parent))
		cfg := config("both", parent, child)
		check := migrator(cfg).PreflightPartitions(ctx)
		require.True(t, check.Ready, "%+v", check)
		require.Len(t, check.Tables, 2)
		report := migrator(cfg).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 2, report.Data.Success)
		require.Len(t, report.RowCounts, 2)
		for _, rc := range report.RowCounts {
			require.True(t, rc.Match, "%+v", rc)
		}
		require.Equal(t, 1, report.Indexes.Success)
		require.Positive(t, report.Constraints.Success)
		var payload []byte
		require.NoError(t, xg.QueryRowContext(ctx, "SELECT \"payload\" FROM "+dst(parent)+" WHERE \"label\"='中文' AND \"amount\"=CAST('9007199254740993.0123' AS NUMERIC(22,4))").Scan(&payload))
		require.Equal(t, []byte{0, 255, 1}, payload)
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(parent)+" WHERE \"amount\" IS NULL AND \"payload\" IS NULL AND \"label\" IS NULL"))

		// An included parent cannot be dropped while its child remains. The
		// failed drop must leave the old rows and FK intact.
		failed := migrator(config("both", parent)).Run(ctx)
		require.True(t, failed.HasFailures(), "%+v", failed)
		require.Equal(t, 2, count(t, "SELECT COUNT(*) FROM "+dst(parent)))
		_, err = xg.ExecContext(ctx, "INSERT INTO "+dst(child)+" VALUES (10,99)")
		require.Error(t, err)

		// Including both tables permits a child-first rebuild.
		repeat := migrator(cfg).Run(ctx)
		require.False(t, repeat.HasFailures(), "%+v", repeat)
		// The child sorts before its parent. Its FK is already active for a
		// separate data-only load, including when table concurrency is enabled.
		empty := migrator(config("schema_only", child, parent)).Run(ctx)
		require.False(t, empty.HasFailures(), "%+v", empty)
		appended := migrator(config("data_only", child, parent)).Run(ctx)
		require.False(t, appended.HasFailures(), "%+v", appended)
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(child)+" WHERE \"parent_id\"=1"))
		exec(t, xg, "INSERT INTO "+dst(parent)+" (\"label\") VALUES ('next')")
		require.Equal(t, 100, count(t, "SELECT \"id\" FROM "+dst(parent)+" WHERE \"label\"='next'"))
		_, err = xg.ExecContext(ctx, "INSERT INTO "+dst(parent)+" (\"amount\") VALUES (-1)")
		require.Error(t, err)
		cfg.ViewNames = []string{view}
		vr, objects := migrator(cfg).RunSelectedViews(ctx)
		require.False(t, vr.HasFailures(), "%+v", objects)
		require.Equal(t, 3, count(t, "SELECT COUNT(*) FROM "+dst(view)))
	})

	t.Run("typed NULL default and partial unique index", func(t *testing.T) {
		good, bad := prefix+"keys", prefix+"filtered"
		cleanupTarget(t, "TABLE", good)
		cleanupTarget(t, "TABLE", bad)
		exec(t, pg, "CREATE TABLE "+src(good)+" (id integer PRIMARY KEY, rowguid varchar(100) NOT NULL DEFAULT NULL::varchar, batchguid varchar(50), provincecode varchar(50))")
		exec(t, pg, "CREATE UNIQUE INDEX "+prefix+"uk ON "+src(good)+" (batchguid, provincecode) WHERE (batchguid IS NOT NULL)")
		exec(t, pg, "COMMENT ON COLUMN "+src(good)+".rowguid IS '来源标识'")
		exec(t, pg, "INSERT INTO "+src(good)+" VALUES (1,'r1',NULL,'p'), (2,'r2',NULL,'p'), (3,'r3','b',NULL), (4,'r4','b',NULL), (5,'r5','b','p')")
		exec(t, pg, "CREATE TABLE "+src(bad)+" (id integer)")
		exec(t, pg, "CREATE UNIQUE INDEX "+prefix+"range ON "+src(bad)+" (id) WHERE id > 0")

		cfg := config("both", good, bad)
		check := migrator(cfg).PreflightPartitions(ctx)
		require.False(t, check.Ready)
		require.True(t, check.CanStart, "%+v", check)
		report := migrator(cfg).Run(ctx)
		require.Len(t, report.Tables.Items, 1, "%+v", report.Tables)
		require.Equal(t, bad, report.Tables.Items[0].Name)
		require.Equal(t, "preflight", report.Tables.Items[0].Stage)
		require.Contains(t, report.Tables.Items[0].SourceDDL, "WHERE (id > 0)")
		require.Equal(t, 1, report.Tables.Success)
		require.Equal(t, 1, report.Data.Success)
		require.Equal(t, 1, report.PrimaryKeys.Success)
		require.Equal(t, 1, report.Indexes.Success)
		require.Equal(t, 1, report.Comments.Success)
		require.Equal(t, []TableRowCount{{Table: good, Src: 5, Dst: 5, Match: true}}, report.RowCounts)

		insert := "INSERT INTO " + dst(good)
		exec(t, xg, insert+" VALUES (6,'r6',NULL,'p')")
		exec(t, xg, insert+" VALUES (7,'r7','b',NULL)")
		for _, statement := range []string{
			insert + " VALUES (8,'r8','b','p')",
			insert + ` ("id") VALUES (9)`,
			insert + " VALUES (10,NULL,NULL,NULL)",
		} {
			_, err := xg.ExecContext(ctx, statement)
			require.Error(t, err, statement)
		}
		require.Equal(t, 7, count(t, "SELECT COUNT(*) FROM "+dst(good)))
	})

	t.Run("blocked sibling and no matching table", func(t *testing.T) {
		bad, good := prefix+"bad", prefix+"ok"
		cleanupTarget(t, "TABLE", bad)
		cleanupTarget(t, "TABLE", good)
		exec(t, pg, "CREATE TABLE "+src(bad)+" (items integer[])")
		exec(t, pg, "CREATE TABLE "+src(good)+" (id integer)")
		exec(t, pg, "INSERT INTO "+src(good)+" VALUES (42)")
		exec(t, xg, "CREATE TABLE "+dst(bad)+" (\"marker\" INTEGER)")
		exec(t, xg, "INSERT INTO "+dst(bad)+" VALUES (17)")
		cfg := config("schema_only", bad, good)
		check := migrator(cfg).PreflightPartitions(ctx)
		require.False(t, check.Ready)
		require.True(t, check.CanStart)
		mixed := migrator(cfg).Run(ctx)
		require.True(t, mixed.HasFailures())
		require.Equal(t, 17, count(t, "SELECT \"marker\" FROM "+dst(bad)))
		require.Equal(t, 0, count(t, "SELECT COUNT(*) FROM "+dst(good)))
		appended := migrator(config("data_only", good)).Run(ctx)
		require.False(t, appended.HasFailures(), "%+v", appended)
		require.Equal(t, 42, count(t, "SELECT \"id\" FROM "+dst(good)))
		for _, table := range []string{bad, prefix + "missing"} {
			blocked := migrator(config("both", table)).Run(ctx)
			require.True(t, blocked.HasFailures())
			require.NotNil(t, blocked.PartitionMigration)
			require.False(t, blocked.PartitionMigration.CanStart)
		}
	})

	t.Run("standalone CHECK and original append error", func(t *testing.T) {
		name := prefix + "chk"
		cleanupTarget(t, "TABLE", name)
		exec(t, pg, "CREATE TABLE "+src(name)+" (val integer)")
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES (9)")
		report := migrator(config("schema_only", name)).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		exec(t, pg, "ALTER TABLE "+src(name)+" ADD CONSTRAINT "+prefix+"ck2 CHECK (val >= 0)")
		cfg := config("schema_only", name)
		cfg.TableNames, cfg.Objects = []string{name}, []string{"check_constraints"}
		report = migrator(cfg).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, report.Constraints.Success)
		_, err := xg.ExecContext(ctx, "INSERT INTO "+dst(name)+" VALUES (-1)")
		require.Error(t, err)

		// Additional target constraints on included tables are enforced at
		// execution. Their original database diagnostic belongs to the report.
		exec(t, xg, "ALTER TABLE "+dst(name)+" ADD CONSTRAINT "+w.Dialect().QuoteIdent(prefix+"strict")+" CHECK (\"val\" < 5)")
		cfg = config("data_only", name)
		check := migrator(cfg).PreflightPartitions(ctx)
		require.True(t, check.Ready, "%+v", check)
		report = migrator(cfg).Run(ctx)
		require.True(t, report.HasFailures())
		require.NotEmpty(t, report.DataIssues)
		require.NotNil(t, report.DataIssues[0].DriverError)
		require.Equal(t, 0, count(t, "SELECT COUNT(*) FROM "+dst(name)))
	})

	t.Run("unconstrained NUMERIC preserves significant digits", func(t *testing.T) {
		name := prefix + "num"
		cleanupTarget(t, "TABLE", name)
		exec(t, pg, "CREATE TABLE "+src(name)+" (amount numeric)")
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES (1234567890123456789012345.123456), (-0.000001), (NULL)")
		report := migrator(config("both", name)).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"amount\"=CAST('1234567890123456789012345.123456' AS NUMERIC(31,6))"))
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"amount\"=CAST('-0.000001' AS NUMERIC(6,6))"))
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"amount\" IS NULL"))
	})

	t.Run("UUID JSON and timestamps", func(t *testing.T) {
		name := prefix + "types"
		cleanupTarget(t, "TABLE", name)
		exec(t, pg, "CREATE TABLE "+src(name)+" (u uuid, doc json, docb jsonb, wall timestamp(3), instant timestamptz(3))")
		const id = "123e4567-e89b-12d3-a456-426614174000"
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES ('"+id+"', '{\"text\":\"中文\"}', '{\"value\":23}', '2025-02-03 04:05:06.123', '2025-02-03 04:05:06.123+08:00')")
		report := migrator(config("both", name)).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		var doc, docb string
		err := xg.QueryRowContext(ctx, "SELECT \"doc\",\"docb\" FROM "+dst(name)+
			" WHERE \"u\"=? AND \"wall\"=CAST('2025-02-03 04:05:06.123' AS DATETIME(3))"+
			" AND \"instant\"=CAST('2025-02-02 20:05:06.123+00:00' AS DATETIME(3) WITH TIME ZONE)", id).Scan(&doc, &docb)
		require.NoError(t, err)
		require.JSONEq(t, `{"text":"中文"}`, doc)
		require.JSONEq(t, `{"value":23}`, docb)
	})

	t.Run("fixed and variable bit strings", func(t *testing.T) {
		name := prefix + "bits"
		cleanupTarget(t, "TABLE", name)
		bits := strings.Repeat("0", 69) + "1000110"
		exec(t, pg, "CREATE TABLE "+src(name)+" (id integer, f bit(76), v varbit(100))")
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES (1, B'"+bits+"', B'00010'),(2, NULL, B''),(3,NULL,NULL)")
		report := migrator(config("both", name)).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"id\"=1 AND \"f\"=B'"+bits+"' AND \"v\"=B'00010' AND \"v\"<>B'10'"))
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"id\"=2 AND \"v\" IS NOT NULL AND \"v\"=B''"))
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"id\"=3 AND \"v\" IS NULL"))
	})

	t.Run("microseconds respect the target instance precision", func(t *testing.T) {
		name := prefix + "micro"
		cleanupTarget(t, "TABLE", name)
		exec(t, pg, "CREATE TABLE "+src(name)+" (v timestamp(6))")
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES ('2025-01-01 00:00:00.123456')")
		exec(t, xg, "CREATE TABLE "+dst(name)+" (\"marker\" INTEGER)")
		exec(t, xg, "INSERT INTO "+dst(name)+" VALUES (17)")
		var distinct int
		probe := xg.QueryRowContext(ctx, "SELECT CASE WHEN CAST('2025-01-01 00:00:00.123456' AS DATETIME(6)) <> CAST('2025-01-01 00:00:00.123455' AS DATETIME(6)) THEN 1 ELSE 0 END FROM DUAL").Scan(&distinct)
		report := migrator(config("both", name)).Run(ctx)
		if probe != nil || distinct == 0 {
			require.True(t, report.HasFailures(), "%+v", report)
			require.NotNil(t, report.PartitionMigration)
			require.False(t, report.PartitionMigration.CanStart)
			require.Equal(t, 17, count(t, "SELECT \"marker\" FROM "+dst(name)))
			return
		}
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"v\"=CAST('2025-01-01 00:00:00.123456' AS DATETIME(6))"))
	})

	t.Run("empty strings and bytea remain distinct from SQL NULL", func(t *testing.T) {
		name := prefix + "empty"
		cleanupTarget(t, "TABLE", name)
		exec(t, pg, "CREATE TABLE "+src(name)+" (id integer, label varchar(20), payload bytea)")
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES (1, '', decode('','hex')),(2,NULL,NULL)")
		report := migrator(config("both", name)).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		var label string
		var payload []byte
		err := xg.QueryRowContext(ctx, "SELECT \"label\", \"payload\" FROM "+dst(name)+" WHERE \"id\"=1 AND \"label\" IS NOT NULL AND \"payload\" IS NOT NULL").Scan(&label, &payload)
		require.NoError(t, err)
		require.Len(t, label, 0)
		require.Len(t, payload, 0)
		require.Equal(t, 1, count(t, "SELECT COUNT(*) FROM "+dst(name)+" WHERE \"id\"=2 AND \"label\" IS NULL AND \"payload\" IS NULL"))
	})

	t.Run("partitioned append verifies each leaf and reports one row count", func(t *testing.T) {
		name := prefix + "rg"
		low, high := name+"lo", name+"hi"
		cleanupTarget(t, "TABLE", name)
		exec(t, pg, "CREATE TABLE "+src(name)+" (id integer NOT NULL) PARTITION BY RANGE (id)")
		exec(t, pg, "CREATE TABLE "+src(low)+" PARTITION OF "+src(name)+" FOR VALUES FROM (MINVALUE) TO (0)")
		exec(t, pg, "CREATE TABLE "+src(high)+" PARTITION OF "+src(name)+" FOR VALUES FROM (0) TO (MAXVALUE)")
		exec(t, pg, "INSERT INTO "+src(name)+" VALUES (-1),(0),(2)")
		for _, content := range []string{"both", "data_only"} {
			report := migrator(config(content, name)).Run(ctx)
			require.False(t, report.HasFailures(), "%+v", report)
			require.Len(t, report.RowCounts, 1)
			require.True(t, report.RowCounts[0].Match)
			require.Len(t, report.PartitionMigration.Tables, 1)
			result := report.PartitionMigration.Tables[0]
			require.Len(t, result.SourceRows, 2)
			require.Len(t, result.TargetRows, 2)
			if content == "data_only" {
				require.Len(t, result.Baseline, 2)
				for leaf, baseline := range result.Baseline {
					require.Positive(t, baseline)
					require.Equal(t, baseline*2, result.TargetRows[leaf])
				}
			}
		}
		require.Equal(t, 6, count(t, "SELECT COUNT(*) FROM "+dst(name)))
	})
}
