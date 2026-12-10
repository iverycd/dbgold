package target

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestXuguCompatibilityFunctionsSQLIntegration(t *testing.T) {
	ctx := t.Context()
	w := newXuguRoutineIntegrationWriter(t, ctx)
	names := allCompatibilityRoutineNames()
	report, err := EnsureCompatibilityFunctions(ctx, w, CompatibilityRoutineNames{Functions: names.Functions})
	require.NoError(t, err)
	require.Equal(t, len(names.Functions), report.Created)
	q := func(name string) string { return w.Dialect().QualifyTable(w.schema, name) }
	query := func(call string) string {
		name, args, _ := strings.Cut(call, "(")
		return "SELECT " + q(name) + "(" + args + " FROM DUAL"
	}
	scalar := func(t *testing.T, db interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, call, want string) {
		t.Helper()
		var got sql.NullString
		if !assertXuguFunctionCall(t, db.QueryRowContext(ctx, query(call)), &got, call) {
			return
		}
		require.True(t, got.Valid, call)
		require.Equal(t, want, got.String, call)
	}
	t.Run("scalar", func(t *testing.T) {
		for _, c := range []struct{ call, want string }{
			{"fun_getpy('中国，X𠀀A')", "zgh"},
			{"convertguid('1234567890123456','aaaa')", "5678"},
			{"convertguidlist('1234567890123456','aaaa;tail')", "5678;tail"},
			{"inter_arry('甲,乙','甲,乙')", "1"},
			{"inter_arry('a,b','a,b')", "0"},
			{"sec_to_dhm(-90061)", "-1d -1h -1m "},
			{"stuff('abcabc',1,3,'x')", "xabc"},
			{"stuff(p_old=>'abcabc',p_start=>1,p_length=>3,p_replace=>'x')", "xx"},
			{"isnull(NULL,'默认')", "默认"},
			{"getchael(2,3)", "0.6667"},
			{"getwbsseg('1.2.Z',3)", "90"},
			{"getwbsseg('é',1)", "195"},
		} {
			t.Run(c.call, func(t *testing.T) { scalar(t, w.db, c.call, c.want) })
		}
		var ifKong time.Time
		require.NoError(t, w.db.QueryRowContext(ctx, query("ifkong('1999-12-31 23:59:59.5')")).Scan(&ifKong))
		require.Equal(t, "2000-01-01 00:00:00", ifKong.Format(time.DateTime))
		var first, next string
		require.NoError(t, w.db.QueryRowContext(ctx, query("get_uuid()")).Scan(&first))
		require.NoError(t, w.db.QueryRowContext(ctx, query("newid()")).Scan(&next))
		const uuid = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
		require.Regexp(t, uuid, first)
		// Native Xugu NEWID wins positional resolution and emits uppercase hex.
		require.Regexp(t, "(?i)"+uuid, next)
		newIDIndex := slices.IndexFunc(report.Items, func(item CompatibilityFunctionResult) bool {
			return item.Name == "newid"
		})
		require.NotEqual(t, -1, newIDIndex)
		require.Contains(t, report.Items[newIDIndex].DDL, "CREATE FUNCTION "+q("newid")+"()")
		require.NotEqual(t, first, next)
		conn, err := w.db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
		var value sql.NullInt64
		require.NoError(t, conn.QueryRowContext(ctx, query("getrowid()")).Scan(&value))
		require.False(t, value.Valid)
		_, err = conn.ExecContext(ctx, "SET @dbgold_getrowid=7")
		require.NoError(t, err)
		scalar(t, conn, "getrowid()", "8")
		scalar(t, conn, "getrowid()", "9")
		var date string
		require.NoError(t, w.db.QueryRowContext(ctx, "SELECT CAST("+q("getdate")+"() AS VARCHAR) FROM DUAL").Scan(&date))
		require.Regexp(t, `^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d$`, date)
	})

	t.Run("late_bound_tables_and_views", func(t *testing.T) {
		var out int
		require.ErrorContains(t, w.db.QueryRowContext(ctx, query("getscore('x')")).Scan(&out), "view_infomain")
		items := xuguFixtureTable(t, w, "Code_Items", "ItemID:INTEGER")
		businessExec(t, ctx, w.db, "INSERT INTO "+items+" VALUES (3),(4),(6)")
		scalar(t, w.db, "auto_increase_itemid()", "5")
		scalar(t, w.db, "count_rows('Code_Items')", "3")
		scalar(t, w.db, "fgettablecolsname('code_items')", "ItemID")
		users := xuguFixtureTable(t, w, "Frame_User", "UserGuid")
		businessExec(t, ctx, w.db, "INSERT INTO "+users+" VALUES ('alice'),('bob')")
		scalar(t, w.db, "selectallusercount()", "mysql count :2")
		ou := xuguFixtureTable(t, w, "Frame_OU", "OUGuid ParentOUGuid")
		businessExec(t, ctx, w.db, "INSERT INTO "+ou+" VALUES ('a',NULL),('b','a'),('c','b')")
		scalar(t, w.db, "getchildoulist('a,b')", "a,b,c")
		businessExec(t, ctx, w.db, "INSERT INTO "+ou+" VALUES ('a','c')")
		require.ErrorContains(t, w.db.QueryRowContext(ctx, query("getchildoulist('a')")).Scan(&out), "cycle")
		source := xuguFixtureTable(t, w, "InfoRows", "InfoID Score:INTEGER CategoryNum InfoStatusCode:INTEGER PubInWebDate:DATETIME UserGuid OUGuid")
		businessExec(t, ctx, w.db, "INSERT INTO "+source+" VALUES ('x',3,'cat',1,'2024-01-02 12:00:00','u','ou'),('x',7,'cat',1,'2024-01-03 12:00:00','u','ou'),('other',40,'other',1,'2024-01-02 12:00:00','u2','ou')")
		businessExec(t, ctx, w.db, "CREATE VIEW "+q("View_InfoMain")+" AS SELECT * FROM "+source)
		scalar(t, w.db, "getscore('x')", "7")
		scalar(t, w.db, "getcategoryinfopubcount('cat',1,CAST('2024-01-01' AS DATETIME),CAST('2024-01-04' AS DATETIME))", "2")
		info := xuguFixtureTable(t, w, "WebDB_Information", "InfoID UserGuid PubInWebDate:DATETIME")
		businessExec(t, ctx, w.db, "INSERT INTO "+info+" VALUES ('x','u','2024-01-02 12:00:00'),('x','u','2024-01-03 12:00:00')")
		scalar(t, w.db, "getcategoryscore('u',DATE '2024-01-01',DATE '2024-01-04')", "14")
		extra := xuguFixtureTable(t, w, "WebDB_PA_Score", "Score:INTEGER UserGuid PostDate:DATETIME")
		businessExec(t, ctx, w.db, "INSERT INTO "+extra+" VALUES (11,'u','2024-01-02 12:00:00'),(60,'other','2024-01-02 12:00:00')")
		scalar(t, w.db, "getextrascore('u',DATE '2024-01-01',DATE '2024-01-04')", "11")
		scalar(t, w.db, "getpainfocount('u','ou','cat',1,1,CAST('2024-01-01' AS DATETIME),CAST('2024-01-04' AS DATETIME),NULL,NULL)", "0")
		scalar(t, w.db, "getpainfocount('u','ou','cat',0,1,CAST('2024-01-01' AS DATETIME),CAST('2024-01-04' AS DATETIME),NULL,NULL)", "2")
	})
	t.Run("bid_scoring", func(t *testing.T) {
		tech := xuguFixtureTable(t, w, "PingBiao_TechLastMark", "BiaoDuanGuid DanWeiGuid PingFenType PingWeiMarkResult:NUMERIC(18,4)")
		businessExec(t, ctx, w.db, "INSERT INTO "+tech+` VALUES ('lot','bid','type',10),('lot','bid','type',10),('lot','bid','type',10),('lot','bid','type',20),('lot','bid','type',NULL),('lot','other','type',100)`)
		eval := xuguFixtureTable(t, w, "PingBiao_Eval_LastMark", "BiaoDuanGuid DanWeiGuid TechMark:NUMERIC(18,4)")
		businessExec(t, ctx, w.db, "INSERT INTO "+eval+` VALUES ('lot','bid',32.675),('lot','other',12)`)
		mark := xuguFixtureTable(t, w, "PingBiao_PW_Mark", "BiaoDuanGuid DanWeiGuid PFdtype PingWeiGuid PingWeiMark:NUMERIC(18,4)")
		businessExec(t, ctx, w.db, "INSERT INTO "+mark+` VALUES ('lot','bid','type','a',20),('lot','bid','type','a',20),('lot','bid','type','b',15),('lot','bid','type','c',15),('lot','bid','type','d',NULL),('lot','bid','type','e',NULL),('lot','bid','other','a',200)`)
		price := xuguFixtureTable(t, w, "PingBiao_Eval_DXGCFX", "BiaoDuanGuid DanWeiGCNo MC JE:NUMERIC(18,4)")
		businessExec(t, ctx, w.db, "INSERT INTO "+price+` VALUES ('lot','gc','item',10),('lot','gc','item',10),('lot','gc','item',20),('lot','gc','item',30),('lot','gc','only',40),('lot','other','item',15)`)
		config := xuguFixtureTable(t, w, "PingBiao_PWDFSZ", `BiaoDuanGuid
 pianli_df_y:NUMERIC(18,4) pianli_df_s_l:NUMERIC(18,4) pianli_df_x_l:NUMERIC(18,4) pianli_df_s_z:NUMERIC(18,4) pianli_df_x_z:NUMERIC(18,4) pianli_df_c:NUMERIC(18,4)
 pianli_df_df_y:INTEGER pianli_df_df_l:INTEGER pianli_df_df_z:INTEGER pianli_df_df_c:INTEGER
 pianli_pm_y:NUMERIC(18,4) pianli_pm_s_l:NUMERIC(18,4) pianli_pm_x_l:NUMERIC(18,4) pianli_pm_s_z:NUMERIC(18,4) pianli_pm_x_z:NUMERIC(18,4) pianli_pm_c:NUMERIC(18,4)
 pianli_pm_df_y:INTEGER pianli_pm_df_l:INTEGER pianli_pm_df_z:INTEGER pianli_pm_df_c:INTEGER`)
		businessExec(t, ctx, w.db, "INSERT INTO "+config+` VALUES ('lot',10,10,20,20,30,35,100,90,80,60,1,1,2,2,3,3.5,10,9,8,6)`)
		for _, c := range []struct {
			call string
			want float64
		}{
			{"getavg_pwdf('lot','bid','type')", 12.50},
			{"getavg_pwdf2('lot','bid','ignored')", 32.68},
			{"getavg_pwdf3('lot','bid','type',3)", 23.33},
			{"getavg_pwdf4('lot','bid','type','a')", 40.00},
			{"getavg_pwpm('lot','bid','type')", 1.60},
			{"getavg_pwpm2('lot','bid','type')", 2.80},
			{"getcidxgcje('lot','gc','item')", 20},
			{"getcidxgcje('lot','gc','only')", 40},
			{"getpingweidfkhjg('lot',0.0999)", 100},
			{"getpingweidfkhjg('lot',0.10)", 90},
			{"getpingweipmkhjg('lot',2)", 8},
		} {
			t.Run(c.call, func(t *testing.T) {
				var actual sql.NullFloat64
				require.NoError(t, w.db.QueryRowContext(ctx, query(c.call)).Scan(&actual))
				require.True(t, actual.Valid)
				require.InDelta(t, c.want, actual.Float64, 0.001)
			})
		}
		scalar(t, w.db, "getpingweidfkhjieguo('lot',0.20)", "中")
		scalar(t, w.db, "getpingweipmkhjieguo('lot',3.5)", "差")
		var out sql.NullFloat64
		require.NoError(t, w.db.QueryRowContext(ctx, query("getavg_pwdf2('lot','missing','type')")).Scan(&out))
		require.False(t, out.Valid)
		require.Error(t, w.db.QueryRowContext(ctx, query("getavg_pwdf3('lot','bid','type',0)")).Scan(&out))
		businessExec(t, ctx, w.db, "INSERT INTO "+eval+` VALUES ('lot','bid',15)`)
		require.Error(t, w.db.QueryRowContext(ctx, query("getavg_pwdf2('lot','bid','type')")).Scan(&out))
	})
	t.Run("qingdan_session_results", func(t *testing.T) {
		items := xuguFixtureTable(t, w, "PingBiao_TB_QingDanItem", `BiaoDuanGuid QingDanNo DanWeiGuid DanWeiGCNo
 LaborUnitPrice:NUMERIC(18,4) MaterialUnitPrice:NUMERIC(18,4) MachineUnitPrice:NUMERIC(18,4) OverheadUnitPrice:NUMERIC(18,4) Profit:NUMERIC(18,4)
 LaborUnitPrice_OK:NUMERIC(18,4) MaterialUnitPrice_OK:NUMERIC(18,4) MachineUnitPrice_OK:NUMERIC(18,4) OverheadUnitPrice_OK:NUMERIC(18,4) Profit_OK:NUMERIC(18,4)`)
		businessExec(t, ctx, w.db, "INSERT INTO "+items+` VALUES
 ('lot','qd','bid','gc',1,2,3,4,5,10,20,30,40,50),
 ('lot','qd','bid','gc',1,2,3,4,5,10,20,30,40,50),
 ('lot','qd','peer','gc',2,4,6,8,10,16,26,36,46,56),
 ('lot','qd','excluded','gc',9,9,9,9,9,99,99,99,99,99),
 ('lot','qd','bid','other',9,9,9,9,9,99,99,99,99,99)`)
		bids := xuguFixtureTable(t, w, "PingBiao_KaiBiaoTouBiao", "BiaoDuanGuid DanWeiGuid IsCalculated:INTEGER")
		businessExec(t, ctx, w.db, "INSERT INTO "+bids+` VALUES ('lot','bid',1),('lot','peer',1),('lot','excluded',0)`)
		conn, err := w.db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
		for range 2 {
			var code int
			require.NoError(t, conn.QueryRowContext(ctx, query("getqingdanrcjgl('lot','qd','bid','gc')")).Scan(&code))
			require.Zero(t, code)
		}
		var n int
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q("tmp_table")).Scan(&n))
		require.Equal(t, 5, n)
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q("tmp_table2")).Scan(&n))
		require.Equal(t, 4, n)
		var value, average float64
		require.NoError(t, conn.QueryRowContext(ctx, `SELECT unitprice,avg_value FROM `+q("tmp_table")+" WHERE orderno=1").Scan(&value, &average))
		require.InDelta(t, 1, value, 0.001)
		require.InDelta(t, 12, average, 0.001)
		other, err := w.db.Conn(ctx)
		require.NoError(t, err)
		defer other.Close()
		require.Error(t, other.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q("tmp_table")).Scan(&n))
		_, err = other.ExecContext(ctx, "CREATE TABLE "+q("tmp_table")+"(marker INTEGER)")
		require.NoError(t, err)
		_, err = other.ExecContext(ctx, "INSERT INTO "+q("tmp_table")+" VALUES (42)")
		require.NoError(t, err)
		require.ErrorContains(t, other.QueryRowContext(ctx, query("getqingdanrcjgl('lot','qd','bid','gc')")).Scan(&n), "persistent object conflicts")
		require.NoError(t, other.QueryRowContext(ctx, "SELECT marker FROM "+q("tmp_table")).Scan(&n))
		require.Equal(t, 42, n)
	})

}

func assertXuguFunctionCall(t *testing.T, row *sql.Row, dest any, call string) bool {
	t.Helper()
	if err := row.Scan(dest); err != nil {
		t.Errorf("%s: %v", call, err)
		return false
	}
	return true
}
