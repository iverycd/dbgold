package target

import (
	"fmt"
	"strings"
)

const xuguStatsDateArguments = "p_weekstartdate DATETIME, p_weekenddate DATETIME, p_monthstartdate DATETIME, p_monthenddate DATETIME"

func xuguStatsCompatibilityFunctions(schema string) []xuguRoutineSpec {
	extraScore := xuguFunctionScalarQuery(schema, []pgProcedureTable{
		{"score", "webdb_pa_score", []string{"score", "userguid", "postdate"}},
	}, "INTEGER", `SELECT COALESCE(SUM(CAST(s.{{score.score}} AS NUMERIC(38,12))),0)
 FROM {{score}} s WHERE s.{{score.userguid}}=:1 AND s.{{score.postdate}} BETWEEN :2 AND :3`, "p_userguid,p_fromdate,p_todate")
	decl, lookup, identifiers := xuguRoutineBindings(schema, []pgProcedureTable{demo2PAInfoTable})
	count := decl + ` result_value INTEGER;
 date_from DATETIME;
 date_to DATETIME;
BEGIN
 IF p_limittype IS NULL OR p_limittype NOT IN (0,2,3) THEN RETURN 0; END IF;
 IF p_dtype=1 THEN
  date_from := p_weekstartdate;
  date_to := p_weekenddate;
 ELSE
  date_from := p_monthstartdate;
  date_to := p_monthenddate;
 END IF;
` + lookup + " EXECUTE IMMEDIATE " + xuguRoutineQuery(xuguPAInfoCountQuery(":3", ":4", ":2", ":1", ":5", ":6"), identifiers) + `
 INTO result_value USING p_limittype,p_categorynum,p_userguid,p_ouguid,date_from,date_to;
 RETURN result_value;
END;`
	return []xuguRoutineSpec{
		newXuguFunction(schema, "getextrascore", "p_userguid VARCHAR, p_fromdate DATE, p_todate DATE", "INTEGER", extraScore),
		newXuguFunction(schema, "getpainfocount", strings.Join([]string{"p_userguid VARCHAR, p_ouguid VARCHAR, p_categorynum VARCHAR, p_limittype INTEGER, p_dtype INTEGER", xuguStatsDateArguments}, ", "), "INTEGER", count),
	}
}

func xuguPAInfoCountQuery(user, ou, category, limit, start, end string) string {
	return fmt.Sprintf(`SELECT COUNT(i.{{info.infoid}}) FROM {{info}} i
 WHERE %s IN (0,2,3) AND INSTR(CAST(i.{{info.categorynum}} AS VARCHAR),CAST(%s AS VARCHAR))=1
 AND i.{{info.userguid}}=%s AND i.{{info.ouguid}}=%s
 AND i.{{info.pubinwebdate}} BETWEEN %s AND %s`, limit, category, user, ou, start, end)
}
