package target

import (
	"fmt"
	"strings"
)

func xuguDemo2Procedures(schema string) []xuguRoutineSpec {
	allPVITables, allPVIStatements := demo2ClearAllPVIStatements()
	dirtyTables, dirtyStatements := demo2ClearDirtyDataStatements()
	return []xuguRoutineSpec{
		newXuguProcedure(schema, "abs_date_diff", "", xuguDateDiffParameters, xuguDateDiffBody),
		xuguTableCategoryAdd(schema),
		xuguDemo2Cleanup(schema, "clearallpvi", allPVITables, allPVIStatements),
		xuguDemo2Cleanup(schema, "cleardirtydata", dirtyTables, dirtyStatements),
		xuguDemo2Cleanup(schema, "delete_remail", []pgProcedureTable{{"mail", "dbmail_allmails", []string{"mailguid", "row_id"}}}, []string{xuguDeleteReMailSQL}),
		xuguCopyProcessVersion(schema),
		xuguDeleteProcessVersion(schema),
		xuguPAStat(schema),
	}
}

const xuguDateDiffParameters = "p_date1 IN DATETIME, p_date2 IN DATETIME, p_years IN OUT INTEGER DEFAULT NULL, p_months IN OUT INTEGER DEFAULT NULL, p_days IN OUT INTEGER DEFAULT NULL"

const xuguDateDiffBody = ` earlier DATETIME;
 later DATETIME;
 earlier_day INTEGER;
 later_day INTEGER;
 month_count INTEGER;
BEGIN
 IF p_date1 IS NULL OR p_date2 IS NULL THEN
  p_years := NULL;
  p_months := NULL;
  p_days := NULL;
  RETURN;
 END IF;
 earlier := LEAST(p_date1,p_date2);
 later := GREATEST(p_date1,p_date2);
 earlier_day := EXTRACT(DAY FROM earlier);
 later_day := EXTRACT(DAY FROM later);
 month_count := 12*(EXTRACT(YEAR FROM later)-EXTRACT(YEAR FROM earlier))
  +EXTRACT(MONTH FROM later)-EXTRACT(MONTH FROM earlier);
 IF later_day<earlier_day OR (later_day=earlier_day AND CAST(later AS TIME)<CAST(earlier AS TIME)) THEN
  month_count := month_count-1;
 END IF;
 p_years := TRUNC(CAST(month_count AS NUMERIC)/12);
 p_months := month_count-12*p_years;
 p_days := 0;
END;`

func xuguTableCategoryAdd(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{{"category", "table_category", []string{"categorynum", "categoryname", "homepageurl"}}}
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	query := `SELECT COALESCE(MAX(CASE WHEN REGEXP_LIKE(SUBSTR(c.{{category.categorynum}},-2),'^[0-9]{2}$')
 THEN CAST(SUBSTR(c.{{category.categorynum}},-2) AS INTEGER) END),0)
 FROM {{category}} c CROSS JOIN (SELECT CAST(? AS VARCHAR(60000)) AS parent FROM DUAL) bounds
 WHERE CHAR_LENGTH(c.{{category.categorynum}})=COALESCE(CHAR_LENGTH(bounds.parent),0)+2
 AND (bounds.parent IS NULL OR SUBSTR(c.{{category.categorynum}},1,CHAR_LENGTH(bounds.parent))=bounds.parent)`
	body := declarations + ` parent_code VARCHAR(60000);
 highest_suffix INTEGER;
 new_code VARCHAR(60000);
BEGIN
` + lookup + ` parent_code := NULLIF(p_parentcategorynum,'');
 EXECUTE IMMEDIATE ` + xuguRoutineQuery(`LOCK TABLE {{category}} IN EXCLUSIVE MODE`, identifiers) + `;
 EXECUTE IMMEDIATE ` + xuguRoutineQuery(query, identifiers) + ` INTO highest_suffix USING parent_code;
 IF highest_suffix>=99 THEN
  RAISE_APPLICATION_ERROR(-20001,'table_category_add: two-digit category numbers exhausted');
 END IF;
 new_code := COALESCE(parent_code,'')||LPAD(CAST(highest_suffix+1 AS VARCHAR(2)),2,'0');
 EXECUTE IMMEDIATE ` + xuguRoutineQuery(`INSERT INTO {{category}}({{category.categorynum}},{{category.categoryname}},{{category.homepageurl}}) VALUES(?,?,?)`, identifiers) + `
  USING new_code,p_categoryname,p_homepageurl;
END;`
	return newXuguProcedure(schema, "table_category_add", "", "p_categoryname IN VARCHAR, p_parentcategorynum IN VARCHAR, p_homepageurl IN VARCHAR", body)
}

const xuguDeleteReMailSQL = `DELETE FROM {{mail}} AS duplicate WHERE duplicate.{{mail.mailguid}} IS NOT NULL
 AND CHAR_LENGTH(duplicate.{{mail.mailguid}})>0 AND CAST(duplicate.{{mail.row_id}} AS BIGINT) > (
 SELECT MIN(CAST(m.{{mail.row_id}} AS BIGINT)) FROM {{mail}} AS m
 WHERE m.{{mail.mailguid}}=duplicate.{{mail.mailguid}})`

func xuguDemo2Cleanup(schema, name string, tables []pgProcedureTable, queries []string) xuguRoutineSpec {
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	var statements strings.Builder
	for _, query := range queries {
		fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s;\n", xuguRoutineQuery(query, identifiers))
	}
	return newXuguProcedure(schema, name, "", "", xuguDemo2TransactionalBody(name, declarations, lookup, statements.String()))
}

func xuguDemo2TransactionalBody(name, declarations, lookup, statements string) string {
	savepoint := "dbgold_" + name
	return declarations + "BEGIN\n" + lookup + " SAVEPOINT " + savepoint + ";\n BEGIN\n" + statements +
		" EXCEPTION WHEN OTHERS THEN\n  ROLLBACK TO SAVEPOINT " + savepoint + `;
  RAISE;
 END;
END;`
}

func xuguCopyProcessVersion(schema string) xuguRoutineSpec {
	var tables []pgProcedureTable
	for _, table := range demo2WorkflowVersionCopyTables {
		var columns []string
		for _, mapping := range strings.Fields(table.projection) {
			column, _, _ := strings.Cut(mapping, "=")
			columns = append(columns, column)
		}
		tables = append(tables, pgProcedureTable{table.name, table.name, columns})
	}
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	declarations += " max_tokens INTEGER;\n"
	var statements strings.Builder
	for _, table := range demo2WorkflowVersionCopyTables {
		var columns, projection []string
		listColumn := ""
		for _, mapping := range strings.Fields(table.projection) {
			column, action, _ := strings.Cut(mapping, "=")
			ident := "{{" + table.name + "." + column + "}}"
			columns = append(columns, ident)
			value := "src." + ident
			switch action {
			case "guid":
				value = xuguVersionConvertGUID(value)
			case "list":
				listColumn = ident
				value = xuguVersionConvertGUIDList(value)
			case "version":
				value = "args.to_version"
			case "uuid":
				value = "LOWER(GEN_RANDOM_UUID())"
			case "empty":
				value = "''"
			case "null":
				value = "NULL"
			}
			projection = append(projection, value)
		}
		ident := "{{" + table.name + "}}"
		versionColumn := "{{" + table.name + ".processversionguid}}"
		args := "p_to_version,p_new_guid,p_from_version"
		if listColumn != "" {
			lock := "LOCK TABLE " + ident + " IN EXCLUSIVE MODE"
			count := "SELECT COALESCE(MAX(REGEXP_COUNT(" + listColumn + ",';')),0) FROM " + ident + " WHERE " + versionColumn + "=?"
			fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s;\n EXECUTE IMMEDIATE %s INTO max_tokens USING p_from_version;\n", xuguRoutineQuery(lock, identifiers), xuguRoutineQuery(count, identifiers))
			args = "max_tokens," + args
		}
		query := "INSERT INTO " + ident + " (" + strings.Join(columns, ", ") + ") SELECT " +
			strings.Join(projection, ", ") + " FROM " + ident + ` src
 CROSS JOIN (SELECT CAST(? AS VARCHAR(60000)) AS to_version, CAST(? AS VARCHAR(60000)) AS new_guid,
 CAST(? AS VARCHAR(60000)) AS from_version FROM DUAL) args
 WHERE src.` + versionColumn + `=args.from_version`
		fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s USING %s;\n", xuguRoutineQuery(query, identifiers), args)
	}
	const parameters = "p_from_version IN VARCHAR, p_to_version IN VARCHAR, p_new_guid IN VARCHAR"
	return newXuguProcedure(schema, demo2CopyProcessVersionName, "", parameters, xuguDemo2TransactionalBody(demo2CopyProcessVersionName, declarations, lookup, statements.String()))
}

// Match the standalone ConvertGuid calculation inside INSERT SELECT. Xugu
// evaluates statement-local function parameters incorrectly in that context.
func xuguVersionConvertGUID(input string) string {
	length := "CHAR_LENGTH(RTRIM(" + input + ",' '))"
	long := "LENGTHB(RTRIM(" + input + ",' '))>12"
	start := "CHAR_LENGTH(RTRIM(args.new_guid,' '))-11"
	position := "(CASE WHEN " + start + "<0 THEN CHAR_LENGTH(args.new_guid)+" + start + "+1 ELSE " + start + " END)"
	take := "(CASE WHEN " + long + " THEN 12 ELSE " + length + " END)"
	return "(CASE WHEN " + input + " IS NULL THEN '' WHEN args.new_guid IS NULL THEN NULL ELSE " +
		"(CASE WHEN " + long + " AND " + length + ">12 THEN SUBSTR(" + input + ",1," + length + "-12) ELSE '' END) || " +
		"(CASE WHEN " + position + ">0 AND " + take + ">0 THEN SUBSTR(args.new_guid," + position + "," + take + ") ELSE '' END) END)"
}

func xuguVersionConvertGUIDList(input string) string {
	token := "TRIM(TRAILING ';' FROM REGEXP_SUBSTR(" + input + ",'[^;]*;',1,seq.idx))"
	return "(CASE WHEN " + input + " IS NULL OR INSTR(" + input + ",';')=0 THEN " + input +
		" WHEN args.new_guid IS NULL THEN NULL ELSE (SELECT LISTAGG(" + xuguVersionConvertGUID(token) +
		"||';','') WITHIN GROUP(ORDER BY seq.idx) FROM (SELECT LEVEL AS idx FROM DUAL CONNECT BY LEVEL<=CAST(? AS INTEGER)) seq" +
		" WHERE seq.idx<=REGEXP_COUNT(" + input + ",';')) || SUBSTR(" + input + ",INSTR(" + input + ",';',-1)+1) END)"
}

func xuguDeleteProcessVersion(schema string) xuguRoutineSpec {
	tables := make([]pgProcedureTable, 0, len(demo2WorkflowVersionCopyTables)+1)
	for _, table := range demo2WorkflowVersionCopyTables {
		tables = append(tables, pgProcedureTable{table.name, table.name, []string{"processversionguid"}})
	}
	tables = append(tables, pgProcedureTable{"workflow_processversion", "workflow_processversion", []string{"processversionguid"}})
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	var statements strings.Builder
	for _, table := range tables {
		query := "DELETE FROM {{" + table.alias + "}} WHERE {{" + table.alias + ".processversionguid}}=?"
		fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s USING p_version;\n", xuguRoutineQuery(query, identifiers))
	}
	return newXuguProcedure(schema, demo2DeleteProcessVersionName, "", "p_version IN VARCHAR", xuguDemo2TransactionalBody(demo2DeleteProcessVersionName, declarations, lookup, statements.String()))
}

func xuguPAStat(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"cfg", "webdb_pa_count", []string{"categorynum", "dtype", "mincount", "limittype", "belongto"}},
		{"usr", "frame_user", []string{"userguid", "displayname"}},
		{"cat", "webdb_category", []string{"categorynum", "categoryname"}},
		demo2PAInfoTable,
	}
	declarations, lookup, identifiers := xuguRoutineBindings(schema, tables)
	const params = "p_userguids IN VARCHAR, p_ouguids IN VARCHAR, " + xuguStatsDateArguments + ", p_result IN OUT SYS_REFCURSOR DEFAULT NULL"
	body := declarations + " v_sql VARCHAR(60000);\nBEGIN\n" + lookup + " v_sql := " + xuguRoutineQuery(xuguPAStatQuery, identifiers) + `;
 OPEN p_result FOR v_sql USING p_userguids,p_ouguids,p_weekstartdate,p_weekenddate,p_monthstartdate,p_monthenddate;
END;`
	return newXuguProcedure(schema, "pastat", "", params, body)
}

// Use derived tables in the cursor query. In Xugu V12, dynamic OPEN FOR
// cannot fetch queries beginning with a WITH clause.
const xuguPAStatQuery = `SELECT p.row_idx AS "SYSID",
 (SELECT u.{{usr.displayname}} FROM {{usr}} u WHERE u.{{usr.userguid}}=p.user_guid) AS "DISPLAYNAME",
 p.user_guid AS "USERGUID", p.ou_guid AS "OUGUID", c.{{cfg.categorynum}} AS "CATEGORYNUM",
 (SELECT g.{{cat.categoryname}} FROM {{cat}} g WHERE g.{{cat.categorynum}}=c.{{cfg.categorynum}}) AS "CATEGORYNAME",
 CAST(c.{{cfg.dtype}} AS INTEGER) AS "DTYPE", CAST(c.{{cfg.mincount}} AS INTEGER) AS "MINCOUNT",
 CASE WHEN CAST(c.{{cfg.limittype}} AS INTEGER) IN (0,2,3) THEN (
  SELECT COUNT(i.{{info.infoid}}) FROM {{info}} i WHERE INSTR(i.{{info.categorynum}},c.{{cfg.categorynum}})=1
  AND i.{{info.userguid}}=p.user_guid AND i.{{info.ouguid}}=p.ou_guid AND i.{{info.pubinwebdate}} BETWEEN
   CASE WHEN CAST(c.{{cfg.dtype}} AS INTEGER)=1 THEN p.week_start ELSE p.month_start END AND
   CASE WHEN CAST(c.{{cfg.dtype}} AS INTEGER)=1 THEN p.week_end ELSE p.month_end END
 ) ELSE 0 END AS "PUBCOUNT"
FROM (
 SELECT LEVEL AS row_idx,
 TRIM(TRAILING ';' FROM REGEXP_SUBSTR(user_guids,'[^;]*;',1,LEVEL)) AS user_guid,
 CASE WHEN ou_guids IS NOT NULL THEN COALESCE(TRIM(TRAILING ';' FROM REGEXP_SUBSTR(ou_guids,'[^;]*;',1,LEVEL)),'') END AS ou_guid,
 week_start,week_end,month_start,month_end FROM (
  SELECT CAST(? AS VARCHAR(60000)) AS user_guids, CAST(? AS VARCHAR(60000)) AS ou_guids,
  CAST(? AS DATETIME) AS week_start, CAST(? AS DATETIME) AS week_end,
  CAST(? AS DATETIME) AS month_start, CAST(? AS DATETIME) AS month_end FROM DUAL
 ) input WHERE REGEXP_COUNT(user_guids,';')>0 CONNECT BY LEVEL<=REGEXP_COUNT(user_guids,';')
) p JOIN {{cfg}} c ON c.{{cfg.belongto}}='All' OR c.{{cfg.belongto}}=p.user_guid`
