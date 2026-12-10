package target

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
)

const xuguDemoLotParameters = "p_biaoduanguid IN VARCHAR"
const xuguDemoLotBidderParameters = xuguDemoLotParameters + ", p_danweiguid IN VARCHAR"

func xuguDemoProcedures(schema string) []xuguRoutineSpec {
	sxfTables := strings.Replace(demoDeleteTouBiaoTables, "\npingbiao_tb_techfile\n", "\n", 1)
	sxfTables += " pingbiao_qtxinxi pingbiao_tb_cbrgyclmx jsgc_pb_ecofile"
	return []xuguRoutineSpec{
		xuguDemoFixedDeletes(schema, "deletetoubiaoinfo", nil, strings.Fields(demoDeleteTouBiaoTables), ""),
		xuguDemoFixedDeletes(schema, "deletetoubiaoinfo_sxf", nil, strings.Fields(sxfTables), ""),
		xuguDemoFixedDeletes(schema, "deletezhaobiaoinfo", strings.Fields(demoDeleteZhaoBiaoLotTables), []string{"pingbiao_zb_danweigc"}, "jsgc_pb_ecofile"),
		newXuguProcedure(schema, "getqingdanrcjgl_proc", "getqingdanrcjgl", xuguDemoLotParametersForPricing, xuguQingDanRoutineBody(schema, false)),
		xuguDemoMoveDataToHistory(schema),
		xuguDemoCalcQuote(schema),
		xuguDemoDynamicDeletes(schema, "proc_pingbiao_deletebiaoduan", "'pingbiao_biaoduan','view_pingbiao_toubiao',"+demoDeleteLotExcludedViews, false),
		xuguDemoDynamicDeletes(schema, "proc_pingbiao_deletetoubiaodw", "'pingbiao_kaibiaotoubiao','pingbiao_error',"+demoDeleteLotExcludedViews, true),
		xuguDemoMoveAllToHistory(schema),
		xuguDemoQuoteDetails(schema),
		xuguDemoDynamicDeletes(schema, "p_get_class_name", "'pingbiao_biaoduan'", false),
	}
}

const xuguDemoLotParametersForPricing = "p_biaoduanguid IN VARCHAR, p_qingdanno IN VARCHAR, p_danweiguid IN VARCHAR, p_danweigcno IN VARCHAR"

func xuguDemoFixedDeletes(schema, name string, lotTables, bidderTables []string, fixedBidderTable string) xuguRoutineSpec {
	type deleteStatement struct{ query, args string }
	var tables []pgProcedureTable
	var deletes []deleteStatement
	addDelete := func(table, bidder string) {
		columns := []string{"biaoduanguid"}
		query := "DELETE FROM {{" + table + "}} WHERE {{" + table + ".biaoduanguid}}=?"
		parameters := "p_biaoduanguid"
		if bidder != "" {
			columns = append(columns, "danweiguid")
			query += " AND {{" + table + ".danweiguid}}=" + bidder
		}
		if bidder == "?" {
			parameters += ", p_danweiguid"
		}
		tables = append(tables, pgProcedureTable{table, table, columns})
		deletes = append(deletes, deleteStatement{query, parameters})
	}
	for _, table := range bidderTables {
		addDelete(table, "?")
	}
	for _, table := range lotTables {
		addDelete(table, "")
	}
	if fixedBidderTable != "" {
		addDelete(fixedBidderTable, "'ZB001'")
	}
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	var body strings.Builder
	body.WriteString(declarations + "\nBEGIN\n" + lookup)
	for _, stmt := range deletes {
		fmt.Fprintf(&body, " EXECUTE IMMEDIATE %s USING %s;\n", xuguRoutineQuery(stmt.query, identifiers), stmt.args)
	}
	body.WriteString("END;")
	return newXuguProcedure(schema, name, "", xuguDemoLotBidderParameters, body.String())
}

func xuguDemoDynamicDeletes(schema, name, excluded string, bidderScoped bool) xuguRoutineSpec {
	parameters, scopeColumns := xuguDemoLotParameters, "'biaoduanguid'"
	tableFilter, predicates, binding := "", "WHERE lot_column IS NOT NULL", "p_biaoduanguid"
	deleteTail, columnCount := "", "1"
	if bidderScoped {
		parameters, scopeColumns = xuguDemoLotBidderParameters, "'biaoduanguid','danweiguid'"
		tableFilter = " AND LOWER(t.TABLE_NAME) NOT LIKE 'temp%'"
		predicates += " AND bidder_column IS NOT NULL"
		binding += ", p_danweiguid"
		deleteTail = ` || ' AND "' || REPLACE(target_table.bidder_column,'"','""') || '"=?'`
		columnCount = "2"
	}
	body := strings.NewReplacer(
		"{{SCHEMA}}", xuguRoutineSQLLiteral(schema), "{{QUALIFIER}}", xuguRoutineSQLLiteral(xuguDemoSchemaQualifier(schema)),
		"{{EXCLUDED}}", excluded, "{{TABLE_FILTER}}", tableFilter, "{{COLUMNS}}", scopeColumns,
		"{{PREDICATES}}", predicates, "{{BINDING}}", binding, "{{DELETE_TAIL}}", deleteTail,
		"{{COUNT}}", columnCount,
	).Replace(xuguDemoDynamicDeletesBody)
	return newXuguProcedure(schema, name, "", parameters, body)
}

const xuguDemoDynamicDeletesBody = `
 v_sql VARCHAR(32767);
BEGIN
 FOR target_table IN (
  SELECT table_name, lot_column, bidder_column, column_count FROM (
   SELECT t.TABLE_ID, t.TABLE_NAME AS table_name,
    MIN(CASE WHEN LOWER(c.COL_NAME)='biaoduanguid' THEN c.COL_NAME END) AS lot_column,
    MIN(CASE WHEN LOWER(c.COL_NAME)='danweiguid' THEN c.COL_NAME END) AS bidder_column,
    COUNT(*) AS column_count
   FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
   JOIN ALL_COLUMNS c ON c.DB_ID=t.DB_ID AND c.TABLE_ID=t.TABLE_ID
   WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME={{SCHEMA}} AND t.TABLE_TYPE IN (0,1)
    AND t.TEMP_TYPE=0 AND t.ENA_TRANS=TRUE
    AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE
    AND LOWER(c.COL_NAME) IN ({{COLUMNS}}) AND LOWER(t.TABLE_NAME) NOT IN ({{EXCLUDED}}){{TABLE_FILTER}}
   GROUP BY t.TABLE_ID,t.TABLE_NAME
  ) target_tables {{PREDICATES}} ORDER BY table_name
 ) LOOP
  IF target_table.column_count<>{{COUNT}} THEN
   RAISE_APPLICATION_ERROR(20001,'GUID columns are ambiguous in '||target_table.table_name);
  END IF;
  v_sql := 'DELETE FROM '||{{QUALIFIER}}||'"'||REPLACE(target_table.table_name,'"','""')||'" WHERE "'
   ||REPLACE(target_table.lot_column,'"','""')||'"=?'{{DELETE_TAIL}};
  EXECUTE IMMEDIATE v_sql USING {{BINDING}};
 END LOOP;
END;`

func xuguDemoSchemaQualifier(schema string) string {
	return dialect.NewXugu().QuoteIdent(schema) + "."
}
