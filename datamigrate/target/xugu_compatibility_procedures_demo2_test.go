package target

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXuguCompatibilityDemo2ProceduresSQLIntegration(t *testing.T) {
	for _, suite := range []struct {
		name       string
		procedures []string
		verify     func(*testing.T, *XuguWriter)
	}{
		{"date_and_category", []string{"ABS_DATE_DIFF", "Table_Category_Add"}, checkXuguDateAndCategory},
		{"clear_pvi", []string{"ClearAllPVI"}, checkXuguClearAllPVI},
		{"clear_dirty_data", []string{"ClearDirtyData", "Delete_ReMail"}, checkXuguClearDirtyData},
		{"workflow_version", []string{"CopyProcessVersion", "DeleteProcessVersion"}, checkXuguDemo2WorkflowVersion},
		{"publication_stats", []string{"PAStat"}, checkXuguPAStat},
	} {
		t.Run(suite.name, func(t *testing.T) {
			w := newXuguRoutineIntegrationWriter(t, t.Context())
			report, err := EnsureCompatibilityFunctions(t.Context(), w, CompatibilityRoutineNames{Procedures: suite.procedures})
			require.NoError(t, err)
			require.Equal(t, len(suite.procedures), report.Created)
			suite.verify(t, w)
		})
	}
}

func checkXuguDateAndCategory(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	q := func(name string) string { return w.Dialect().QualifyTable(w.schema, name) }
	businessExec(t, ctx, w.db, `DECLARE y INT; m INT; d INT; BEGIN `+q("abs_date_diff")+`(
 TIMESTAMP '2023-01-05 12:00:00',TIMESTAMP '2024-03-05 12:00:00',y,m,d);
 IF y<>1 OR m<>2 OR d<>0 OR y IS NULL OR m IS NULL OR d IS NULL THEN
  RAISE_APPLICATION_ERROR(-20001,'unexpected date difference');
 END IF;
 `+q("abs_date_diff")+`(NULL,TIMESTAMP '2024-01-31 00:00:00',y,m,d);
 IF y IS NOT NULL OR m IS NOT NULL OR d IS NOT NULL THEN
  RAISE_APPLICATION_ERROR(-20001,'null dates must yield null results');
 END IF;
END;`)

	table := xuguFixtureTable(t, w, "TaBlE_CaTeGoRy", "CategoryNum CategoryName HomePageUrl")
	businessExec(t, ctx, w.db, "INSERT INTO "+table+` VALUES
 ('AA','legacy',NULL),('0105','child',NULL),('01x9','legacy child',NULL),('P%08','literal prefix',NULL),('P_98','other prefix',NULL)`)
	call := "CALL " + q("table_category_add") + "(?,?,?)"
	for _, test := range []struct {
		name   string
		parent any
		code   string
	}{
		{"root 'one'", nil, "01"}, {"root two", "", "02"}, {"child of 01", "01", "0106"}, {"literal prefix child", "P%", "P%09"},
	} {
		businessExec(t, ctx, w.db, call, test.name, test.parent, "/page")
		var code, url string
		require.NoError(t, w.db.QueryRowContext(ctx,
			`SELECT "CategoryNum","HomePageUrl" FROM `+table+` WHERE "CategoryName"=?`, test.name).Scan(&code, &url))
		require.Equal(t, test.code, code)
		require.Equal(t, "/page", url)
	}
	businessExec(t, ctx, w.db, "INSERT INTO "+table+" VALUES ('0199','last child',NULL)")
	_, err := w.db.ExecContext(ctx, call, "overflow", "01", nil)
	require.ErrorContains(t, err, "two-digit category numbers exhausted")
}

func checkXuguClearAllPVI(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	tables, _ := demo2ClearAllPVIStatements()
	fixture := xuguDemo2CleanupFixture(t, w, tables)
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["storage"]+" VALUES ('kept'),('removed')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["storageinfo"]+" VALUES ('kept','group1'),('removed','group2')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["template"]+" VALUES ('group1')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["workitem"]+" VALUES ('work')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["message"]+" VALUES ('work'),('unrelated')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["pvi"]+" VALUES ('instance')")
	call := "CALL " + w.Dialect().QualifyTable(w.schema, "clearallpvi") + "()"
	transaction, err := w.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer transaction.Rollback()
	_, err = transaction.ExecContext(ctx, call)
	require.NoError(t, err)
	require.NoError(t, transaction.Rollback())
	require.Equal(t, 2, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+fixture["storage"]))

	businessExec(t, ctx, w.db, call)
	for alias, want := range map[string]int{"workitem": 0, "pvi": 0, "template": 1, "storageinfo": 1} {
		require.Equal(t, want, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+fixture[alias]), alias)
	}
	var attachment, message string
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "attachguid" FROM `+fixture["storage"]).Scan(&attachment))
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "messageitemguid" FROM `+fixture["message"]).Scan(&message))
	require.Equal(t, "kept", attachment)
	require.Equal(t, "unrelated", message)
}

func checkXuguClearDirtyData(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	tables, _ := demo2ClearDirtyDataStatements()
	fixture := xuguDemo2CleanupFixture(t, w, tables)
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["process"]+" VALUES ('process')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["version"]+" VALUES ('process','kept'),('missing','removed')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["material"]+" VALUES ('kept','keep-material'),('removed','remove-material')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["activity"]+" VALUES ('kept','activity')")
	businessExec(t, ctx, w.db, "INSERT INTO "+fixture["participant"]+" VALUES ('activity',NULL,'10'),('',NULL,'10')")
	businessExec(t, ctx, w.db, "CALL "+w.Dialect().QualifyTable(w.schema, "cleardirtydata")+"()")
	var version, material, participant string
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "processversionguid" FROM `+fixture["version"]).Scan(&version))
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "materialguid" FROM `+fixture["material"]).Scan(&material))
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "processversionguid" FROM `+fixture["participant"]).Scan(&participant))
	require.Equal(t, "kept", version)
	require.Equal(t, "keep-material", material)
	require.Equal(t, "kept", participant)

	mail := xuguFixtureTable(t, w, "DbMail_AllMails", "MailGuid Row_ID:BIGINT")
	businessExec(t, ctx, w.db, "INSERT INTO "+mail+` VALUES
 ('guid',1),('guid',1),('guid',2),('guid',NULL),('',1),('',2),(NULL,1),(NULL,2)`)
	businessExec(t, ctx, w.db, "CALL "+w.Dialect().QualifyTable(w.schema, "delete_remail")+"()")
	require.Equal(t, 7, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+mail))
	require.Zero(t, demoCount(t, ctx, w.db, `SELECT COUNT(*) FROM `+mail+` WHERE "MailGuid"='guid' AND "Row_ID"=2`))
}

func xuguDemo2CleanupFixture(t *testing.T, w *XuguWriter, tables []pgProcedureTable) map[string]string {
	t.Helper()
	fixture := make(map[string]string, len(tables))
	for _, table := range tables {
		columns := strings.Join(table.columns, " ")
		if columns == "" {
			columns = "marker"
		}
		fixture[table.alias] = xuguFixtureTable(t, w, table.name, columns)
	}
	return fixture
}

func checkXuguDemo2WorkflowVersion(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	for _, table := range demo2WorkflowVersionCopyTables {
		var columns []string
		for _, projection := range strings.Fields(table.projection) {
			column, _, _ := strings.Cut(projection, "=")
			columns = append(columns, column)
		}
		xuguFixtureTable(t, w, table.name, strings.Join(columns, " "))
	}
	xuguFixtureTable(t, w, "workflow_processversion", "processversionguid")
	table := w.Dialect().QualifyTable(w.schema, "workflow_activity_operation")
	businessExec(t, ctx, w.db, "INSERT INTO "+table+`("processversionguid","operationguid","targetactivity") VALUES
 ('source','orig123456789012','orig123456789012;;tail')`)
	businessExec(t, ctx, w.db, "CALL "+w.Dialect().QualifyTable(w.schema, demo2CopyProcessVersionName)+"('source','copy','newABCDEFGHIJKL')")
	var guid, list string
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "operationguid","targetactivity" FROM `+table+` WHERE "processversionguid"='copy'`).Scan(&guid, &list))
	require.Equal(t, "origABCDEFGHIJKL", guid)
	require.Equal(t, "origABCDEFGHIJKL;;tail", list)
	businessExec(t, ctx, w.db, "CALL "+w.Dialect().QualifyTable(w.schema, demo2DeleteProcessVersionName)+"('copy')")
	require.Equal(t, 1, demoCount(t, ctx, w.db, "SELECT COUNT(*) FROM "+table))
}

func checkXuguPAStat(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	q := func(name string) string { return w.Dialect().QualifyTable(w.schema, name) }
	info := xuguFixtureTable(t, w, "InfoRows", "InfoID CategoryNum OUGuid UserGuid PubInWebDate:DATETIME")
	businessExec(t, ctx, w.db, "INSERT INTO "+info+` VALUES
 ('first','A_%','o1','u1',TIMESTAMP '2026-10-01'),('end','A_%child','o1','u1',TIMESTAMP '2026-10-08'),
 ('next','A_%child','o1','u1',TIMESTAMP '2026-10-09'),('different','AXZchild','o1','u1',TIMESTAMP '2026-10-02'),
 (NULL,'A_%child','o1','u1',TIMESTAMP '2026-10-02'),('empty-ou','A_%child','','u2',TIMESTAMP '2026-10-02')`)
	businessExec(t, ctx, w.db, "CREATE VIEW "+q("ViEw_InFoMaIn")+" AS SELECT * FROM "+info)
	config := xuguFixtureTable(t, w, "WebDB_PA_Count", "CategoryNum DType:SMALLINT MinCount:INTEGER LimitType:INTEGER BelongTo")
	businessExec(t, ctx, w.db, "INSERT INTO "+config+` VALUES
 ('A_%',1,1,0,'All'),('A_%',2,2,2,'u1'),('missing',1,3,1,'All'),('unused',1,4,0,'u3')`)
	user := xuguFixtureTable(t, w, "Frame_User", "UserGuid DisplayName")
	businessExec(t, ctx, w.db, "INSERT INTO "+user+" VALUES ('u1','User One')")
	category := xuguFixtureTable(t, w, "WebDB_Category", "CategoryNum CategoryName")
	businessExec(t, ctx, w.db, "INSERT INTO "+category+" VALUES ('A_%','Literal prefix')")
	permanent := xuguFixtureTable(t, w, "temp_tb", "marker:INTEGER")
	businessExec(t, ctx, w.db, "INSERT INTO "+permanent+" VALUES (7)")

	const dates = `TIMESTAMP '2026-10-01',TIMESTAMP '2026-10-08',TIMESTAMP '2026-10-01',TIMESTAMP '2026-10-31'`
	businessExec(t, ctx, w.db, `DECLARE c SYS_REFCURSOR; sid INT; disp VARCHAR; usr VARCHAR; ou VARCHAR;
 cat VARCHAR; catname VARCHAR; dt INT; minc INT; pub INT; n INT:=0; sumpub INT:=0;
BEGIN
 `+q("pastat")+`('u1;u2;ignored','o1;unpaired',`+dates+`,c);
 LOOP
  FETCH c INTO sid,disp,usr,ou,cat,catname,dt,minc,pub;
  EXIT WHEN c%NOTFOUND;
  n := n+1;
  sumpub := sumpub+pub;
 END LOOP;
 CLOSE c;
 IF n<>5 OR sumpub<>6 THEN
  RAISE_APPLICATION_ERROR(-20001,'unexpected publication statistics');
 END IF;
 `+q("pastat")+`('unterminated',NULL,`+dates+`,c);
 FETCH c INTO sid,disp,usr,ou,cat,catname,dt,minc,pub;
 IF NOT c%NOTFOUND THEN RAISE_APPLICATION_ERROR(-20001,'unexpected unterminated user'); END IF;
 CLOSE c;
END;`)
	require.Equal(t, 1, demoCount(t, ctx, w.db, `SELECT COUNT(*) FROM `+permanent+` WHERE "marker"=7`))
}
