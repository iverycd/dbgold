package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Use dedicated test databases. Each run selects only the generated fixtures,
// even when the configured databases contain other objects.
func TestMySQLXuguIntegration(t *testing.T) {
	srcDSN := os.Getenv("MYSQL_XUGU_TEST_SOURCE_DSN")
	dstDSN := os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN")
	schema := os.Getenv("MYSQL_XUGU_TEST_SCHEMA")
	if srcDSN == "" || dstDSN == "" || schema == "" {
		t.Skip("requires MYSQL_XUGU_TEST_SOURCE_DSN, MYSQL_XUGU_TEST_TARGET_DSN and MYSQL_XUGU_TEST_SCHEMA")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	src, err := sql.Open("mysql", srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { src.Close() })
	// Fixture SQL uses double-quoted identifiers on this independent pool.
	dst, err := sql.Open("xugu", dstDSN+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { dst.Close() })

	var database string
	require.NoError(t, src.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database))
	require.NotEmpty(t, database)
	prefix := "xg" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	table, base, summary, precise := prefix+"_t", prefix+"_z", prefix+"_a", prefix+"_u"
	overflow, healthy, edges, padded := prefix+"_b", prefix+"_g", prefix+"_e", prefix+"_s"
	duplicate, indexed := prefix+"_d", prefix+"_i"
	indexAliases, indexConflict := prefix+"_x", prefix+"_c"
	xugu := dialect.NewXugu()
	qualified := func(name string) string { return xugu.QualifyTable(schema, name) }
	// The normal migration path can replace a target table or view. Check the
	// exact randomized names before registering cleanup or invoking that path.
	var existing int
	err = dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_OBJECTS o JOIN ALL_SCHEMAS s
		ON s.db_id=o.db_id AND s.schema_id=o.schema_id
		WHERE s.schema_name=? AND o.obj_name IN (?,?,?,?,?,?,?,?,?,?,?,?)`, schema, table, base, summary, precise, overflow, healthy, edges, padded, duplicate, indexed, indexAliases, indexConflict).Scan(&existing)
	require.NoError(t, err)
	require.Zero(t, existing)
	cleanup := func(t *testing.T, db *sql.DB, statement string) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Errorf("cleaning test object: %v", err)
			}
		})
	}
	createSource := func(t *testing.T, kind, name, definition string) {
		t.Helper()
		_, err := src.ExecContext(ctx, "CREATE "+kind+" "+name+" "+definition)
		require.NoError(t, err)
		cleanup(t, src, "DROP "+kind+" IF EXISTS "+name)
	}
	reader, err := source.NewMySQLForXugu(srcDSN, database, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { reader.Close() })
	// Start the migration session in MySQL mode to reproduce the lexer that
	// interprets double-quoted names as strings until the writer resets it.
	writer, err := target.NewXuguWriter(dstDSN+";COMPATIBLE_MODE=MYSQL", schema, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { writer.Close() })
	cfg := Config{TargetDBType: "xugu", TargetSchema: schema, Mode: "include", Filter: table, Content: "both",
		PageSize: 1, MaxParallel: 1, IntraTableParallel: 1, CaptureRepair: true}
	newMigrator := func(cfg Config) *Migrator {
		return NewMigrator(reader, writer, &Job{LogCh: make(chan string, 512)}, cfg)
	}
	recordedTableDDL := func(t *testing.T, report MigrationReport, name string) string {
		t.Helper()
		require.NotNil(t, report.RepairManifest)
		for _, object := range report.RepairManifest.Objects {
			if object.Kind == "table" && object.SourceName == name {
				require.Equal(t, "succeeded", object.Status)
				require.NotEmpty(t, object.DDL)
				return object.DDL
			}
		}
		t.Fatalf("repair report does not contain table %s", name)
		return ""
	}

	t.Run("identity table and selected views", func(t *testing.T) {
		createSource(t, "TABLE", table, `(id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			label VARCHAR(24), amount DECIMAL(22,4), payload BLOB, occurred DATETIME(3))
			ENGINE=InnoDB AUTO_INCREMENT=901`)
		payload := []byte{0, 0xff, 0x80, 0x41}
		const amount = "9007199254740993.0123"
		const wallTime = "2024-02-29 13:14:15.123"
		_, err = src.ExecContext(ctx, "INSERT INTO "+table+" (id,label,amount,payload,occurred) VALUES (17,?,?,?,?),(113,NULL,NULL,NULL,NULL)", "虚谷", amount, payload, wallTime)
		require.NoError(t, err)

		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(table))
		local := cfg
		report := newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, report.Data.Success)
		require.Len(t, report.RowCounts, 1)
		require.True(t, report.RowCounts[0].Match)
		require.EqualValues(t, 2, report.RowCounts[0].Dst)
		ddl := recordedTableDDL(t, report, table)
		require.Contains(t, ddl, `"id" BIGINT IDENTITY(901,1)`)
		require.Contains(t, ddl, `CONSTRAINT "PK_`+table+`" PRIMARY KEY ("id")`)
		var pkName string
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT c.CONS_NAME
			FROM ALL_CONSTRAINTS c JOIN ALL_TABLES t ON c.DB_ID=t.DB_ID AND c.TABLE_ID=t.TABLE_ID
			JOIN ALL_SCHEMAS s ON t.DB_ID=s.DB_ID AND t.SCHEMA_ID=s.SCHEMA_ID
			WHERE s.SCHEMA_NAME=? AND t.TABLE_NAME=? AND c.CONS_TYPE='P'`, schema, table).Scan(&pkName))
		require.Equal(t, "PK_"+table, pkName)

		var gotText string
		var gotPayload []byte
		// A server-side exact numeric comparison catches loss above 2^53 without
		// depending on how the inspection driver formats a NUMERIC result.
		err = dst.QueryRowContext(ctx, `SELECT "label","payload" FROM `+qualified(table)+
			` WHERE "id"=17 AND "amount"=CAST('9007199254740993.0123' AS NUMERIC(22,4))
			AND "occurred"=CAST('2024-02-29 13:14:15.123' AS DATETIME(3))
			AND "occurred"<>CAST('2024-02-29 13:14:15.122' AS DATETIME(3))`).Scan(&gotText, &gotPayload)
		require.NoError(t, err)
		require.Equal(t, "虚谷", gotText)
		require.Equal(t, payload, gotPayload)
		var count int
		err = dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified(table)+` WHERE "id"=113 AND "label" IS NULL AND "payload" IS NULL AND "amount" IS NULL AND "occurred" IS NULL`).Scan(&count)
		require.NoError(t, err)
		require.Equal(t, 1, count)

		// Run the separate selected-views entry point in reverse dependency order.
		createSource(t, "VIEW", base, "AS SELECT id, IFNULL(label,'missing') AS display_name FROM "+table)
		createSource(t, "VIEW", summary, "AS SELECT display_name FROM "+base+" WHERE id=113")
		cleanup(t, dst, "DROP VIEW IF EXISTS "+qualified(base))
		cleanup(t, dst, "DROP VIEW IF EXISTS "+qualified(summary))
		local.ViewNames = []string{summary, base}
		viewReport, results := newMigrator(local).RunSelectedViews(ctx)
		require.False(t, viewReport.HasFailures(), "%+v", results)
		require.Equal(t, 2, viewReport.Views.Success)
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "display_name" FROM `+qualified(summary)).Scan(&gotText))
		require.Equal(t, "missing", gotText)

		// Seed 901 is deliberately above the highest historical ID 113.
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(table)+` ("label") VALUES ('appended')`)
		require.NoError(t, err)
		var next int64
		err = dst.QueryRowContext(ctx, `SELECT "id" FROM `+qualified(table)+` WHERE "label"='appended'`).Scan(&next)
		require.NoError(t, err)
		require.EqualValues(t, 901, next)
	})

	t.Run("identity supplies the index for a non-primary auto increment column", func(t *testing.T) {
		createSource(t, "TABLE", indexed, `(pk INT PRIMARY KEY, serial BIGINT NOT NULL AUTO_INCREMENT,
			KEY by_serial (serial)) ENGINE=InnoDB AUTO_INCREMENT=1401`)
		_, err := src.ExecContext(ctx, "INSERT INTO "+indexed+" (pk,serial) VALUES (1,7),(2,25)")
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(indexed))

		local := cfg
		local.Filter = indexed
		report := newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, report.PrimaryKeys.Success)
		require.Equal(t, 1, report.Indexes.Success)
		require.Contains(t, recordedTableDDL(t, report, indexed), `"serial" BIGINT IDENTITY(1401,1)`)
		var count int
		require.NoError(t, dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified(indexed)+
			` WHERE ("pk"=1 AND "serial"=7) OR ("pk"=2 AND "serial"=25)`).Scan(&count))
		require.Equal(t, 2, count)
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(indexed)+` ("pk") VALUES (3)`)
		require.NoError(t, err)
		var next int64
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "serial" FROM `+qualified(indexed)+` WHERE "pk"=3`).Scan(&next))
		require.EqualValues(t, 1401, next)
	})

	t.Run("duplicate secondary indexes reuse primary and unique keys", func(t *testing.T) {
		createSource(t, "TABLE", indexAliases, `(id INT PRIMARY KEY, label INT NOT NULL,
			KEY a_ordinary (label), UNIQUE KEY y_primary_alias (id), UNIQUE KEY z_unique (label)) ENGINE=InnoDB`)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(indexAliases))
		local := cfg
		local.Filter = indexAliases
		report := newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, report.PrimaryKeys.Success)
		require.Equal(t, 3, report.Indexes.Success)
		require.NotNil(t, report.RepairManifest)
		var repairedCount int
		for _, object := range report.RepairManifest.Objects {
			if object.Kind == "index" {
				repairedCount++
				require.Equal(t, "succeeded", object.Status, "%+v", object)
				require.Len(t, object.Units, 1)
				require.Equal(t, "succeeded", object.Units[0].Status)
			}
		}
		require.Equal(t, 3, repairedCount)
		var physicalCount int
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_INDEXES i
		 JOIN ALL_TABLES t ON t.DB_ID=i.DB_ID AND t.TABLE_ID=i.TABLE_ID
		 JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
		 WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=?`, schema, indexAliases).Scan(&physicalCount))
		require.Equal(t, 2, physicalCount)
	})

	t.Run("same name index conflict leaves following index eligible", func(t *testing.T) {
		createSource(t, "TABLE", indexConflict, `(id INT PRIMARY KEY, other INT, later INT,
			UNIQUE KEY a_conflict (id), KEY z_follow (later)) ENGINE=InnoDB`)
		_, err := dst.ExecContext(ctx, "CREATE TABLE "+qualified(indexConflict)+` ("id" INT PRIMARY KEY, "other" INT, "later" INT)`)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(indexConflict))
		_, err = dst.ExecContext(ctx, "CREATE UNIQUE INDEX "+xugu.QuoteIdent(indexConflict+"_a_conflict")+
			" ON "+qualified(indexConflict)+` ("other")`)
		require.NoError(t, err)
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(indexConflict)+" VALUES (1,2,3)")
		require.NoError(t, err)
		local := cfg
		local.Filter = indexConflict
		local.Objects = []string{"indexes"}
		report := newMigrator(local).Run(ctx)
		require.Equal(t, 1, report.Indexes.Success, "%+v", report)
		require.Equal(t, 1, report.Indexes.Failed, "%+v", report)
		require.Len(t, report.Indexes.Items, 1)
		require.Equal(t, "a_conflict", report.Indexes.Items[0].SourceName)
		require.Contains(t, report.Indexes.Items[0].Error, "E12008")
		require.Contains(t, report.Indexes.Items[0].Error, "已有同名索引")
		var retained int
		require.NoError(t, dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified(indexConflict)+
			` WHERE "id"=1 AND "other"=2 AND "later"=3`).Scan(&retained))
		require.Equal(t, 1, retained)
	})

	t.Run("duplicate identity migrates original values into an ordinary column", func(t *testing.T) {
		createSource(t, "TABLE", duplicate, `(pk INT PRIMARY KEY, id BIGINT NOT NULL AUTO_INCREMENT,
			KEY by_identity (id)) ENGINE=InnoDB`)
		createSource(t, "TABLE", healthy, "(id DOUBLE NOT NULL PRIMARY KEY, tag VARCHAR(8)) ENGINE=InnoDB")
		_, err := src.ExecContext(ctx, "INSERT INTO "+duplicate+" (pk,id) VALUES (1,10),(2,10)")
		require.NoError(t, err)
		_, err = src.ExecContext(ctx, "INSERT INTO "+healthy+" VALUES (33,'kept')")
		require.NoError(t, err)
		_, err = dst.ExecContext(ctx, "CREATE TABLE "+qualified(duplicate)+` ("pk" INT NOT NULL PRIMARY KEY, "id" BIGINT IDENTITY(101,1))`)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(duplicate))
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(duplicate)+` ("pk","id") VALUES (42,42)`)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(healthy))

		local := cfg
		local.Filter, local.Content = duplicate, "data_only"
		report := newMigrator(local).Run(ctx)
		require.True(t, report.HasFailures())
		require.Len(t, report.Tables.Items, 1)
		failure := report.Tables.Items[0]
		require.Equal(t, "preflight", failure.Stage)
		require.Contains(t, failure.Error, duplicate)
		require.Contains(t, failure.Error, "id")
		require.Contains(t, failure.Error, "IDENTITY")
		require.Zero(t, report.Data.Success)
		var count int
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+qualified(duplicate)+` WHERE "pk"=42 AND "id"=42`).Scan(&count))
		require.Equal(t, 1, count)
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+qualified(duplicate)).Scan(&count))
		require.Equal(t, 1, count)

		local.Filter, local.Content = duplicate+","+healthy, "both"
		report = newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 2, report.Tables.Success)
		require.Equal(t, 2, report.Data.Success)
		require.Len(t, report.Warnings, 1)
		require.Equal(t, duplicate, report.Warnings[0].Table)
		require.Equal(t, "id", report.Warnings[0].Column)
		require.Contains(t, report.Warnings[0].Reason, "重复")
		ddl := recordedTableDDL(t, report, duplicate)
		require.Contains(t, ddl, `"id" BIGINT NOT NULL`)
		require.NotContains(t, ddl, "IDENTITY")
		checkCopied := func() {
			t.Helper()
			require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+qualified(duplicate)+` WHERE "pk" IN (1,2) AND "id"=10`).Scan(&count))
			require.Equal(t, 2, count)
		}
		checkCopied()
		var primaryKey string
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT c.CONS_NAME
			 FROM ALL_CONSTRAINTS c JOIN ALL_TABLES t ON t.DB_ID=c.DB_ID AND t.TABLE_ID=c.TABLE_ID
			 JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
			 WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=? AND c.CONS_TYPE='P'`,
			schema, duplicate).Scan(&primaryKey))
		require.Equal(t, "PK_"+duplicate, primaryKey)
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(duplicate)+` ("pk","id") VALUES (1,99)`)
		require.Error(t, err, "source primary key on pk must reject a duplicate even when id is new")
		var unique bool
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT i.IS_UNIQUE FROM ALL_INDEXES i
			 JOIN ALL_TABLES t ON t.DB_ID=i.DB_ID AND t.TABLE_ID=i.TABLE_ID
			 JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
			 WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=? AND i.INDEX_NAME=?`,
			schema, duplicate, duplicate+"_by_identity").Scan(&unique))
		require.False(t, unique)
		healthyDDL := recordedTableDDL(t, report, healthy)
		require.Contains(t, healthyDDL, `"id" DOUBLE NOT NULL`)
		require.NotContains(t, healthyDDL, "IDENTITY")
		var tag string
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "tag" FROM `+qualified(healthy)+` WHERE "id"=33`).Scan(&tag))
		require.Equal(t, "kept", tag)
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(healthy)+` ("tag") VALUES ('noid')`)
		require.Error(t, err)

		local.Filter, local.Content = duplicate, "schema_only"
		report = newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.NotContains(t, recordedTableDDL(t, report, duplicate), "IDENTITY")
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+qualified(duplicate)).Scan(&count))
		require.Zero(t, count)
		local.Content = "data_only"
		report = newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.Equal(t, 1, report.Data.Success)
		checkCopied()
	})

	t.Run("empty values, bits, interval year and enum constraint", func(t *testing.T) {
		createSource(t, "TABLE", edges, "(id INT PRIMARY KEY, txt VARCHAR(12), bin VARBINARY(8), flag BIT(1), maskbits BIT(9), yr YEAR, member ENUM('ready','','done')) ENGINE=InnoDB")
		_, err := src.ExecContext(ctx, "INSERT INTO "+edges+" VALUES (1,'',X'',b'0',b'100000001',2024,'ready'),(2,NULL,X'00',b'1',NULL,NULL,''),(3,NULL,NULL,NULL,NULL,NULL,NULL)")
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(edges))
		local := cfg
		local.ViewNames, local.Filter = nil, edges
		report := newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		var empty string
		var binary []byte
		err = dst.QueryRowContext(ctx, `SELECT "txt","bin" FROM `+qualified(edges)+` WHERE "id"=1 AND "txt" IS NOT NULL AND "bin" IS NOT NULL AND "flag"=FALSE AND "maskbits"=B'100000001' AND "yr"=INTERVAL '2024' YEAR AND "member"='ready'`).Scan(&empty, &binary)
		require.NoError(t, err)
		require.Empty(t, empty)
		require.Empty(t, binary)
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "bin" FROM `+qualified(edges)+` WHERE "id"=2 AND "txt" IS NULL AND "flag"=TRUE AND "member" IS NOT NULL AND "member"=''`).Scan(&binary))
		require.Equal(t, []byte{0}, binary)
		var count int
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+qualified(edges)+` WHERE "id"=3 AND "bin" IS NULL AND "member" IS NULL`).Scan(&count))
		require.Equal(t, 1, count)
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(edges)+` ("id","member") VALUES (4,'other')`)
		require.Error(t, err)
	})

	t.Run("trailing spaces and a wide page through the real writer", func(t *testing.T) {
		columns := []string{"id INT PRIMARY KEY", "label VARCHAR(24) DEFAULT 'default  '"}
		for i := 1; i <= 21; i++ {
			columns = append(columns, fmt.Sprintf("n%d INT NOT NULL DEFAULT 7", i))
		}
		createSource(t, "TABLE", padded, "("+strings.Join(columns, ",")+") ENGINE=InnoDB")
		const total = 128
		placeholders := make([]string, total)
		values := make([]any, 0, 2*total)
		for i := 1; i <= total; i++ {
			var label any = "clean"
			switch i {
			case 1:
				label = " padded  "
			case 2:
				label = "  "
			case 3:
				label = nil
			}
			placeholders[i-1] = "(?,?)"
			values = append(values, i, label)
		}
		_, err := src.ExecContext(ctx, "INSERT INTO "+padded+"(id,label) VALUES "+strings.Join(placeholders, ","), values...)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(padded))

		local := cfg
		local.ViewNames, local.Filter, local.PageSize = nil, padded, total
		report := newMigrator(local).Run(ctx)
		require.False(t, report.HasFailures(), "%+v", report)
		require.False(t, report.XuguTrimTrailingSpaces)
		require.Len(t, report.RowCounts, 1)
		require.True(t, report.RowCounts[0].Match)
		require.EqualValues(t, total, report.RowCounts[0].Dst)

		var keptText, defaultText string
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "label" FROM `+qualified(padded)+` WHERE "id"=1`).Scan(&keptText))
		_, err = dst.ExecContext(ctx, `INSERT INTO `+qualified(padded)+` ("id","label") VALUES (129,?),(130,?)`, " padded  ", "  ")
		require.NoError(t, err)
		var nativeText string
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "label" FROM `+qualified(padded)+` WHERE "id"=129`).Scan(&nativeText))
		require.Equal(t, nativeText, keptText)
		var allSpaces, nativeSpaces sql.NullString
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "label" FROM `+qualified(padded)+` WHERE "id"=2`).Scan(&allSpaces))
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "label" FROM `+qualified(padded)+` WHERE "id"=130`).Scan(&nativeSpaces))
		require.Equal(t, nativeSpaces, allSpaces)
		var count int
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+qualified(padded)+` WHERE "id"=3 AND "label" IS NULL`).Scan(&count))
		require.Equal(t, 1, count)
		_, err = dst.ExecContext(ctx, `INSERT INTO `+qualified(padded)+` ("id") VALUES (131)`)
		require.NoError(t, err)
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "label" FROM `+qualified(padded)+` WHERE "id"=131`).Scan(&defaultText))
		require.Equal(t, "default", strings.TrimRight(defaultText, " "))
		require.NoError(t, src.QueryRowContext(ctx, "SELECT label FROM "+padded+" WHERE id=1").Scan(&keptText))
		require.Equal(t, " padded  ", keptText)
	})

	t.Run("source overflow preserves the existing table and migrates its sibling", func(t *testing.T) {
		createSource(t, "TABLE", overflow, "(id BIGINT UNSIGNED PRIMARY KEY) ENGINE=InnoDB")
		createSource(t, "TABLE", healthy, "(id BIGINT UNSIGNED PRIMARY KEY) ENGINE=InnoDB")
		_, err := src.ExecContext(ctx, "INSERT INTO "+overflow+" VALUES (1),(9223372036854775808)")
		require.NoError(t, err)
		_, err = src.ExecContext(ctx, "INSERT INTO "+healthy+" VALUES (9223372036854775807)")
		require.NoError(t, err)
		_, err = dst.ExecContext(ctx, "CREATE TABLE "+qualified(overflow)+` ("id" INT)`)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(overflow))
		_, err = dst.ExecContext(ctx, `INSERT INTO `+qualified(overflow)+` VALUES (-1)`)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(healthy))
		local := cfg
		local.ViewNames, local.Filter = nil, overflow+","+healthy
		local.MySQLReadStrategy = "offset"
		m := newMigrator(local)
		preflight := m.PreflightPartitions(ctx)
		require.False(t, preflight.Ready)
		require.True(t, preflight.CanStart, "%+v", preflight.Issues)
		require.Len(t, preflight.Issues, 1)
		require.Equal(t, overflow, preflight.Issues[0].Object.Name)
		require.Contains(t, preflight.Issues[0].Reason, "9223372036854775807")
		report := m.Run(ctx)
		require.True(t, report.HasFailures())
		require.Equal(t, 1, report.Tables.Success)
		require.Equal(t, 1, report.Tables.Failed)
		require.Equal(t, 1, report.Data.Success)
		require.Zero(t, report.Data.Failed)
		require.Len(t, report.Tables.Items, 1)
		failure := report.Tables.Items[0]
		require.Equal(t, "preflight", failure.Stage)
		require.Contains(t, failure.Error, "id")
		require.Contains(t, failure.Error, "9223372036854775807")
		sourceDDL := strings.ToUpper(failure.SourceDDL)
		require.Contains(t, sourceDDL, "BIGINT")
		require.Contains(t, sourceDDL, "UNSIGNED")
		var rowCount, id int64
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT COUNT(*), MIN("id") FROM `+qualified(overflow)).Scan(&rowCount, &id))
		require.EqualValues(t, 1, rowCount)
		require.EqualValues(t, -1, id)
		require.NoError(t, dst.QueryRowContext(ctx, `SELECT "id" FROM `+qualified(healthy)).Scan(&id))
		require.EqualValues(t, int64(9223372036854775807), id)
	})

	t.Run("DATETIME(6) preserves adjacent microseconds or blocks before DROP", func(t *testing.T) {
		// A direct comparison evaluates the server's storage type without the
		// Go driver's millisecond temporal result codec.
		var distinguishes, count int
		err := dst.QueryRowContext(ctx, `SELECT CASE WHEN CAST('2024-02-29 13:14:15.123456' AS DATETIME(6))
			<> CAST('2024-02-29 13:14:15.123457' AS DATETIME(6)) THEN 1 ELSE 0 END FROM DUAL`).Scan(&distinguishes)
		if err != nil {
			require.NoError(t, dst.PingContext(ctx), "precision capability check lost the target connection")
		}
		supported := err == nil && distinguishes == 1
		createSource(t, "TABLE", precise, "(id INT PRIMARY KEY, ts DATETIME(6)) ENGINE=InnoDB")
		_, err = src.ExecContext(ctx, "INSERT INTO "+precise+" VALUES (1,'2024-02-29 13:14:15.123456'),(2,'2024-02-29 13:14:15.123457')")
		require.NoError(t, err)
		_, err = dst.ExecContext(ctx, "CREATE TABLE "+qualified(precise)+` ("id" INT)`)
		require.NoError(t, err)
		cleanup(t, dst, "DROP TABLE IF EXISTS "+qualified(precise))
		_, err = dst.ExecContext(ctx, "INSERT INTO "+qualified(precise)+" VALUES (-1)")
		require.NoError(t, err)

		cfg.ViewNames, cfg.Filter = nil, precise
		report := newMigrator(cfg).Run(ctx)
		if supported {
			require.False(t, report.HasFailures(), "%+v", report)
			err = dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified(precise)+
				` WHERE ("id"=1 AND "ts"=CAST('2024-02-29 13:14:15.123456' AS DATETIME(6)))
				     OR ("id"=2 AND "ts"=CAST('2024-02-29 13:14:15.123457' AS DATETIME(6)))`).Scan(&count)
			require.NoError(t, err)
			require.Equal(t, 2, count)
			return
		}
		require.True(t, report.HasFailures(), "%+v", report)
		require.Len(t, report.Tables.Items, 1)
		require.Equal(t, "preflight", report.Tables.Items[0].Stage)
		require.Contains(t, report.Tables.Items[0].Error, "小数秒")
		require.NoError(t, dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified(precise)+` WHERE "id"=-1`).Scan(&count))
		require.Equal(t, 1, count)
	})
}
