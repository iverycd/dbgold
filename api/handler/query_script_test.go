package handler

import (
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/require"
)

func TestWorksheetScriptDialects(t *testing.T) {
	tests := []struct {
		db, text string
		lines    []int
	}{
		{"mysql", "-- lead\nDELIMITER $$\nCREATE PROCEDURE p() BEGIN SELECT 'v;'; SELECT 2; END$$\nDELIMITER ;\nCALL p();", []int{3, 5}},
		{"postgres", "select ';';\nDO $body$ BEGIN PERFORM 'a;b'; END $body$;\nselect 3;", []int{1, 2, 3}},
		{"oracle", "CREATE OR REPLACE PROCEDURE p AS\nBEGIN\n NULL;\nEND;\n/\nSELECT q'[a;b]' FROM dual;", []int{1, 6}},
		{"dameng", "BEGIN\n NULL;\nEND;\n/\nSELECT 1;", []int{1, 5}},
		{"sqlserver", "DECLARE @x int=1;\nSELECT @x AS [a;b];\nGO -- run\nSELECT 'not\nGO\na batch';\nGO", []int{1, 4}},
	}
	for _, tt := range tests {
		t.Run(tt.db, func(t *testing.T) {
			bs, err := splitQueryScript(tt.text, tt.db)
			require.NoError(t, err)
			require.Len(t, bs, len(tt.lines))
			for i, b := range bs {
				require.Equal(t, tt.lines[i], b.line)
			}
		})
	}
	text := "SELECT '📚';\nSELECT 2;"
	b, err := queryBatches(text, "postgres", "current", len(utf16.Encode([]rune(text)))-1)
	require.NoError(t, err)
	require.Equal(t, "SELECT 2", b[0].text)
	_, err = splitQueryScript("select 1;\nselect '", "postgres")
	require.ErrorContains(t, err, "第 2 行")
	b, err = splitQueryScript("SELECT 1\nDROP TABLE t;\nGO", "sqlserver")
	require.NoError(t, err)
	require.Equal(t, "dangerous", b[0].RiskLevel)
	b, err = splitQueryScript("SELECT 1;\n"+strings.Repeat(" ", 1000)+"DROP TABLE t;", "mysql")
	require.NoError(t, err)
	require.Equal(t, "dangerous", b[1].RiskLevel)
}

func TestWorksheetNativeProgramBoundaries(t *testing.T) {
	body := "CREATE FUNCTION app.f(v INT) RETURN INT AUTHID CURRENT_USER AS\n n INT;\nBEGIN\n IF v>0 THEN BEGIN n := CASE WHEN v=1 THEN 2 ELSE 3 END; END; END IF;\n RETURN n;\nEND;"
	for _, product := range []string{"xugu", "dameng", "oracle", "gaussdb", "vastbase", "gbase", "highgo", "kingbase", "seabox", "oscar"} {
		t.Run(product, func(t *testing.T) {
			for _, separator := range []string{"\n", "\n/\n"} {
				b, err := splitQueryScript(body+separator+"SELECT 2;", product)
				require.NoError(t, err)
				require.Len(t, b, 2)
				require.Equal(t, body, b[0].text)
				require.Equal(t, "dangerous", b[0].RiskLevel)
			}
		})
	}
	for _, product := range []string{"postgres", "vastbase"} {
		text := "CREATE FUNCTION f() RETURNS INT AS $body$ BEGIN RETURN 2; END $body$ LANGUAGE plpgsql; SELECT 3;"
		b, err := splitQueryScript(text, product)
		require.NoError(t, err)
		require.Len(t, b, 2)
		text = "CREATE FUNCTION f() RETURNS INT LANGUAGE SQL BEGIN ATOMIC SELECT 1; END; SELECT 3;"
		b, err = splitQueryScript(text, product)
		require.NoError(t, err)
		require.Len(t, b, 2)
	}
	for _, product := range []string{"xugu", "gaussdb", "kingbase"} {
		b, err := splitQueryScript("DECLARE n INT; BEGIN n := 3; END;\n/\nSELECT 2;", product)
		require.NoError(t, err)
		require.Len(t, b, 2)
		b, err = splitQueryScript("DECLARE c CURSOR FOR SELECT 1; FETCH ALL FROM c;", product)
		require.NoError(t, err)
		require.Len(t, b, 2)
	}
	pkg := "CREATE OR REPLACE PACKAGE BODY p AS PROCEDURE f IS BEGIN NULL; END; PROCEDURE g IS BEGIN NULL; END; END p;"
	b, err := splitQueryScript(pkg+"\n/\nSELECT 1;", "oracle")
	require.NoError(t, err)
	require.Len(t, b, 2)
	require.Equal(t, pkg, b[0].text)
}

func TestWorksheetRiskAndResultKinds(t *testing.T) {
	for _, tc := range []struct {
		dialect, sql, kind, risk string
		rows                     bool
	}{
		{"postgres", "WITH q AS (SELECT 1) UPDATE t SET a=1", "update", "write", false},
		{"postgres", "WITH q AS (UPDATE t SET a=1 RETURNING a) UPDATE t SET a=2", "update", "write", false},
		{"postgres", "WITH q AS (UPDATE t SET a=1 RETURNING a) SELECT a FROM q", "select", "write", true},
		{"postgres", "WITH q AS (SELECT 1), r AS (SELECT * FROM q) DELETE FROM t RETURNING a", "delete", "write", true},
		{"postgres", "WITH q AS (SELECT 1) SELECT * INTO copied FROM q", "select", "dangerous", true},
		{"sqlserver", "SELECT 1; PRINT 'hello';", "select", "dangerous", true},
		{"sqlserver", "UPDATE t SET a=1;", "update", "write", false},
		{"sqlserver", "SELECT [update], 'drop' AS [alter]", "select", "readonly", true},
		{"mysql", "SELECT 源$update, \"copy\" FROM t", "select", "readonly", true},
		{"oracle", "BEGIN NULL; END;", "begin", "dangerous", false},
		{"gaussdb", "BEGIN WORK;", "begin", "write", false},
		{"postgres", "TABLE numbers", "table", "readonly", true},
		{"mysql", "WITH q AS (SELECT REPLACE(name,'a','b') FROM users) SELECT * FROM q", "select", "readonly", true},
		{"mysql", "SELECT INSERT(name,1,1,'X') FROM users", "select", "readonly", true},
		{"sqlserver", "SELECT @update AS [setting]", "select", "readonly", true},
		{"mysql", "START REPLICA", "start", "dangerous", false},
		{"mysql", "DELIMITER $$\nCREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END$$", "create", "dangerous", false},
		{"mysql", "DELIMITER $$\nSELECT 1; CREATE TABLE t(id INT)$$", "select", "dangerous", true},
		{"mysql", "SELECT 1 AS `trailing\\`;", "select", "readonly", true},
		{"oracle", "SELECT nq'[owner''s; text]' FROM dual;", "select", "readonly", true},
		{"postgres", "SELECT\u00a01;", "select", "readonly", true},
	} {
		t.Run(tc.dialect+"/"+tc.sql, func(t *testing.T) {
			b, err := splitQueryScript(tc.sql, tc.dialect)
			require.NoError(t, err)
			require.Len(t, b, 1)
			require.Equal(t, queryAnalysis{StatementType: tc.kind, RiskLevel: tc.risk, ReturnsRows: tc.rows}, b[0].queryAnalysis)
		})
	}
}

func TestWorksheetCursorIsolatesFinishedStatements(t *testing.T) {
	for _, tc := range []struct{ dialect, text, prefix, selected string }{
		{"postgres", "SELECT '😀';\nSELECT 2;\n SELECT 'unfinished", "SELECT '😀';\nSELECT", "SELECT 2"},
		{"postgres", "SELECT 1;\nSELECT 'unfinished", "SELECT 1;", "SELECT 1"},
		{"sqlserver", "SELECT [a;b] FROM t\nGO\nSELECT 'unfinished", "SELECT [a;b] FROM t\nG", "SELECT [a;b] FROM t"},
		{"mysql", "DELIMITER $$\nSELECT 1$$\nDELIMITER ;\nSELECT '", "DELIMITER $$\nSEL", "SELECT 1"},
	} {
		b, err := queryBatches(tc.text, tc.dialect, "current", len(utf16.Encode([]rune(tc.prefix))))
		require.NoError(t, err)
		require.Len(t, b, 1)
		require.Equal(t, tc.selected, b[0].text)
		_, err = queryBatches(tc.text, tc.dialect, "script", 0)
		require.Error(t, err)
	}
}
