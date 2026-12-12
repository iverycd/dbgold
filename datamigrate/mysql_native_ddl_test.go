package datamigrate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const nativeDDLFixture = "CREATE TABLE `Src`.`Items` (\n" +
	" `ID` bigint unsigned NOT NULL AUTO_INCREMENT,\n" +
	" `Amount` decimal(23,6) unsigned DEFAULT '0.000000',\n" +
	" `E` enum('A,b','a\\'s','/* x */') CHARACTER SET latin1 COLLATE latin1_bin NOT NULL DEFAULT 'A,b',\n" +
	" `Name``X` varchar(72) DEFAULT 'MiXeD; `ID`' COMMENT 'A, ) CHECK `ID`',\n" +
	" `Time` timestamp(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),\n" +
	" `Flags` set('A','B') DEFAULT NULL /*!80023 INVISIBLE */,\n" +
	" `Bits` bit(64) DEFAULT b'1111111111111111111111111111111111111111111111111111111111111111',\n" +
	" `S` varchar(120) GENERATED ALWAYS AS (concat(`Name``X`,_utf8mb4'A,B')) STORED,\n" +
	" `Loc` point NOT NULL /*!80003 SRID 4326 */,\n" +
	" PRIMARY KEY (`ID`),\n" +
	" UNIQUE KEY `Pref` (`Name``X`(12) DESC,`Time`),\n" +
	" KEY `Expr` ((lower(`Name``X`))) /*!80000 INVISIBLE */,\n" +
	" FULLTEXT KEY `Words` (`Name``X`) /*!50100 WITH PARSER `Ngram` */,\n" +
	" SPATIAL KEY `Geo` (`Loc`),\n" +
	" CONSTRAINT `Fk` FOREIGN KEY (`ID`, `Time`) REFERENCES `Src`.`Parent` (`PK`,`Time`) ON UPDATE CASCADE ON DELETE RESTRICT,\n" +
	" CONSTRAINT `CheckAmt` CHECK ((`Amount` >= 0)) /*!80016 NOT ENFORCED */\n" +
	") ENGINE=InnoDB AUTO_INCREMENT=18446744073709551615 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin ROW_FORMAT=DYNAMIC COMMENT='Keep, ; `ID`'"

func TestNativeMySQLDDLPlan(t *testing.T) {
	p, err := planNativeMySQLDDL(nativeDDLFixture, "Src", "D`st", "Items", "8.0.36-ubuntu", "8.4.3", true)
	require.NoError(t, err)
	require.Len(t, p.Columns, 9)
	require.Len(t, p.Indexes, 5)
	require.Len(t, p.ForeignKeys, 1)
	require.Len(t, p.Checks, 1)
	require.Equal(t, []string{"latin1", "utf8mb4"}, p.Charsets)
	require.Equal(t, []string{"latin1_bin", "utf8mb4_bin"}, p.Collations)
	require.Equal(t, []string{"Ngram"}, p.Parsers)
	require.Equal(t, "18446744073709551615", p.AutoIncrement)
	require.True(t, p.Commented && p.Columns[3].Commented)
	require.True(t, p.Columns[0].AutoIncrement)
	require.True(t, p.Columns[5].Invisible)
	require.True(t, p.Columns[7].Generated)
	require.False(t, p.Columns[4].Generated)
	require.True(t, p.Indexes[0].Primary && p.Indexes[0].Unique)
	require.True(t, p.Indexes[1].Unique)
	require.Equal(t, "ALTER TABLE `D``st`.`items` ADD UNIQUE KEY `pref` (`name``x`(12) DESC,`time`)", p.Indexes[1].SQL)
	for _, part := range []string{
		"CREATE TABLE `D``st`.`items`", "enum('A,b','a\\'s','/* x */')", "DEFAULT 'MiXeD; `ID`' COMMENT 'A, ) CHECK `ID`'",
		"CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3)", "concat(`name``x`,_utf8mb4'A,B')", "point NOT NULL /*!80003 SRID 4326 */",
		"SPATIAL KEY `geo` (`loc`)", "FULLTEXT KEY `words` (`name``x`) /*!50100 WITH PARSER `Ngram` */",
		"KEY `expr` ((lower(`name``x`))) /*!80000 INVISIBLE */", "CONSTRAINT `checkamt` CHECK ((`amount` >= 0)) /*!80016 NOT ENFORCED */",
		"COMMENT='Keep, ; `ID`'",
	} {
		require.Contains(t, p.CreateSQL, part)
	}
	require.NotContains(t, p.CreateSQL, "FOREIGN KEY")
	require.Equal(t, "Parent", p.ForeignKeys[0].RefTable)
	require.Equal(t, []string{"PK", "Time"}, p.ForeignKeys[0].RefColumns)
	require.Equal(t, "ALTER TABLE `D``st`.`items` ADD CONSTRAINT `fk` FOREIGN KEY (`id`, `time`) REFERENCES `D``st`.`parent` (`pk`, `time`) ON DELETE RESTRICT ON UPDATE CASCADE", p.ForeignKeys[0].SQL)
	require.NoError(t, verifyNativeMySQLDDL(p, p.CreateSQL, false))
	require.ErrorContains(t, verifyNativeMySQLDDL(p, p.CreateSQL, true), "外键")
}

func TestNativeMySQLDDLVerify(t *testing.T) {
	p, err := planNativeMySQLDDL(nativeDDLFixture, "Src", "Dst", "Items", "8.0.36", "8.4.3", false)
	require.NoError(t, err)
	actual := strings.ReplaceAll(nativeDDLFixture, "`Src`.", "")
	actual = strings.ReplaceAll(actual, "AUTO_INCREMENT=18446744073709551615 ", "")
	actual = strings.ReplaceAll(actual, "/*!80023 INVISIBLE */", "INVISIBLE")
	require.NoError(t, verifyNativeMySQLDDL(p, actual, true))
	require.ErrorContains(t, verifyNativeMySQLDDL(p, actual, false), "AUTO_INCREMENT")
	for before, after := range map[string]string{
		"unsigned NOT NULL":        "NOT NULL",
		"A,b":                      "A,B",
		"STORED":                   "VIRTUAL",
		"/*!80016 NOT ENFORCED */": "",
		"COMMENT='Keep":            "COMMENT='keep",
		"INVISIBLE":                "",
		"12) DESC":                 "8)",
		"SRID 4326":                "SRID 0",
		"ON UPDATE CASCADE":        "ON UPDATE SET NULL",
		"`Parent`":                 "`Other`",
		"utf8mb4_bin":              "utf8mb4_general_ci",
		"latin1_bin":               "latin1_swedish_ci",
		"ENGINE=InnoDB":            "ENGINE=MyISAM",
	} {
		require.Error(t, verifyNativeMySQLDDL(p, strings.Replace(actual, before, after, 1), true), before)
	}
}

func TestNativeMySQLDDLPartition(t *testing.T) {
	ddl := "CREATE TABLE `T` (`Id` int unsigned, `A` char(6)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4\n" +
		"/*!50100 PARTITION BY RANGE (`Id`) SUBPARTITION BY LINEAR KEY */ /*!50611 ALGORITHM = 1 */ /*!50100 (`A`) (PARTITION `P` VALUES LESS THAN MAXVALUE (SUBPARTITION `Sub` ENGINE = InnoDB)) */"
	p, err := planNativeMySQLDDL(ddl, "s", "d", "T", "8.0.36", "8.0.36", true)
	require.NoError(t, err)
	require.True(t, p.Partitioned)
	require.Contains(t, p.CreateSQL, "PARTITION BY RANGE (`id`)")
	require.Contains(t, p.CreateSQL, "/*!50611 ALGORITHM = 1 */")
	require.Contains(t, p.CreateSQL, "PARTITION `p`")
	require.Contains(t, p.CreateSQL, "SUBPARTITION `sub`")
	require.NoError(t, verifyNativeMySQLDDL(p, p.CreateSQL, true))
	bare, err := planNativeMySQLDDL("CREATE TABLE `T` (`ID` int) ENGINE=InnoDB /*!50500 PARTITION BY RANGE COLUMNS(ID) (PARTITION UpperPart VALUES LESS THAN (MAXVALUE)) */", "s", "d", "T", "8.0.36", "8.0.36", true)
	require.NoError(t, err)
	require.Contains(t, bare.CreateSQL, "RANGE COLUMNS(`id`) (PARTITION `upperpart`")
	require.Error(t, verifyNativeMySQLDDL(p, strings.Replace(p.CreateSQL, "ALGORITHM = 1", "ALGORITHM = 2", 1), true))
}

func TestNativeMySQLDDLCrossVersion(t *testing.T) {
	ddl := "CREATE TABLE `T` (`ID` int(11) NOT NULL, `Y` year(4), `V` varchar(23) CHARACTER SET utf8) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	p, err := planNativeMySQLDDL(ddl, "s", "d", "T", "5.7.44", "8.4.1", false, "utf8mb4_general_ci")
	require.NoError(t, err)
	require.Equal(t, "utf8mb4_general_ci", p.Collation)
	require.Contains(t, p.CreateSQL, "CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci")
	require.NoError(t, verifyNativeMySQLDDL(p, "CREATE TABLE `T` (`ID` int NOT NULL, `Y` year, `V` varchar(23) CHARACTER SET utf8mb3) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci", true))
}

func TestNativeMySQLDDLNestedFeatures(t *testing.T) {
	p, err := planNativeMySQLDDL("CREATE TABLE `T` (`s` varchar(24), `v` varchar(24) GENERATED ALWAYS AS (concat(`s`,_utf8mb4'X' COLLATE utf8mb4_0900_ai_ci)) STORED, KEY `K` ((lower(`s` COLLATE utf8mb4_bin)))) ENGINE=InnoDB DEFAULT CHARSET=latin1", "s", "d", "T", "8.0.36", "8.4.1", false)
	require.NoError(t, err)
	require.Equal(t, []string{"utf8mb4", "latin1"}, p.Charsets)
	require.Equal(t, []string{"utf8mb4_0900_ai_ci", "utf8mb4_bin"}, p.Collations)
	_, err = planNativeMySQLDDL("CREATE TABLE `T` (`i` int, KEY `K` (`i`) ENGINE_ATTRIBUTE='{}') ENGINE=InnoDB", "s", "d", "T", "8.0.36", "8.0.19", false)
	require.ErrorContains(t, err, "ENGINE_ATTRIBUTE")
	_, err = planNativeMySQLDDL("CREATE TABLE `T` (`i` int) ENGINE=MyISAM PARTITION BY HASH (`i`) PARTITIONS 4", "s", "d", "T", "5.7.44", "8.0.36", false)
	require.ErrorContains(t, err, "MyISAM")
}

func TestNativeMySQLDDLRejectUnsafeOrLossy(t *testing.T) {
	for _, ddl := range []string{
		"CREATE TABLE `Other` (`I` INT) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int, CONSTRAINT `f` FOREIGN KEY (`I`) REFERENCES `elsewhere`.`Other` (`I`)) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int, CONSTRAINT `f` FOREIGN KEY (`I`) REFERENCES `Other` (`I`) MATCH FULL) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int, CONSTRAINT `C` CHECK ((`I` > 0))) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int /*!80023 INVISIBLE */) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int, KEY `K` (`I` DESC)) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int, KEY `K` ((abs(`I`)))) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int DEFAULT (abs(-1))) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` point SRID 4326) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int) ENGINE=InnoDB DATA DIRECTORY='/path'",
		"CREATE TABLE `T` (`I` int) ENGINE=InnoDB /*!50100 PARTITION BY HASH (`I`) PARTITIONS 3 ; SELECT 1 */",
		"CREATE TABLE `T` (`I` int) ENGINE=InnoDB; DROP TABLE `U`",
		"CREATE TABLE `T` (`I` int) ENGINE=InnoDB /*!50100",
		"CREATE TABLE `T` (`I` varchar(10) DEFAULT 'a) ENGINE=InnoDB",
		"CREATE TABLE `T` (`I` int, `i` int) ENGINE=InnoDB",
	} {
		_, err := planNativeMySQLDDL(ddl, "s", "d", "T", "8.0.36", "5.7.44", true)
		require.Error(t, err, ddl)
	}
}
