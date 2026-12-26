package datamigrate

import (
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestGBase8aViewIdentifiersAndLiterals(t *testing.T) {
	v := source.GBase8aView{
		SQL:       `SELECT a.id alias_id, a."State" AS "Status", 'PAID' FROM app.orders a WHERE a."State" = 'O''Brien' AND a.id > 0`,
		Columns:   []source.ColumnInfo{{Name: "ID"}, {Name: "Status"}, {Name: "TAG"}},
		Relations: map[string][]source.ColumnInfo{"ORDERS": {{Name: "ID"}, {Name: "State"}}},
	}
	ddl, deps, err := compileGBase8aView(v, "oracle", "APP", "wh", "summary", strings.ToLower)
	require.NoError(t, err)
	require.Equal(t, []ObjectRef{{Kind: "view", Name: "ORDERS"}}, deps)
	require.Contains(t, ddl, "`a`.`id` AS `id`")
	require.Contains(t, ddl, "`a`.`state` AS `status`")
	require.Contains(t, ddl, "'PAID' AS `tag`")
	require.Contains(t, ddl, "'O''Brien'")
	require.Contains(t, ddl, "FROM `wh`.`orders` AS `a`")
	v = source.GBase8aView{
		SQL:       `SELECT o.id, c.label FROM app.orders o LEFT JOIN app.clients c ON (o.cid=c.id) WHERE c.label::text = 'PAID'::text;`,
		Columns:   []source.ColumnInfo{{Name: "id"}, {Name: "label"}},
		Relations: map[string][]source.ColumnInfo{"orders": {{Name: "id"}, {Name: "cid"}}, "clients": {{Name: "id"}, {Name: "label", DataType: "varchar"}}},
	}
	ddl, deps, err = compileGBase8aView(v, "postgres", "app", "wh", "summary", strings.ToLower)
	require.NoError(t, err)
	require.Len(t, deps, 2)
	require.Contains(t, ddl, "LEFT JOIN")
	require.Contains(t, ddl, "'PAID'")
	require.NotContains(t, ddl, "::")
}

func TestGBase8aViewRejectsUnprovenTranslation(t *testing.T) {
	for _, q := range []string{
		"SELECT NVL(ID,0) FROM ORDERS", "SELECT TO_CHAR(ID) FROM ORDERS",
		"SELECT ID FROM ORDERS WHERE ROWNUM<2", "SELECT ID FROM ORDERS WHERE LABEL=''",
		"SELECT ID FROM ORDERS CONNECT BY PRIOR ID=ID",
		"SELECT ID FROM ARCHIVE.ORDERS", "SELECT ID FROM ORDERS; DROP TABLE ORDERS",
		"SELECT DISTINCT ON (ID) ID FROM ORDERS", "SELECT ID FROM ORDERS UNION SELECT ID FROM ORDERS",
		"SELECT ID FROM ORDERS WHERE ID IN (SELECT ID FROM ORDERS)",
		"SELECT ID FROM ORDERS WHERE ID::int>1", "SELECT ID::text FROM ORDERS",
		"SELECT ID+1 FROM ORDERS", "SELECT ID FROM ORDERS ORDER BY ID", "SELECT * FROM ORDERS",
	} {
		for _, product := range []string{"oracle", "postgres"} {
			if product == "postgres" && strings.Contains(q, "LABEL=''") {
				continue
			}
			name := strings.ToUpper
			if product == "postgres" {
				name = strings.ToLower
			}
			v := source.GBase8aView{SQL: q, Columns: []source.ColumnInfo{{Name: "id"}}, Relations: map[string][]source.ColumnInfo{name("orders"): {{Name: name("id"), DataType: "int4"}, {Name: name("label"), DataType: "varchar"}}}}
			ddl, _, err := compileGBase8aView(v, product, name("app"), "wh", "summary", strings.ToLower)
			require.Error(t, err, "%s %s", product, q)
			require.Empty(t, ddl)
		}
	}
	v := source.GBase8aView{SQL: `SELECT a.id FROM "Orders" a JOIN orders b ON a.id=b.id`, Columns: []source.ColumnInfo{{Name: "id"}}, Relations: map[string][]source.ColumnInfo{"orders": {{Name: "id"}}, "Orders": {{Name: "id"}}}}
	_, _, err := compileGBase8aView(v, "postgres", "app", "wh", "summary", strings.ToLower)
	require.ErrorContains(t, err, "重名")
}
