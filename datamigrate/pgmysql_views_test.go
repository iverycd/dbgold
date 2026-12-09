package datamigrate

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/pingcap/tidb/pkg/parser"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
	"github.com/stretchr/testify/require"
)

func pgViewTestColumns(names string) []source.ColumnInfo {
	var cols []source.ColumnInfo
	for _, name := range strings.Fields(names) {
		c := source.ColumnInfo{Name: name, DataType: "varchar", Length: 100}
		if strings.EqualFold(name, "row_id") {
			c.DataType = "int8"
		}
		if name == "disabled" {
			c.DataType, c.Length = "bit", 1
		}
		cols = append(cols, c)
	}
	return cols
}

// SQL is supplied from the failing Vastbase preflight. GUID columns in this
// fixture are VARCHAR; production uses catalog types and rejects unsafe casts.
func TestVastbaseViewDefinitions(t *testing.T) {
	relations := map[string][]source.ColumnInfo{}
	for table, names := range map[string]string{
		"frame_authority_expression": "appguid rowguid expressiontype rightlevel expressionname",
		"frame_auth_exp_resource":    "expressionguid operationguid datainsguid",
		"frame_auth_opt":             "rowguid operationname",
		"frame_auth_opt_resource":    "rowguid operationguid resourcetype rangetype resourcerange expression",
		"frame_ou":                   "ouguid oucode ouname oushortname ordernumber description address postalcode tel baseouguid issubwebflow parentouguid oucodelevel updatetime haschildou haschilduser",
		"frame_ou_extendinfo":        "ouguid isindependence",
		"frame_user":                 "userguid loginid password ouguid displayname isenabled title leaderguid ordernumber telephoneoffice mobile email description telephonehome fax allowuseemail sex oucodelevel updatetime row_id issyncthirdparty",
		"frame_user_extendinfo":      "userguid birthday shortmobile usbkey ntx_extnumber qqnumber msnnumber postaladdress postalcode carnum",
		"mem_user":                   "userguid loginid password ouguid displayname isenabled status usertype legalusertype baseuserguid ordernumber telephoneoffice mobile email description telephonehome fax enterpriseguid sex updatetime",
		"mem_ou":                     "ouguid ouname oushortname parentouguid oucodelevel oucodefull",
		"mem_user_extendinfo":        "userguid birthday shortmobile usbkey qqnumber msnnumber postaladdress postalcode cardtype cardnum carnum",
		"mem_user_relation":          "userguid relateuserguid relatetype",
		"portal_item":                "rowguid initrow initcol rowspan colspan belongportalguid title url disabled",
		"portal_myitem":              "rowguid userguid portaletguid itemcol itemrow rowspan colspan disabled",
		"frame_user_secondou":        "userguid ouguid title userordernumber tel row_id",
		"personal_portal_element":    "ptrowguid isdisable userguid elementlocation",
		"app_element":                "elementname elementurl rowguid isdisable",
		"app_portal_element":         "elementguid rowguid elementlocation belongportalguid",
	} {
		relations[table] = pgViewTestColumns(names)
	}
	for _, tc := range []struct {
		name, outputs string
		deps          int
		want          string
	}{
		{"frame_auth_metadata", "operationguid resourceguid appGuid expressionguid expressiontype datainsguid rightlevel expressionname operationname resourcetype rangetype resourcerange expression", 4, "`er`.`expressionguid` = `e`.`rowguid`"},
		{"view_frame_ou", "Ouguid Oucode Ouname Oushortname Ordernumber Description Address Postalcode Tel Baseouguid Issubwebflow Parentouguid Oucodelevel Updatetime Haschildou Haschilduser Isindependence", 2, " CROSS JOIN "},
		{"view_frame_user_secondou", "UserGuid LoginID password OUGuid DisplayName IsEnabled Title LeaderGuid OrderNumber TelephoneOffice Mobile Email Description TelephoneHome Fax AllowUseEmail Sex OUCodeLevel UpDateTime Row_id", 3, "CAST((`a`.`row_id` + 1000000000) AS SIGNED)"},
		{"view_personal_element", "elementname elementurl elementguid elementdisable ptrowguid isdisable userguid initlocation userlocation belongportalguid", 3, "`a`.`ptrowguid` = `c`.`rowguid`"},
		{"view_frame_user_java", "userguid loginid password ouguid displayname isenabled title leaderguid ordernumber telephoneoffice mobile email description telephonehome fax allowuseemail sex updatetime issyncthirdparty birthday shortmobile usbkey ntx_extnumber qqnumber msnnumber postaladdress postalcode carnum ouname oushortname parentouguid oucodelevel", 3, "SELECT DISTINCT "},
		{"view_mem_user_java", "UserGuid LoginID password OUGuid DisplayName IsEnabled status UserType legalUserType baseuserguid OrderNumber TelephoneOffice Mobile Email Description TelephoneHome Fax enterpriseGuid Sex UpDateTime birthday Shortmobile Usbkey Qqnumber Msnnumber Postaladdress Postalcode CardType cardNum carnum Ouname Oushortname Parentouguid Oucodelevel OucodeFull", 4, "COALESCE(`memuserrelation`.`relateuserguid`, `memuser`.`userguid`) AS `userguid`"},
		{"view_portal_myitem", "myrowguid userguid initrow initcol rowspan colspan belongportalguid title rowguid itemcol itemrow itemrowspan itemcolspan disabled url", 2, "WHERE (`portal_item`.`disabled` = b'0')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, err := os.ReadFile("testdata/pgmysql_views/" + tc.name + ".sql")
			if err != nil {
				t.Fatal(err)
			}
			v := source.ViewInfo{ViewName: tc.name, Definition: string(def), Columns: pgViewTestColumns(tc.outputs)}
			got, deps, err := translatePGView(v, "njjwgch_djg_basedata_4_0_kf", "target", relations, strings.ToLower, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(deps) != tc.deps || !strings.Contains(got, tc.want) || strings.Contains(got, "::") || strings.Contains(got, "njjwgch_djg_basedata_4_0_kf") {
				t.Fatalf("sql=%s deps=%v", got, deps)
			}
			if tc.name == "view_frame_user_secondou" && (!strings.Contains(got, " UNION SELECT ") || strings.Contains(got, "UNION ALL")) {
				t.Fatal("UNION deduplication changed")
			}
			if tc.name == "view_personal_element" && !strings.Contains(got, "AS `b`) INNER JOIN") {
				t.Fatal("CROSS JOIN grouping changed")
			}
			if _, err := parser.New().ParseOneStmt("CREATE VIEW `target`.`"+tc.name+"` AS "+got, "utf8mb4", "utf8mb4_bin"); err != nil {
				t.Fatalf("invalid MySQL syntax: %v\n%s", err, got)
			}
		})
	}
}

func TestPGViewCastsAndUnionBoundaries(t *testing.T) {
	relations := map[string][]source.ColumnInfo{"t": {
		{Name: "id", DataType: "int8"}, {Name: "s", DataType: "varchar", Length: 20}, {Name: "padded", DataType: "bpchar", Length: 20}, {Name: "at", DataType: "timestamp"},
	}}
	for _, tc := range []struct{ def, typ, contains string }{
		{`SELECT s::text AS value FROM t`, "varchar", "`t`.`s` AS `value`"},
		{`SELECT (padded)::text AS value FROM t`, "varchar", "RTRIM(`t`.`padded`)"},
		{`SELECT id FROM t UNION ALL SELECT id + 1000000000 FROM t;`, "int8", " UNION ALL SELECT "},
		{`SELECT id FROM t UNION DISTINCT SELECT (1000000000 + id) FROM t`, "int8", " UNION DISTINCT SELECT "},
		{`SELECT 'UNION FROM ::text' FROM t`, "varchar", "'UNION FROM ::text'"},
		{`SELECT DISTINCT s FROM t`, "varchar", "SELECT DISTINCT `t`.`s`"},
		{`SELECT ALL s FROM t`, "varchar", "SELECT ALL `t`.`s`"},
		{`SELECT DISTINCT id FROM t UNION ALL SELECT DISTINCT id FROM t`, "int8", " UNION ALL SELECT DISTINCT "},
	} {
		v := source.ViewInfo{Definition: tc.def, Columns: []source.ColumnInfo{{Name: "value", DataType: tc.typ, Length: 20}}}
		got, _, err := translatePGView(v, "public", "target", relations, strings.ToLower, false)
		if err != nil || !strings.Contains(got, tc.contains) {
			t.Fatalf("%s: %s %v", tc.def, got, err)
		}
	}
	for _, def := range []string{
		`SELECT id::text FROM t`, `SELECT at::text FROM t`, `SELECT s::varchar(2) FROM t`,
		`SELECT (s = 'x')::text FROM t`, `SELECT id + 0.5 FROM t`, `SELECT id + s FROM t`, `SELECT 1 + s FROM t`, `SELECT id + 9223372036854775808 FROM t`,
		`SELECT id FROM t UNION SELECT id, s FROM t`, `SELECT id FROM t UNION`,
		`SELECT id FROM t UNION SELECT id FROM missing`, `SELECT id FROM t UNION SELECT id FROM other.t`,
		`SELECT id FROM t UNION SELECT id FROM t ORDER BY id`, `SELECT id FROM t; DROP TABLE t`,
		`SELECT a.id FROM t a CROSS JOIN t b ON a.id=b.id`,
		`SELECT DISTINCT ON (s) id FROM t`,
	} {
		v := source.ViewInfo{Definition: def, Columns: []source.ColumnInfo{{Name: "value", DataType: "int8"}}}
		if got, _, err := translatePGView(v, "public", "target", relations, strings.ToLower, false); err == nil {
			t.Fatalf("unsafe SQL accepted: %s -> %s", def, got)
		}
	}
}

func TestPGViewTextCoalesce(t *testing.T) {
	relations := map[string][]source.ColumnInfo{"t": {
		{Name: "s", DataType: "varchar", Length: 40}, {Name: "fallback", DataType: "text"}, {Name: "n", DataType: "int4"},
	}}
	for _, tc := range []struct{ expr, want string }{
		{`COALESCE(s::text, fallback::text)`, "COALESCE(`t`.`s`, `t`.`fallback`)"},
		{`COALESCE(s, NULL, ''::text, fallback)`, "COALESCE(`t`.`s`, NULL, '', `t`.`fallback`)"},
		{`COALESCE(s, COALESCE(fallback, 'none'))`, "COALESCE(`t`.`s`, COALESCE(`t`.`fallback`, 'none'))"},
		{`COALESCE(NULL, NULL)`, "COALESCE(NULL, NULL)"},
		{`COALESCE(s)`, "`t`.`s`"},
	} {
		v := source.ViewInfo{Definition: "SELECT " + tc.expr + " AS value FROM t", Columns: []source.ColumnInfo{{Name: "value", DataType: "text"}}}
		got, _, err := translatePGView(v, "public", "dst", relations, strings.ToLower, false)
		if err != nil || !strings.HasPrefix(got, "SELECT "+tc.want+" AS `value`") {
			t.Fatalf("%s: %s %v", tc.expr, got, err)
		}
		if _, err := parser.New().ParseOneStmt(got, "utf8mb4", "utf8mb4_bin"); err != nil {
			t.Fatal(err)
		}
	}
	for _, expr := range []string{`COALESCE()`, `COALESCE(s,)`, `COALESCE(s, 1)`, `COALESCE(s, n)`, `COALESCE(s, now())`, `COALESCE(s = 'x', fallback)`, `COALESCE(s, n::text)`, `COALESCE(s, fallback)::integer`} {
		v := source.ViewInfo{Definition: "SELECT " + expr + " FROM t", Columns: []source.ColumnInfo{{Name: "value", DataType: "text"}}}
		if got, _, err := translatePGView(v, "public", "dst", relations, strings.ToLower, false); err == nil {
			t.Fatalf("accepted unsafe expression %s: %s", expr, got)
		}
	}
}

func TestPGViewBitPredicates(t *testing.T) {
	relations := map[string][]source.ColumnInfo{"t": {
		{Name: "id", DataType: "int8"}, {Name: "disabled", DataType: "bit", Length: 1},
		{Name: "flags", DataType: "bit", Length: 8}, {Name: "wide", DataType: "bit", Length: 64},
	}}
	for _, predicate := range []string{`disabled = B'0'::"bit"`, `B'1'::bit = disabled`, `disabled <> B'1' AND id = 1`, `disabled IS NULL OR disabled = B'0'`, `flags = B'00110001'::bit(8)`, `wide = B'` + strings.Repeat("1", 64) + `'::bit(64)`} {
		v := source.ViewInfo{Definition: "SELECT id FROM t WHERE " + predicate, Columns: []source.ColumnInfo{{Name: "id", DataType: "int8"}}}
		got, _, err := translatePGView(v, "public", "dst", relations, strings.ToLower, false)
		if err != nil {
			t.Fatalf("%s: %v", predicate, err)
		}
		if _, err := parser.New().ParseOneStmt(got, "utf8mb4", "utf8mb4_bin"); err != nil {
			t.Fatal(err)
		}
	}
	for _, predicate := range []string{`flags = B'1'`, `disabled = B'01'`, `disabled = flags`, `id = B'0'`, `disabled = 0`, `disabled = B'2'`, `disabled = B'01'::bit`, `disabled = B'1'::bit(8)`, `disabled = B'0'::integer`, `disabled = B''`, `disabled = B'` + strings.Repeat("0", 65) + `'`} {
		v := source.ViewInfo{Definition: "SELECT id FROM t WHERE " + predicate, Columns: []source.ColumnInfo{{Name: "id", DataType: "int8"}}}
		if got, _, err := translatePGView(v, "public", "dst", relations, strings.ToLower, false); err == nil {
			t.Fatalf("accepted unsafe predicate %s: %s", predicate, got)
		}
	}
}

func TestKingbaseMySQLViewPreservesCatalogCase(t *testing.T) {
	relations := map[string][]source.ColumnInfo{
		"Source": {{Name: "RowGuid", DataType: "varchar"}, {Name: "Disabled", DataType: "bit", Length: 1}},
		"Other":  {{Name: "ROWGUID", DataType: "varchar"}},
	}
	view := source.ViewInfo{
		Definition: `SELECT A.RowGuid FROM MySchema.Source A JOIN MySchema.Other B ON A.RowGuid::text=B."ROWGUID"::text WHERE A.Disabled::integer=0`,
		Columns:    []source.ColumnInfo{{Name: "RowGuid", DataType: "varchar"}},
	}
	sql, deps, err := translatePGView(view, "MySchema", "dst", relations, strings.ToLower, true)
	require.NoError(t, err)
	require.Equal(t, []string{"Source", "Other"}, deps)
	require.Contains(t, sql, "`a`.`rowguid` = `b`.`rowguid`")
	require.Contains(t, sql, "CAST(`a`.`disabled` AS UNSIGNED) = 0")
	_, err = parser.New().ParseOneStmt(sql, "utf8mb4", "utf8mb4_bin")
	require.NoError(t, err)
	_, _, err = translatePGView(view, "MySchema", "dst", relations, strings.ToLower, false)
	require.Error(t, err)

	relations["Source"][1].Length = 2
	_, _, err = translatePGView(view, "MySchema", "dst", relations, strings.ToLower, true)
	require.ErrorContains(t, err, "BIT(1)")
}

func TestPGMySQLViewRepairUsesPreflightStatements(t *testing.T) {
	const raw = "SELECT pg_catalog.unsupported(id) FROM src"
	const sql = "CREATE OR REPLACE VIEW `dst`.`ready` AS SELECT 1 AS `id`"
	p := &PGMySQLPreflight{
		Target:   target.MySQLProfile{Database: "dst"},
		CanStart: true,
		snapshot: &source.PGSnapshot{Views: []source.ViewInfo{{ViewName: "manual", Definition: raw}, {ViewName: "ready", Definition: "SELECT 1 AS id"}}},
		Objects:  []PlannedObject{{Object: ObjectRef{Kind: "view", Name: "ready"}, Target: "ready", Stage: "view", Statements: []dialect.Statement{{SQL: sql}}}},
		blocked:  map[ObjectRef]error{{Kind: "view", Name: "manual"}: errors.New("function translation unavailable")},
	}
	m, _ := newTestMigrator(newOscarFixture(), &recordingOscarWriter{})
	m.repairs = &repairRecorder{}
	category := newCategoryReport()
	require.NoError(t, m.recordPGMySQLViewPlan(p, &category))
	require.Equal(t, 1, category.Failed)
	require.Equal(t, raw, category.Items[0].SourceDDL)
	require.Len(t, m.repairs.objects, 2)
	manual, ready := m.repairs.objects[0], m.repairs.objects[1]
	require.True(t, manual.CanEditDDL())
	require.Empty(t, manual.Units)
	require.Equal(t, raw, manual.SourceDDL)
	require.Len(t, ready.Units, 1)
	require.Equal(t, sql, ready.Units[0].OriginalSQL)
}

func TestPGMySQLUnreadableCatalogViewHasEditableFailure(t *testing.T) {
	const reason = "视图定义不可读取"
	m, _ := newTestMigrator(newOscarFixture(), &recordingOscarWriter{})
	m.cfg.ViewNames = []string{"HiddenView"}
	m.repairs = &repairRecorder{}
	p := &PGMySQLPreflight{
		Target: target.MySQLProfile{Database: "dst"}, viewOnly: true,
		snapshot: &source.PGSnapshot{
			Views:   []source.ViewInfo{{ViewName: "HiddenView", Unsupported: reason}},
			Objects: []source.PGObject{{Kind: "view", Name: "视图元数据", Reason: "permission denied"}},
		},
	}
	m.planPGViews(p, nil, nil, func(string, string, string) {})
	p.finish()
	require.False(t, p.CanStart)
	category := newCategoryReport()
	require.NoError(t, m.recordPGMySQLViewPlan(p, &category))
	require.Len(t, category.Items, 1)
	require.Equal(t, reason, category.Items[0].Error)
	require.Len(t, m.repairs.objects, 1)
	item := m.repairs.objects[0]
	require.Equal(t, "HiddenView", item.SourceName)
	require.True(t, item.CanEditDDL())
	require.Empty(t, item.Units)
	require.Empty(t, item.SourceDDL)
}

func TestPGMySQLSelectedViewMappedToExistingTableIsBlocked(t *testing.T) {
	const sourceName = "MixedView"
	const targetName = "mixedview"
	const definition = "SELECT id FROM base"
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	table := pgPartialTable("base", "int4")
	reader := &pgPlanReader{snapshot: &source.PGSnapshot{
		Profile: source.PGProfile{Schema: "public"},
		Tables:  []source.PGTable{table},
		Views:   []source.ViewInfo{{ViewName: sourceName, Definition: definition, Columns: table.Info.Columns}},
	}}
	writer := &pgPlanWriter{db: db}
	m := NewMigrator(reader, writer, &Job{LogCh: make(chan string, 32)}, Config{Mode: "all", ViewNames: []string{sourceName}, LowerCaseNames: true})
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WithArgs("target").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`SELECT ENGINE,TABLE_TYPE,ROW_FORMAT`).WithArgs("target", "base").WillReturnRows(sqlmock.NewRows([]string{"engine", "kind", "format"}).AddRow("InnoDB", "BASE TABLE", "Dynamic"))
	mock.ExpectQuery(`SELECT COLUMN_NAME,COLUMN_TYPE,IS_NULLABLE,EXTRA,COLLATION_NAME,COLUMN_DEFAULT,GENERATION_EXPRESSION`).WithArgs("target", "base").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "nullable", "extra", "collation", "default", "generated"}).AddRow("id", "int", "YES", "", nil, nil, nil))
	mock.ExpectQuery(`SELECT INDEX_NAME,COLUMN_NAME,NON_UNIQUE`).WithArgs("target", "base").WillReturnRows(sqlmock.NewRows([]string{"name", "column", "unique", "prefix", "method"}))
	mock.ExpectQuery(`SELECT TABLE_TYPE FROM information_schema.TABLES`).WithArgs("target", targetName).WillReturnRows(sqlmock.NewRows([]string{"kind"}).AddRow("BASE TABLE"))

	report, results := m.RunSelectedViews(context.Background())

	require.Zero(t, writer.mutations)
	require.True(t, report.HasFailures())
	require.False(t, report.Preflight.CanStart)
	require.Len(t, report.Preflight.Issues, 1)
	require.Equal(t, ObjectRef{Kind: "view", Name: sourceName}, report.Preflight.Issues[0].Object)
	require.Equal(t, 1, report.Views.Failed)
	require.Len(t, results, 1)
	require.Equal(t, sourceName, results[0].SourceName)
	require.Equal(t, targetName, results[0].TargetName)
	require.Equal(t, "preflight", results[0].Stage)
	require.Contains(t, results[0].Error, "目标同名对象不是视图")
	require.Equal(t, definition, results[0].SourceDDL)
	require.NoError(t, mock.ExpectationsWereMet())
}
