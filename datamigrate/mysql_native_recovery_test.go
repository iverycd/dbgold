package datamigrate

import (
	"encoding/json"
	"strings"
	"testing"

	"dbgold/datamigrate/repair"
	"github.com/stretchr/testify/require"
)

// Exercise the real preview serialization and reload boundary for ordinary
// and partitioned tables, including recomputation of generated columns.
func TestNativeMySQLRecoveryRoundTrip(t *testing.T) {
	f := nativeTestFixture(t)
	ctx := t.Context()
	hidden := ""
	srcVersion, _ := nativeDDLVersion(nativeScalar(t, f.src, "SELECT VERSION()"))
	dstVersion, _ := nativeDDLVersion(nativeScalar(t, f.dst, "SELECT VERSION()"))
	if min(srcVersion, dstVersion) >= 80023 {
		hidden = " INVISIBLE"
	}
	nativeExec(t, f.src,
		"CREATE TABLE Orders (ID bigint unsigned AUTO_INCREMENT PRIMARY KEY,Hidden varchar(20)"+hidden+",TextSize int AS (length(Hidden)) VIRTUAL,Code enum('A','2',''),Flag bit(64),AtTime time(6),Shape point,ZeroDay date,PartialDay datetime(6)) ENGINE=InnoDB AUTO_INCREMENT=701",
		"SET SESSION sql_mode='STRICT_ALL_TABLES,NO_AUTO_VALUE_ON_ZERO'",
		"INSERT INTO Orders(ID,Hidden,Code,Flag,AtTime,Shape,ZeroDay,PartialDay) VALUES (0,CONCAT('x',CHAR(0),'y'),'2',0xffffffffffffffff,'-120:01:02.123456',ST_GeomFromText('POINT(1 2)',0),'0000-00-00','2020-00-15 12:34:56.123456'),(1,'','',0,NULL,NULL,NULL,NULL),(2,NULL,NULL,NULL,NULL,NULL,NULL,NULL)",
		"CREATE TABLE ById (ID INT PRIMARY KEY,txt varchar(10)) ENGINE=InnoDB PARTITION BY RANGE COLUMNS(ID) (PARTITION p1 VALUES LESS THAN (5),PARTITION p2 VALUES LESS THAN MAXVALUE)",
		"INSERT INTO ById VALUES (3,'one'),(8,'two'),(9,'three')")
	cfg := Config{Content: "both", Mode: "include", Filter: "Orders,ById", ValidateData: true, LowerCaseNames: true, MySQLReadStrategy: "offset", PageSize: 2, TargetSchema: f.d}
	report := f.migrator(cfg).Run(ctx)
	requireNativeReport(t, report)
	require.NotNil(t, report.RepairManifest)
	tables := 0
	for _, obj := range report.RepairManifest.Objects {
		if obj.Kind != "table" {
			continue
		}
		tables++
		require.True(t, obj.TrustedNativeMySQL())
		obj.DataStatus = "failed"
		p, err := PreviewRecovery(ctx, f.reader, f.writer, cfg, obj, nil, nil)
		require.NoError(t, err, "%+v", obj)
		require.EqualValues(t, 3, p.SourceRows)
		require.EqualValues(t, 3, p.TargetRows)
		require.NotNil(t, p.NativeMySQL)
		serialized, err := json.Marshal(p)
		require.NoError(t, err)
		var reload repair.RecoveryPreview
		require.NoError(t, json.Unmarshal(serialized, &reload))
		_, err = RunRecovery(ctx, f.reader, f.writer, cfg, reload, false, nil)
		require.ErrorContains(t, err, "单独确认")
		result, err := RunRecovery(ctx, f.reader, f.writer, cfg, reload, true, nil)
		require.NoError(t, err)
		require.Equal(t, "succeeded", result.Status)
		require.EqualValues(t, 3, result.CommittedRows)
		require.EqualValues(t, 3, result.TargetRows)
		if !strings.EqualFold(obj.SourceTable, "Orders") {
			continue
		}
		require.Equal(t, "780079", nativeScalar(t, f.dst, "SELECT HEX(hidden) FROM orders WHERE id=0"))
		require.Equal(t, "3", nativeScalar(t, f.dst, "SELECT textsize FROM orders WHERE id=0"))
		require.Equal(t, "FFFFFFFFFFFFFFFF", nativeScalar(t, f.dst, "SELECT HEX(flag) FROM orders WHERE id=0"))
		require.Equal(t, "-120:01:02.123456", nativeScalar(t, f.dst, "SELECT attime FROM orders WHERE id=0"))
		require.Equal(t, "0000-00-00", nativeScalar(t, f.dst, "SELECT CAST(zeroday AS CHAR) FROM orders WHERE id=0"))
		require.Equal(t, "2020-00-15 12:34:56.123456", nativeScalar(t, f.dst, "SELECT CAST(partialday AS CHAR) FROM orders WHERE id=0"))
		appendCfg := cfg
		appendCfg.Content = "data_only"
		_, err = PreviewRecovery(ctx, f.reader, f.writer, appendCfg, obj, nil, nil)
		require.ErrorContains(t, err, "追加目标非空")
		_, err = PreviewRecovery(ctx, f.reader, f.writer, cfg, obj, nil, map[string]string{"Hidden": "code"})
		require.ErrorContains(t, err, "映射")
		nativeExec(t, f.dst, "CREATE TRIGGER cannot_reload BEFORE INSERT ON orders FOR EACH ROW SET NEW.hidden='changed'")
		_, err = RunRecovery(ctx, f.reader, f.writer, cfg, reload, true, nil)
		require.ErrorContains(t, err, "INSERT")
		require.Equal(t, "3", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM orders"))
		nativeExec(t, f.dst, "DROP TRIGGER cannot_reload", "ALTER TABLE orders COMMENT='changed'")
		_, err = RunRecovery(ctx, f.reader, f.writer, cfg, reload, true, nil)
		require.ErrorContains(t, err, "变化")
		nativeExec(t, f.dst, "INSERT INTO orders(hidden) VALUES('next')")
		require.Equal(t, "701", nativeScalar(t, f.dst, "SELECT MAX(id) FROM orders"))
	}
	require.Equal(t, 2, tables)
}
