package target

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXuguCompatibilityDemoProceduresSQLIntegration(t *testing.T) {
	for _, tt := range []struct {
		name       string
		procedures []string
		check      func(*testing.T, *XuguWriter)
	}{
		{"fixed_deletes", []string{"DeleteTouBiaoInfo", "DeleteTouBiaoInfo_SXF", "DeleteZhaoBiaoInfo"}, func(t *testing.T, w *XuguWriter) {
			checkDemoFixedDeletes(t, t.Context(), w.db, w.schema)
		}},
		{"dynamic_deletes", []string{"proc_pingbiao_deletebiaoduan", "proc_pingbiao_deletetoubiaodw", "p_get_class_name"}, checkXuguDemoDynamicDeletes},
		{"quote_total", []string{"proc_pingbiao_calcbjinfo"}, func(t *testing.T, w *XuguWriter) {
			checkDemoCalcQuote(t, t.Context(), w.db, w.schema)
		}},
		{"quote_details", []string{"Pro_GetBJDetails"}, checkXuguDemoQuoteDetails},
		{"history_move", []string{"PROC_PB_MOVEDATA2HISTORYDB", "Proc_PingBiao_MoveAllData2HistoryDB"}, checkXuguDemoHistoryMove},
		{"qingdan", []string{"GetQingDanRCJGL"}, checkXuguDemoQingDan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			w := newXuguRoutineIntegrationWriter(t, ctx)
			names := CompatibilityRoutineNames{Procedures: tt.procedures}
			report, err := EnsureCompatibilityFunctions(ctx, w, names)
			require.NoError(t, err)
			require.Equal(t, len(tt.procedures), report.Created)
			tt.check(t, w)
			report, err = EnsureCompatibilityFunctions(ctx, w, names)
			require.NoError(t, err)
			require.Equal(t, len(tt.procedures), report.Reused)
		})
	}
}

func checkXuguDemoDynamicDeletes(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	other := newXuguRoutineIntegrationWriter(t, ctx)
	q := func(name string) string { return w.Dialect().QualifyTable(w.schema, name) }
	kept := xuguFixtureTable(t, other, "BidData", "BiaoDuanGuid DanWeiGuid")
	local := xuguFixtureTable(t, w, "BidData", "BiaoDuanGuid DanWeiGuid")
	temporary := xuguFixtureTable(t, w, "TempSaved", "BiaoDuanGuid DanWeiGuid")
	lot := xuguFixtureTable(t, w, "PingBiao_BiaoDuan", "BiaoDuanGuid DanWeiGuid")
	oneKey := xuguFixtureTable(t, w, "OneKey", "BiaoDuanGuid")
	for _, table := range []string{kept, local, temporary, lot} {
		businessExec(t, ctx, w.db, "INSERT INTO "+table+" VALUES ('A','D'),('A','other'),('B','D')")
	}
	businessExec(t, ctx, w.db, "INSERT INTO "+oneKey+" VALUES ('A'),('B')")
	businessExec(t, ctx, w.db, "CALL "+q("proc_pingbiao_deletetoubiaodw")+"('A','D')")
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+local))
	require.Equal(t, 3, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+temporary))
	require.Equal(t, 3, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+kept))
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+oneKey))

	tx, err := w.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "CALL "+q("p_get_class_name")+"('A')")
	require.NoError(t, err)
	var remains int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+oneKey).Scan(&remains))
	require.Equal(t, 1, remains)
	require.NoError(t, tx.Rollback())
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+oneKey))
	businessExec(t, ctx, w.db, "CALL "+q("proc_pingbiao_deletebiaoduan")+"('A')")
	require.Equal(t, 1, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+oneKey))
	require.Equal(t, 3, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+kept))
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+lot))
}

func checkXuguDemoQuoteDetails(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	lots := xuguFixtureTable(t, w, "PingBiao_BiaoDuan", "BiaoDuanGuid BaoJiaRound:INTEGER")
	bids := xuguFixtureTable(t, w, "PingBiao_KaiBiaoTouBiao", "RowGuid DanWeiGuid UPR_Date:DATETIME BiaoDuanGuid TouBiaoTotal:NUMERIC DanWeiName IsCanYuPB")
	businessExec(t, ctx, w.db, "INSERT INTO "+lots+" VALUES ('one',1),('multi',3)")
	businessExec(t, ctx, w.db, "INSERT INTO "+bids+` VALUES
 ('single','D','2026-01-01 12:05:30','one',42,'single bidder','0'),
 ('start','D','2026-01-01 12:05:30','multi',100,'first bidder','1'),
 ('excluded','E',NULL,'multi',5,'ineligible','0')`)
	call := w.Dialect().QualifyTable(w.schema, "pro_getbjdetails")
	const checkCursor = `DECLARE c SYS_REFCURSOR; rn INT; id VARCHAR; bidder VARCHAR; reviewer VARCHAR; bid_date DATETIME;
 lot VARCHAR; amount NUMERIC(18,2); final_amount NUMERIC(18,2); company VARCHAR; first_flag VARCHAR; second_flag VARCHAR;
 attach VARCHAR; attachment VARCHAR; n INT;
BEGIN
 n:=0;
 %s%s;
 LOOP
  FETCH c INTO rn,id,bidder,reviewer,bid_date,lot,amount,final_amount,company,first_flag,second_flag,attach,attachment;
  EXIT WHEN c%%NOTFOUND;
  n:=n+1;
  %s
 END LOOP;
 CLOSE c;
 IF n<>%d THEN RAISE_APPLICATION_ERROR(-20001,'Unexpected number of quotes'); END IF;
END;`
	businessExec(t, ctx, w.db, fmt.Sprintf(checkCursor, call, "('one',c)", `
  IF rn<>1 OR id<>'single' OR amount<>42 THEN RAISE_APPLICATION_ERROR(-20001,'Invalid single quote'); END IF;`, 1))
	history := xuguFixtureTable(t, w, "PingBiao_BaoJiaHistroy", "BJGuid BJNum:INTEGER DanWeiGuid BiaoDuanGuid BJTotal FinalBaoJia Status IsQianZhang AttachConName BJR_Name BJR_Date:DATETIME DanWeiName")
	businessExec(t, ctx, w.db, "INSERT INTO "+history+` VALUES
 ('submitted',2,'D','multi','20.50',NULL,'1','0','file',NULL,'2026-01-02 13:00:01.999','company'),
 ('not-submitted',3,'D','multi','1','1','0','0','file','reviewer',NULL,'company')`)
	for range 2 {
		businessExec(t, ctx, w.db, fmt.Sprintf(checkCursor, call, "('multi',c)", `
  IF rn=1 AND (id<>'start' OR amount<>100) THEN RAISE_APPLICATION_ERROR(-20001,'Invalid initial quote'); END IF;
  IF rn>1 AND (id<>'submitted' OR amount<>20.50 OR final_amount<>0 OR final_amount IS NULL OR reviewer IS NOT NULL
   OR COALESCE(CAST(bid_date AS VARCHAR),'NULL')<>'2026-01-02 13:00:01') THEN
   RAISE_APPLICATION_ERROR(-20001,'Invalid carried quote: '||id||','||amount||','||COALESCE(CAST(final_amount AS VARCHAR),'NULL')
    ||','||COALESCE(reviewer,'NULL')||','||COALESCE(CAST(bid_date AS VARCHAR),'NULL'));
  END IF;`, 3))
		businessExec(t, ctx, w.db, "UPDATE "+history+` SET "FinalBaoJia"='invalid' WHERE "BJGuid"='submitted'`)
	}
}

func checkXuguDemoHistoryMove(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	archive := newXuguRoutineIntegrationWriter(t, ctx)
	q := func(name string) string { return w.Dialect().QualifyTable(w.schema, name) }
	lots := xuguFixtureTable(t, w, "PingBiao_BiaoDuan", "BiaoDuanGuid PingBiaoIsEnd HistoryDB_Name If_Moved KaiBiaoDate:DATE")
	config := xuguFixtureTable(t, w, "PingBiao_HistoryDBConfig", "HistoryDB_Name IsNowUse DBType")
	log := xuguFixtureTable(t, w, "PingBiao_MoveDataLog", "LogContent LogTime:DATETIME Error_Line BiaoDuanGuid")
	errors := xuguFixtureTable(t, w, "PingBiao_MoveDataError", "ErrorContent ErrorTime:DATETIME TableName BiaoDuanGuid")
	rows := xuguFixtureTable(t, w, "A_Source", "Payload BiaoDuanGuid")
	archived := xuguFixtureTable(t, archive, "a_source", "biaoduanguid payload")
	copyOnly := xuguFixtureTable(t, w, "PingBiao_KaiBiaoTouBiao", "BiaoDuanGuid")
	archiveCopy := xuguFixtureTable(t, archive, "pingbiao_kaibiaotoubiao", "biaoduanguid")
	businessExec(t, ctx, w.db, "INSERT INTO "+config+" VALUES (?,'1','2')", archive.schema)
	businessExec(t, ctx, w.db, "INSERT INTO "+lots+` VALUES
 ('single','1',NULL,'0',DATE '2000-01-01'),('batch','1',NULL,'0',DATE '2000-01-01'),
 ('boundary','1',NULL,'0',CURRENT_DATE-INTERVAL '28' DAY),('rollback','1',NULL,'0',CURRENT_DATE)`)
	businessExec(t, ctx, w.db, "INSERT INTO "+rows+` VALUES ('s','single'),('b','batch'),('k','boundary'),('r','rollback')`)
	businessExec(t, ctx, w.db, "INSERT INTO "+copyOnly+` VALUES ('single'),('batch')`)
	businessExec(t, ctx, w.db, "CALL "+q("proc_pb_movedata2historydb")+"('single')")
	businessExec(t, ctx, w.db, "CALL "+q("proc_pingbiao_movealldata2historydb")+"()")
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+archived+` WHERE "payload" IN ('s','b')`))
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+archiveCopy))
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+copyOnly))
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+log+` WHERE "LogContent"='迁移成功'`))
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+rows))
	missing := xuguFixtureTable(t, w, "Z_Missing_Archive", "BiaoDuanGuid")
	businessExec(t, ctx, w.db, "INSERT INTO "+missing+" VALUES ('rollback')")
	businessExec(t, ctx, w.db, "CALL "+q("proc_pb_movedata2historydb")+"('rollback')")
	require.Equal(t, 1, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+rows+` WHERE "BiaoDuanGuid"='rollback'`))
	require.Zero(t, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+archived+` WHERE "biaoduanguid"='rollback'`))
	require.Equal(t, 1, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+errors+` WHERE "TableName"='Z_Missing_Archive'`))
}

func checkXuguDemoQingDan(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	q := func(name string) string { return w.Dialect().QualifyTable(w.schema, name) }
	items := xuguFixtureTable(t, w, "PingBiao_TB_QingDanItem", `BiaoDuanGuid QingDanNo DanWeiGuid DanWeiGCNo
 LaborUnitPrice:NUMERIC(18,4) MaterialUnitPrice:NUMERIC(18,4) MachineUnitPrice:NUMERIC(18,4) OverheadUnitPrice:NUMERIC(18,4) Profit:NUMERIC(18,4)
 LaborUnitPrice_OK:NUMERIC(18,4) MaterialUnitPrice_OK:NUMERIC(18,4) MachineUnitPrice_OK:NUMERIC(18,4) OverheadUnitPrice_OK:NUMERIC(18,4) Profit_OK:NUMERIC(18,4)`)
	bids := xuguFixtureTable(t, w, "PingBiao_KaiBiaoTouBiao", "BiaoDuanGuid DanWeiGuid IsCalculated:INTEGER")
	businessExec(t, ctx, w.db, "INSERT INTO "+items+` VALUES
 ('lot','qd','bid','gc',1,2,3,4,5,10,20,30,40,50),
 ('lot','qd','peer','gc',2,4,6,8,10,16,26,36,46,56)`)
	businessExec(t, ctx, w.db, "INSERT INTO "+bids+" VALUES ('lot','bid',1),('lot','peer',1)")
	conn, err := w.db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	for range 2 {
		_, err = conn.ExecContext(ctx, "CALL "+q("getqingdanrcjgl_proc")+"('lot','qd','bid','gc')")
		require.NoError(t, err)
		var count int
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q("tmp_table")).Scan(&count))
		require.Equal(t, 5, count)
	}
}
