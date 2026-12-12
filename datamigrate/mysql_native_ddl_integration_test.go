package datamigrate

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeMySQLDDLIntegration(t *testing.T) {
	f := nativeTestFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	src, s := f.src, f.s
	dst, d := f.dst, f.d
	sv, dv := nativeScalar(t, src, "SELECT VERSION()"), nativeScalar(t, dst, "SELECT VERSION()")
	n, err := nativeEndpoints(ctx, f.reader, f.writer)
	require.NoError(t, err)
	m := f.migrator(Config{Mode: "all", Content: "data_only", LowerCaseNames: true})
	m.mysqlNative = n
	t.Logf("SHOW CREATE replay %s → %s", sv, dv)
	v, _ := nativeDDLVersion(sv)
	to, _ := nativeDDLVersion(dv)
	read := func(t *testing.T, db *sql.DB, schema, name string) string {
		ddl, err := nativeShowCreate(ctx, db, schema, name)
		require.NoError(t, err)
		return ddl
	}
	run := func(name, definition string) {
		t.Run(name, func(t *testing.T) {
			_, err := src.ExecContext(ctx, "CREATE TABLE "+nativeDDLQualified(s, name)+" "+definition)
			require.NoError(t, err)
			var coll string
			require.NoError(t, src.QueryRowContext(ctx, "SELECT TABLE_COLLATION FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?", s, name).Scan(&coll))
			raw := read(t, src, s, name)
			p, err := planNativeMySQLDDL(raw, s, d, name, sv, dv, true, coll)
			require.NoError(t, err, raw)
			_, err = dst.ExecContext(ctx, p.CreateSQL)
			require.NoError(t, err, p.CreateSQL)
			got := read(t, dst, d, p.TargetTable)
			require.NoError(t, verifyNativeMySQLDDL(p, got, false), "source=%s\nexpected=%s\ngot=%s", raw, p.CreateSQL, got)
			for _, fk := range p.ForeignKeys {
				_, err := dst.ExecContext(ctx, fk.SQL)
				require.NoError(t, err, fk.SQL)
			}
			require.NoError(t, verifyNativeMySQLDDL(p, read(t, dst, d, p.TargetTable), true))
			info, err := f.reader.GetTableDDLInfo(ctx, name)
			require.NoError(t, err)
			table := &nativeMySQLTable{PartitionTableResult: &PartitionTableResult{SourceTable: name, TargetTable: p.TargetTable}, Target: p.TargetTable, ddl: p, Columns: info.Columns}
			require.NoError(t, m.checkNativeAppend(ctx, table))
		})
	}
	run("Parent", "(`ID` bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY, `Label` varchar(24) NOT NULL COMMENT 'abc;中文') ENGINE=InnoDB AUTO_INCREMENT=42")
	run("Child", "(`ID` int NOT NULL PRIMARY KEY, `ParentID` bigint unsigned, CONSTRAINT `Fk_Mixed` FOREIGN KEY (`ParentID`) REFERENCES "+nativeDDLQualified(s, "Parent")+" (`ID`) ON DELETE SET NULL ON UPDATE CASCADE) ENGINE=InnoDB")
	run("Domain", "(`ID` int NOT NULL PRIMARY KEY, `Y` year, `Val` decimal(24,4) unsigned, `B` bit(64), `Recorded` timestamp(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3), `E` enum('a,b','CASE','I\\'m') DEFAULT 'CASE', `S` set('A','a2'), `Total` decimal(28,4) GENERATED ALWAYS AS (`Val`*2) STORED, `Text` varchar(120) COLLATE utf8mb4_bin, KEY `Pref` (`Text`(10)), FULLTEXT KEY `Words` (`Text`)) ENGINE=InnoDB COMMENT='汉字 `ID` ; \\path'")
	if v < 80000 && to >= 80000 {
		run("MixedCharset", "(`X` varchar(30) CHARACTER SET utf8mb4, `Y` varchar(30) CHARACTER SET utf8, `B` varchar(64)) ENGINE=InnoDB DEFAULT CHARSET=latin1")
		var collation string
		require.NoError(t, dst.QueryRowContext(ctx, "SELECT COLLATION_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME='mixedcharset' AND COLUMN_NAME='x'", d).Scan(&collation))
		require.Equal(t, "utf8mb4_general_ci", collation)
	}
	run("Shape", "(`ID` int, `Geo` point NOT NULL, SPATIAL KEY `R` (`Geo`)) ENGINE=InnoDB")
	run("Unquoted", "(`ID` int NOT NULL PRIMARY KEY) ENGINE=InnoDB PARTITION BY RANGE COLUMNS(ID) (PARTITION FirstPart VALUES LESS THAN (10), PARTITION LastPart VALUES LESS THAN (MAXVALUE))")
	run("Partitioned", "(`ID` int NOT NULL PRIMARY KEY) ENGINE=InnoDB PARTITION BY RANGE(`ID`) (PARTITION `First` VALUES LESS THAN (10), PARTITION `Last` VALUES LESS THAN MAXVALUE)")
	if strings.Split(sv, "-")[0] == strings.Split(dv, "-")[0] {
		run("Implicit", "(`ID` int unsigned NOT NULL, `Other` bigint NOT NULL, UNIQUE KEY `Z` (`ID`,`Other`), UNIQUE KEY `A` (`Other`,`ID`)) ENGINE=InnoDB PARTITION BY LINEAR KEY ALGORITHM=1 () PARTITIONS 3")
	}
	if v >= 80023 && to >= 80023 {
		run("Features", "(`ID` int PRIMARY KEY, `Name` varchar(40) INVISIBLE, `Event` json, `Position` point NOT NULL SRID 4326, KEY `ByName` ((lower(`Name`)) DESC) INVISIBLE, CONSTRAINT `CheckID` CHECK (`ID`>0) NOT ENFORCED) ENGINE=InnoDB")
	}

	// Reusing the same connection proves that even unusual session settings
	// are restored after generating portable SHOW CREATE output.
	src.SetMaxOpenConns(1)
	nativeExec(t, src, "SET SESSION sql_mode='ANSI_QUOTES,NO_BACKSLASH_ESCAPES', SESSION sql_quote_show_create=0, SESSION time_zone='+08:00'")
	before := nativeScalar(t, src, "SELECT CONCAT(@@SESSION.sql_mode,@@SESSION.sql_quote_show_create,@@SESSION.time_zone)")
	require.Contains(t, read(t, src, s, "Parent"), "CREATE TABLE `Parent`")
	require.Equal(t, before, nativeScalar(t, src, "SELECT CONCAT(@@SESSION.sql_mode,@@SESSION.sql_quote_show_create,@@SESSION.time_zone)"))
}
