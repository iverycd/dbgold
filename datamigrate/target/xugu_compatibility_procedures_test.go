package target

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXuguCompatibilityBaseProceduresSQLIntegration(t *testing.T) {
	for _, suite := range []struct {
		name       string
		procedures []string
		check      func(*testing.T, *XuguWriter)
	}{
		{"workflow_move", []string{"ChangeDataToHistory", "ChangeDataToMain"}, checkXuguWorkflowMove},
		{"create_workflow", []string{"CreatePVI"}, checkXuguCreatePVI},
		{"delete_workflow_and_notice", []string{"DeleteProcessVersionInstance", "Proc_CG_GongGaoInfo_Delete"}, checkXuguDeletePVI},
		{"score_exam", []string{"AutoMarkCount"}, checkXuguAutoMarkCount},
		{"refund_deposits", []string{"Proc_CG_AfterZBGS"}, checkXuguProcurement},
	} {
		t.Run(suite.name, func(t *testing.T) {
			w := newXuguRoutineIntegrationWriter(t, t.Context())
			report, err := EnsureCompatibilityFunctions(t.Context(), w, CompatibilityRoutineNames{Procedures: suite.procedures})
			require.NoError(t, err)
			require.Equal(t, len(suite.procedures), report.Created)
			suite.check(t, w)
		})
	}
}

func xuguFixtureTable(t *testing.T, w *XuguWriter, name, columns string) string {
	t.Helper()
	var definitions []string
	for _, field := range strings.Fields(columns) {
		name, kind, _ := strings.Cut(field, ":")
		if kind == "" {
			kind = "VARCHAR(512)"
		}
		definitions = append(definitions, w.Dialect().QuoteIdent(name)+" "+kind)
	}
	full := w.Dialect().QualifyTable(w.schema, name)
	businessExec(t, t.Context(), w.db, "CREATE TABLE "+full+"("+strings.Join(definitions, ",")+")")
	return full
}

func checkXuguWorkflowMove(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	pvi := xuguFixtureTable(t, w, "WorkFlow_PVI", "processversioninstanceguid MainPVIGuid tag")
	businessExec(t, ctx, w.db, "INSERT INTO "+pvi+" VALUES ('root',NULL,'root-tag'),('child','root','old'),('grandchild','child','unchanged')")
	for _, table := range archiveFixtureTables {
		columns := strings.Join(table.columns, " ")
		src := xuguFixtureTable(t, w, table.source, columns)
		xuguFixtureTable(t, w, table.history, columns)
		key := w.Dialect().QuoteIdent(table.key)
		businessExec(t, ctx, w.db, "INSERT INTO "+src+"("+key+") VALUES ('root'),('child'),('grandchild')")
	}
	history := w.Dialect().QualifyTable(w.schema, "changedatatohistory")
	main := w.Dialect().QualifyTable(w.schema, "changedatatomain")
	count := func(table string, want int) {
		var n int
		require.NoError(t, w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+w.Dialect().QualifyTable(w.schema, table)).Scan(&n))
		require.Equal(t, want, n, table)
	}
	tx, err := w.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "CALL "+history+"('root')")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	for _, table := range archiveFixtureTables {
		count(table.source, 3)
		count(table.history, 0)
	}
	businessExec(t, ctx, w.db, "CALL "+history+"('root')")
	for _, table := range archiveFixtureTables {
		count(table.source, 1)
		count(table.history, 2)
	}
	businessExec(t, ctx, w.db, "CALL "+main+"('root')")
	for _, table := range archiveFixtureTables {
		count(table.source, 3)
		count(table.history, 0)
	}
}

func checkXuguCreatePVI(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	tables := map[string]string{}
	for _, table := range createPVIFixtureTables {
		tables[table.name] = xuguFixtureTable(t, w, table.name, table.columns)
	}
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_processversion"]+" VALUES ('version','流程版一',10,'process')")
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_process"]+" VALUES ('process','请假')")
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_activity"]+" VALUES ('start','开始','version',10,NULL,NULL), ('first','审批','version',20,'/approve?mode=edit',7)")
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_transition"]+" VALUES ('transition','start','first','审批模式',20)")
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_context"]+" VALUES ('version','field','varchar','原始值')")
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_pv_material"]+`("MaterialGuid","ProcessVersionGuid","MaterialName","Status") VALUES ('m','version','材料',10)`)
	businessExec(t, ctx, w.db, "INSERT INTO "+tables["workflow_pv_mistableset"]+" VALUES ('m','m_id','mtable')")
	call := w.Dialect().QualifyTable(w.schema, "createpvi")
	businessExec(t, ctx, w.db, "DECLARE result VARCHAR; BEGIN "+call+"('process','pvi','user','李 四','work','ou',result); "+
		"IF result <> '/approve?mode=edit&ProcessVersionInstanceGuid=pvi&WorkItemGuid=work' OR result IS NULL THEN "+
		"RAISE_APPLICATION_ERROR(-20001,'Invalid workflow link'); END IF; END;")
	for _, name := range createPVIOutputTables {
		var n int
		require.NoError(t, w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tables[name]).Scan(&n))
		want := 1
		if name == "workflow_activity_instance" {
			want = 2
		}
		require.Equal(t, want, n, name)
	}
}

func checkXuguDeletePVI(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	seedWorkflowDeleteFixture(t, ctx, w.db, w.schema)
	seedProcurementNoticeFixture(t, ctx, w.db, w.schema)
	deletePVI := w.Dialect().QualifyTable(w.schema, deleteProcessVersionInstanceName)
	tx, err := w.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "CALL "+deletePVI+"('root')")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	checkWorkflowDeleteFixture(t, ctx, w.db, w.schema, false)

	deleteNotice := w.Dialect().QualifyTable(w.schema, "proc_cg_gonggaoinfo_delete")
	businessExec(t, ctx, w.db, "CALL "+deleteNotice+"('notice')")
	checkWorkflowDeleteFixture(t, ctx, w.db, w.schema, true)
	var n int
	notice := w.Dialect().QualifyTable(w.schema, "CG_ZhaoBiaoGGInfo")
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+notice+` WHERE "GongGaoGuid"='notice'`).Scan(&n))
	require.Zero(t, n)
}

func checkXuguAutoMarkCount(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	user := xuguFixtureTable(t, w, "ExAmUsErLiSt", "ExamGuid UserGuid CoDe:INTEGER EndDate:TIMESTAMP ExamIsPass:INTEGER")
	exam := xuguFixtureTable(t, w, "Examlist", "EXAMGUID singlescore:INTEGER MultiScore:INTEGER judgescore:INTEGER")
	question := xuguFixtureTable(t, w, "examquestionlist", "examguid SubjectGuid IsCheck")
	result := xuguFixtureTable(t, w, "ExamResultList", "ExamGUID userguid SUBJECTGUID AnswerID")
	answer := xuguFixtureTable(t, w, "examanswer", "subjectguid ISRIGHT:INTEGER AnswerGuid")
	businessExec(t, ctx, w.db, "INSERT INTO "+user+" VALUES ('exam','user',4,NULL,9)")
	businessExec(t, ctx, w.db, "INSERT INTO "+exam+" VALUES ('exam',2,3,5)")
	businessExec(t, ctx, w.db, "INSERT INTO "+question+" VALUES ('exam','multi','1'),('exam','partial','1')")
	businessExec(t, ctx, w.db, "INSERT INTO "+result+" VALUES ('exam','user','multi','wrong;one;two'),('exam','user','partial','one')")
	businessExec(t, ctx, w.db, "INSERT INTO "+answer+" VALUES ('multi',1,'one'),('multi',1,'two'),('multi',0,'wrong'),('partial',1,'one'),('partial',1,'two')")
	call := w.Dialect().QualifyTable(w.schema, "automarkcount")
	businessExec(t, ctx, w.db, "CALL "+call+"('exam','user',7)")
	var code, status int
	var endDate sql.NullTime
	require.NoError(t, w.db.QueryRowContext(ctx, `SELECT "CoDe","ExamIsPass","EndDate" FROM `+user).Scan(&code, &status, &endDate))
	require.Equal(t, 7, code)
	require.Equal(t, 1, status)
	require.True(t, endDate.Valid)
}

func checkXuguProcurement(t *testing.T, w *XuguWriter) {
	ctx := t.Context()
	lot := xuguFixtureTable(t, w, "CG_BiaoDuanInfo", "BiaoDuanGuid IsWeiZBRTuiBZJ:INTEGER WeiZBRTuiBZJDate:TIMESTAMP")
	link := xuguFixtureTable(t, w, "cg_zbgsandbd", "GongGaoGuid BiaoDuanGuid")
	award := xuguFixtureTable(t, w, "CG_ZhongBiaoDetail", "BiaoDuanGuid DanWeiGuid")
	bidder := xuguFixtureTable(t, w, "CG_TouBiaoDanWei", "BiaoDuanGuid DanWeiGuid IsZhongBiao:INTEGER BZJIsBack")
	businessExec(t, ctx, w.db, "INSERT INTO "+lot+" VALUES ('a',0,NULL),('b',0,NULL)")
	businessExec(t, ctx, w.db, "INSERT INTO "+link+" VALUES ('notice','a'),('other','b')")
	businessExec(t, ctx, w.db, "INSERT INTO "+award+" VALUES ('a','one'),('a','two'),('b','one')")
	businessExec(t, ctx, w.db, "INSERT INTO "+bidder+" VALUES ('a','one',0,'0'),('a','two',0,'0'),('a','loser',0,'0'),('b','loser',0,'0')")
	name := w.Dialect().QualifyTable(w.schema, "proc_cg_afterzbgs")
	query := `SELECT COUNT(*) FROM ` + bidder + ` WHERE "IsZhongBiao"=1 OR "BZJIsBack"='1'`
	tx, err := w.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "CALL "+name+"('notice')")
	require.NoError(t, err)
	var changed int
	require.NoError(t, tx.QueryRowContext(ctx, query).Scan(&changed))
	require.Equal(t, 3, changed)
	require.NoError(t, tx.Rollback())
	require.NoError(t, w.db.QueryRowContext(context.Background(), query).Scan(&changed))
	require.Zero(t, changed)
}
