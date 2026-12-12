package datamigrate

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Dedicated disposable databases only. Selecting two DSNs that point at the
// same server exercises the effective target-schema override as well.
type nativeFixture struct {
	src, dst             *sql.DB
	reader               *source.MySQLReader
	writer               *target.MySQLWriter
	s, d, srcDSN, dstDSN string
}

func nativeTestFixture(t *testing.T) *nativeFixture {
	t.Helper()
	a, b := os.Getenv("DBGOLD_NATIVE_MYSQL_SOURCE_DSN"), os.Getenv("DBGOLD_NATIVE_MYSQL_TARGET_DSN")
	if a == "" || b == "" || os.Getenv("DBGOLD_NATIVE_MYSQL_ALLOW_DDL") != "1" {
		t.Skip("requires two isolated MySQL test DSNs and explicit DDL flag")
	}
	makeDB := func(dsn, suffix string) (*sql.DB, string, string) {
		cfg, err := mysql.ParseDSN(dsn)
		require.NoError(t, err)
		cfg.DBName = ""
		admin, err := sql.Open("mysql", cfg.FormatDSN())
		require.NoError(t, err)
		name := fmt.Sprintf("dbgold_native_%d_%s", time.Now().UnixNano(), suffix)
		_, err = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci")
		require.NoError(t, err)
		t.Cleanup(func() { _, err := admin.Exec("DROP DATABASE " + name); require.NoError(t, err); admin.Close() })
		cfg.DBName = name
		cfg.ParseTime = true
		db, err := sql.Open("mysql", cfg.FormatDSN())
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		return db, name, cfg.FormatDSN()
	}
	f := &nativeFixture{}
	f.src, f.s, f.srcDSN = makeDB(a, "src")
	f.dst, f.d, f.dstDSN = makeDB(b, "dst")
	var err error
	f.reader, err = source.NewMySQL(f.srcDSN, f.s, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { f.reader.Close() })
	f.writer, err = target.NewMySQL(f.dstDSN, f.d, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { f.writer.Close() })
	return f
}
func (f *nativeFixture) migrator(cfg Config) *Migrator {
	cfg.CaptureRepair = true
	cfg.MaxParallel = 3
	cfg.IntraTableParallel = 2
	cfg.PageSize = 2
	cfg.TargetSchema = f.d
	return NewMigrator(f.reader, f.writer, &Job{LogCh: make(chan string, 4096)}, cfg)
}
func nativeExec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, s := range statements {
		_, e := db.ExecContext(t.Context(), s)
		require.NoError(t, e, s)
	}
}
func nativeScalar(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	var s string
	require.NoError(t, db.QueryRow(q).Scan(&s), q)
	return s
}
func requireNativeReport(t *testing.T, r MigrationReport) {
	t.Helper()
	if r.HasFailures() {
		r.RepairManifest = nil
		b, _ := json.Marshal(r)
		t.Fatalf("migration failed: %s", b)
	}
}
func TestNativeMySQLRoundTrip(t *testing.T) {
	f := nativeTestFixture(t)
	ctx := t.Context()
	t.Logf("%s → %s", nativeScalar(t, f.src, "SELECT VERSION()"), nativeScalar(t, f.dst, "SELECT VERSION()"))
	nativeExec(t, f.src,
		"CREATE TABLE Parent (ID bigint unsigned NOT NULL PRIMARY KEY, note varchar(48) COMMENT '列注释', KEY pfx(note(4))) ENGINE=InnoDB COMMENT='父表'",
		"CREATE TABLE Child (id int unsigned AUTO_INCREMENT PRIMARY KEY, parentID bigint unsigned NOT NULL, amount decimal(40,8), label enum('low','Hi',''), tags set('A','B'), b bit(64), j JSON, d datetime(6), stamp timestamp(6) NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6), y year, txt varchar(200), bin longblob, loc point, x int GENERATED ALWAYS AS (length(txt)) STORED, CONSTRAINT Fk_Ref FOREIGN KEY (parentID) REFERENCES Parent(ID) ON DELETE CASCADE) ENGINE=InnoDB AUTO_INCREMENT=701",
		"CREATE TABLE AuditLog(id int,note varchar(30)) ENGINE=InnoDB",
		"INSERT INTO Parent VALUES(18446744073709551615,'test')",
		"INSERT INTO Child (id,parentID,amount,label,tags,b,j,d,stamp,y,txt,bin,loc) VALUES (1,18446744073709551615,123456789012345678901234567890.12345678,'Hi','A,B',b'1',JSON_OBJECT('a','中文'),'2025-01-02 12:34:56.123456','2024-01-01 01:30:00.000006',2020,CONCAT('a',CHAR(0),'b'),0x00FF10,ST_GeomFromText('POINT(1 2)',0))",
		"INSERT INTO Child(id,parentID,b) VALUES(2,18446744073709551615,0xffffffffffffffff)",
		"SET NAMES utf8mb4 COLLATE utf8mb4_general_ci",
		"CREATE TRIGGER FireA AFTER INSERT ON Child FOR EACH ROW BEGIN INSERT INTO "+f.s+".AuditLog VALUES(NEW.id,'A'); END",
		"CREATE TRIGGER FireB AFTER INSERT ON Child FOR EACH ROW INSERT INTO AuditLog VALUES(NEW.id,'B')",
		"CREATE VIEW NotSelected AS SELECT ID FROM Parent")
	cfg := Config{Mode: "include", Filter: "Parent,Child,AuditLog", Content: "both", ValidateData: true, MigrateTriggers: true, LowerCaseNames: true}
	m := f.migrator(cfg)
	p := m.PreflightPartitions(ctx)
	require.True(t, p.Ready, "%+v", p)
	require.Equal(t, "0", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()"))
	r := m.Run(ctx)
	requireNativeReport(t, r)
	require.Len(t, r.RowCounts, 3)
	require.Equal(t, 2, r.Triggers.Success)
	require.Equal(t, 1, r.Constraints.Success)
	require.Equal(t, 0, r.Views.Total)
	require.Equal(t, 2, r.Comments.Success)
	require.Equal(t, "0", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM auditlog"))
	require.Equal(t, "610062", nativeScalar(t, f.dst, "SELECT HEX(txt) FROM child WHERE id=1"))
	require.Equal(t, "FFFFFFFFFFFFFFFF", nativeScalar(t, f.dst, "SELECT HEX(b) FROM child WHERE id=2"))
	nativeExec(t, f.dst, "INSERT INTO child(parentid) VALUES(18446744073709551615)")
	require.Equal(t, "701", nativeScalar(t, f.dst, "SELECT MAX(id) FROM child"))
	require.Equal(t, "AB", nativeScalar(t, f.dst, "SELECT GROUP_CONCAT(note SEPARATOR '') FROM auditlog"))
	for _, obj := range r.RepairManifest.Objects {
		if obj.NativeMySQL != nil {
			require.True(t, obj.TrustedNativeMySQL(), "%s %s %+v", obj.Kind, obj.Name, obj.Units)
		}
	}
	p = f.migrator(Config{Mode: "include", Filter: "Child", Content: "data_only", LowerCaseNames: true}).PreflightPartitions(ctx)
	require.False(t, p.CanStart)
	require.Contains(t, p.Tables[0].Error, "INSERT")
	cfg.OverwriteExisting = true
	r = f.migrator(cfg).Run(ctx)
	requireNativeReport(t, r)
	require.Equal(t, "0", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM auditlog"))
}
func TestNativeMySQLProtection(t *testing.T) {
	f := nativeTestFixture(t)
	ctx := t.Context()
	nativeExec(t, f.src, "CREATE TABLE P(id int PRIMARY KEY)", "CREATE TABLE OtherTable(id int)", "INSERT INTO P VALUES (2)", "INSERT INTO OtherTable VALUES(7)", "CREATE TABLE Broken(id int)", "CREATE TRIGGER Bad AFTER INSERT ON Broken FOR EACH ROW CALL MissingProc(NEW.id)")
	nativeExec(t, f.dst, "CREATE TABLE P(id int PRIMARY KEY)", "INSERT INTO P VALUES(1)", "CREATE TABLE KeepRef(id int, CONSTRAINT keep_ref FOREIGN KEY(id) REFERENCES P(id))", "INSERT INTO KeepRef VALUES (1)", "CREATE TABLE Broken(old_id int)", "INSERT INTO Broken VALUES(42)")
	cfg := Config{Mode: "include", Filter: "P,Broken,OtherTable", Content: "both", MigrateTriggers: true}
	m := f.migrator(cfg)
	p := m.PreflightPartitions(ctx)
	require.True(t, p.CanStart)
	require.False(t, p.Ready)
	cfg.OverwriteExisting = true
	r := f.migrator(cfg).Run(ctx)
	require.True(t, r.HasFailures())
	require.Equal(t, 2, r.Tables.Failed)
	require.Equal(t, 1, r.Data.Success)
	require.Equal(t, "1", nativeScalar(t, f.dst, "SELECT id FROM P"))
	require.Equal(t, "1", nativeScalar(t, f.dst, "SELECT id FROM KeepRef"))
	require.Equal(t, "7", nativeScalar(t, f.dst, "SELECT id FROM OtherTable"))
	require.Equal(t, "42", nativeScalar(t, f.dst, "SELECT old_id FROM Broken"))
	var raw bool
	for _, item := range r.Tables.Items {
		if item.Name == "P" {
			raw = item.DriverError != nil
		}
	}
	require.True(t, raw, "%+v", r.Tables.Items)
	cfg.Filter = "NoMatch"
	r = f.migrator(cfg).Run(ctx)
	require.True(t, r.HasFailures())
	require.Contains(t, r.PartitionMigration.FatalError, "没有可迁移")
	w, err := target.NewMySQL(f.srcDSN, f.s, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	cfg.Filter = "P"
	m = f.migrator(cfg)
	m.writer = w
	p = m.PreflightPartitions(ctx)
	require.Contains(t, p.FatalError, "同一")
}
func TestNativeMySQLAppendAndPartition(t *testing.T) {
	f := nativeTestFixture(t)
	ctx := t.Context()
	for _, db := range []*sql.DB{f.src, f.dst} {
		nativeExec(t, db, "CREATE TABLE Plain(id int,s varchar(20))", "CREATE TABLE SplitT(id int,s varchar(20)) PARTITION BY RANGE(id) (PARTITION a VALUES LESS THAN (5), PARTITION b VALUES LESS THAN MAXVALUE)", "CREATE TABLE Clash(id int primary key)", "INSERT INTO Clash VALUES(1)")
	}
	for _, name := range []string{"Plain", "SplitT"} {
		nativeExec(t, f.src, "INSERT INTO "+name+" VALUES(1,'a'),(1,'a'),(6,'b'),(8,NULL)")
		nativeExec(t, f.dst, "INSERT INTO "+name+" VALUES(0,'existing'),(10,'existing')")
	}
	cfg := Config{Mode: "include", Filter: "Plain,SplitT,Clash", Content: "data_only", ValidateData: true, MySQLReadStrategy: "offset"}
	m := f.migrator(cfg)
	p := m.PreflightPartitions(ctx)
	require.True(t, p.Ready, "%+v", p)
	r := m.Run(ctx)
	require.True(t, r.HasFailures())
	require.Equal(t, 2, r.Data.Success, "%+v", r.Data)
	require.Len(t, r.RowCounts, 2)
	for _, rc := range r.RowCounts {
		require.True(t, rc.Match)
		require.Equal(t, int64(4), rc.Dst)
	}
	require.Len(t, r.Data.Items, 1)
	require.NotNil(t, r.Data.Items[0].DriverError)
	require.Contains(t, r.Data.Items[0].Error, "Duplicate")
	for _, v := range r.DataValidation.Tables {
		if !strings.Contains(v.SourceTable, "Clash") {
			require.EqualValues(t, "passed", v.Status, "%+v", v)
		}
	}
	for _, obj := range r.RepairManifest.Objects {
		if obj.Kind == "data" {
			require.True(t, obj.TrustedNativeMySQL())
		}
	}
}

func TestNativeMySQLCompatibility(t *testing.T) {
	f := nativeTestFixture(t)
	ctx := t.Context()
	sv, _ := nativeDDLVersion(nativeScalar(t, f.src, "SELECT VERSION()"))
	dv, _ := nativeDDLVersion(nativeScalar(t, f.dst, "SELECT VERSION()"))
	nativeExec(t, f.src, "SET SESSION sql_mode='STRICT_ALL_TABLES,NO_AUTO_VALUE_ON_ZERO'",
		"CREATE TABLE Legacy(id int PRIMARY KEY) ENGINE=MyISAM",
		"CREATE TABLE Dates(id int PRIMARY KEY, z date NOT NULL DEFAULT '0000-00-00') ENGINE=InnoDB",
		"INSERT INTO Dates(id) VALUES (1)",
		"CREATE TABLE Hooks(id int PRIMARY KEY,n int) ENGINE=InnoDB", "INSERT INTO Hooks VALUES (1,1)",
		"CREATE TABLE LogEntries(n int) ENGINE=InnoDB",
		"SET NAMES utf8mb4 COLLATE utf8mb4_general_ci",
		"CREATE TRIGGER BeforeChange BEFORE UPDATE ON Hooks FOR EACH ROW SET NEW.n=OLD.n+1",
		"CREATE TRIGGER AfterRemoval AFTER DELETE ON Hooks FOR EACH ROW INSERT INTO "+f.s+".LogEntries VALUES(OLD.n)")
	cfg := Config{Mode: "all", Content: "both", ValidateData: true}
	r := f.migrator(cfg).Run(ctx)
	require.Equal(t, 1, r.Tables.Failed, "%+v", r.Tables)
	require.Equal(t, 3, r.Data.Success, "%+v", r.Data)
	require.Equal(t, 0, r.Triggers.Total)
	require.Equal(t, "0000-00-00", nativeScalar(t, f.dst, "SELECT CAST(z AS CHAR) FROM Dates"))
	requireNativeReport(t, f.migrator(Config{Mode: "include", Filter: "Legacy", Content: "schema_only"}).Run(ctx))
	require.Equal(t, "MyISAM", nativeScalar(t, f.dst, "SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='Legacy'"))
	r = f.migrator(Config{Content: "schema_only", Objects: []string{"triggers"}, TableNames: []string{"Hooks"}}).Run(ctx)
	requireNativeReport(t, r)
	require.Equal(t, 2, r.Triggers.Success)
	nativeExec(t, f.dst, "UPDATE Hooks SET n=7", "DELETE FROM Hooks")
	require.Equal(t, "2", nativeScalar(t, f.dst, "SELECT n FROM LogEntries"))
	if sv < 80023 {
		return
	}
	nativeExec(t, f.src, "CREATE TABLE Features(id int PRIMARY KEY, hidden varchar(20) INVISIBLE, pos point NOT NULL SRID 4326, KEY Expr ((lower(hidden)) DESC) INVISIBLE, CONSTRAINT Positive CHECK (id>0)) ENGINE=InnoDB", "INSERT INTO Features(id,hidden,pos) VALUES(1,'Hidden',ST_GeomFromText('POINT(20 30)',4326))")
	nativeExec(t, f.dst, "CREATE TABLE Features(old_id int)", "INSERT INTO Features VALUES(77)")
	cfg.Mode, cfg.Filter, cfg.OverwriteExisting = "include", "Features", true
	r = f.migrator(cfg).Run(ctx)
	if dv < 80023 {
		require.True(t, r.HasFailures())
		require.Equal(t, "77", nativeScalar(t, f.dst, "SELECT old_id FROM Features"))
		return
	}
	requireNativeReport(t, r)
	require.Equal(t, "Hidden", nativeScalar(t, f.dst, "SELECT hidden FROM Features"))
	require.Equal(t, "4326", nativeScalar(t, f.dst, "SELECT ST_SRID(pos) FROM Features"))
	require.Equal(t, nativeScalar(t, f.src, "SELECT HEX(ST_AsWKB(pos)) FROM Features"), nativeScalar(t, f.dst, "SELECT HEX(ST_AsWKB(pos)) FROM Features"))
}
