package target

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
)

func xuguDemoCompatibilityFunctions(schema string) []xuguRoutineSpec {
	specs := make([]xuguRoutineSpec, 0, len(demoCompatibilityFunctionSpecs))
	for _, spec := range demoCompatibilityFunctionSpecs {
		name := spec.name
		parameters := strings.TrimSuffix(strings.TrimPrefix(spec.signature, name+"("), ")")
		var typ, body string
		switch name {
		case "fgettablecolsname":
			typ, body = "VARCHAR", xuguTableColsNameBody(schema)
		case "getavg_pwdf", "getavg_pwdf2", "getavg_pwdf3", "getavg_pwdf4", "getavg_pwpm", "getavg_pwpm2":
			typ, body = "NUMERIC", xuguAverageScoreBody(schema, name)
		case "getchael":
			parameters = "p_value1 NUMERIC(18,4), p_value2 NUMERIC(18,4)"
			typ, body = "NUMERIC", xuguChaELBody
		case "getcidxgcje":
			typ, body = "NUMERIC", xuguSecondPriceBody(schema)
		case "getpingweidfkhjg", "getpingweidfkhjieguo", "getpingweipmkhjg", "getpingweipmkhjieguo":
			scale := "2"
			if strings.HasPrefix(name, "getpingweidf") {
				scale = "4"
			}
			parameters = "p_biaoduanguid VARCHAR, p_pianlilv NUMERIC(18," + scale + ")"
			typ, body = xuguDeviationBody(schema, name, scale)
		case "getqingdanrcjgl":
			typ, body = "INTEGER", xuguQingDanRoutineBody(schema, true)
		case "getwbsseg":
			typ, body = "INTEGER", xuguWBSSegBody
		case "ifkong":
			typ, body = "DATETIME", xuguIfKongBody
		default:
			panic("Xugu function preset missing for " + name)
		}
		specs = append(specs, newXuguFunction(schema, name, parameters, typ, body))
	}
	return specs
}

func xuguTableColsNameBody(schema string) string {
	return fmt.Sprintf(` matched_count INTEGER;
 matched_id INTEGER;
 matched_kind INTEGER;
 column_names VARCHAR;
BEGIN
 SELECT COUNT(*), MIN(obj_id), MIN(obj_kind) INTO matched_count,matched_id,matched_kind
 FROM (
  SELECT t.TABLE_ID AS obj_id,0 AS obj_kind
  FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=%[1]s AND LOWER(t.TABLE_NAME)=LOWER(p_tablename)
   AND t.TABLE_TYPE IN (0,1) AND t.TEMP_TYPE=0
  UNION ALL
  SELECT v.VIEW_ID,1 FROM ALL_VIEWS v JOIN ALL_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=%[1]s AND LOWER(v.VIEW_NAME)=LOWER(p_tablename)
 ) objs;
 IF matched_count>1 THEN
  RAISE_APPLICATION_ERROR(-20001,'fgettablecolsname: ambiguous target relation');
 END IF;
 IF matched_kind=0 THEN
  SELECT LISTAGG(c.COL_NAME,',') WITHIN GROUP (ORDER BY c.COL_NO) INTO column_names
  FROM ALL_COLUMNS c WHERE c.DB_ID=CURRENT_DB_ID AND c.TABLE_ID=matched_id
   AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE;
 ELSE
  SELECT LISTAGG(c.COL_NAME,',') WITHIN GROUP (ORDER BY c.COL_NO) INTO column_names
  FROM ALL_VIEW_COLUMNS c WHERE c.DB_ID=CURRENT_DB_ID AND c.VIEW_ID=matched_id;
 END IF;
 RETURN column_names;
END;`, xuguRoutineSQLLiteral(schema))
}

const xuguChaELBody = ` value1 NUMERIC := ROUND(p_value1,4);
 value2 NUMERIC := ROUND(p_value2,4);
BEGIN
 IF value2=0 THEN RETURN CAST(0 AS NUMERIC(18,4)); END IF;
 RETURN ROUND(value1/value2,4);
END;`

const xuguIfKongBody = `BEGIN
 IF p_canshu IS NULL OR CHAR_LENGTH(p_canshu)=0 THEN
  RETURN CAST(CURRENT_TIMESTAMP AS DATETIME(0));
 END IF;
 RETURN CAST(CAST(p_canshu AS DATETIME(6)) + INTERVAL '0.5' SECOND AS DATETIME(0));
END;`

const xuguWBSSegBody = ` remaining VARCHAR := p_wbs;
 segment VARCHAR;
 pos INTEGER;
 loc INTEGER := p_seg;
 result_value INTEGER;
 packed BIGINT;
BEGIN
 IF remaining IS NULL OR UPPER(remaining)='NULL' THEN RETURN 0; END IF;
 WHILE loc>=1 LOOP
  pos := INSTR(remaining,'.');
  IF pos=0 THEN
   IF loc>1 THEN RETURN 0; END IF;
   IF REGEXP_LIKE(remaining,'^[0-9]+$') THEN RETURN CAST(remaining AS INTEGER); END IF;
   IF CHAR_LENGTH(remaining)=0 THEN RETURN 0; END IF;
   segment := CONVERT(LEFT(remaining,1),'UTF8');
   packed := ASCII(segment);
   IF packed<0 THEN packed := packed+4294967296; END IF;
   RETURN TRUNC(packed/POWER(256,OCTET_LENGTH(segment)-1));
  END IF;
  segment := LEFT(remaining,pos-1);
  result_value := COALESCE(CAST(NULLIF(segment,'') AS INTEGER),0);
  remaining := RIGHT(remaining,OCTET_LENGTH(CONVERT(remaining,'UTF8'))-pos);
  IF loc=1 THEN RETURN result_value; END IF;
  loc := loc-1;
 END LOOP;
 RETURN result_value;
END;`

func xuguAverageScoreBody(schema, name string) string {
	const techMarks = ` FROM {{marks}} WHERE {{marks.biaoduanguid}}=:1 AND {{marks.danweiguid}}=:2 AND {{marks.pingfentype}}=:3`
	const judgeMarks = ` FROM {{marks}} WHERE {{marks.biaoduanguid}}=:1 AND {{marks.danweiguid}}=:2 AND {{marks.pfdtype}}=:3`
	table := pgProcedureTable{alias: "marks"}
	var query string
	args := "p_biaoduanguid,p_danweiguid,p_pingfentype"
	switch name {
	case "getavg_pwdf", "getavg_pwpm":
		table.name = "pingbiao_techlastmark"
		table.columns = strings.Fields("biaoduanguid danweiguid pingfentype pingweimarkresult")
		query = "SELECT AVG(CAST({{marks.pingweimarkresult}} AS NUMERIC(38,12)))" + techMarks
		if name == "getavg_pwpm" {
			query = `SELECT AVG(position_value) FROM (
 SELECT CASE WHEN {{marks.pingweimarkresult}} IS NULL THEN 1 ELSE
 ROW_NUMBER() OVER (PARTITION BY {{marks.pingweimarkresult}} ORDER BY {{marks.pingweimarkresult}}) END AS position_value` + techMarks + "\n) positions"
		}
	case "getavg_pwdf2":
		table.name = "pingbiao_eval_lastmark"
		table.columns = strings.Fields("biaoduanguid danweiguid techmark")
		query = `SELECT (SELECT CAST({{marks.techmark}} AS NUMERIC(38,12))
 FROM {{marks}} WHERE {{marks.biaoduanguid}}=:1 AND {{marks.danweiguid}}=:2) FROM DUAL`
		args = "p_biaoduanguid,p_danweiguid"
	case "getavg_pwdf3", "getavg_pwdf4", "getavg_pwpm2":
		table.name = "pingbiao_pw_mark"
		table.columns = strings.Fields("biaoduanguid danweiguid pfdtype pingweimark")
		const sum = "SUM(CAST({{marks.pingweimark}} AS NUMERIC(38,12)))"
		switch name {
		case "getavg_pwdf3":
			query = "SELECT weighted.sum_score/:4 FROM (SELECT " + sum + " AS sum_score" + judgeMarks + ") weighted"
			args += ",p_techpwcount"
		case "getavg_pwdf4":
			table.columns = append(table.columns, "pingweiguid")
			query = "SELECT " + sum + judgeMarks + " AND {{marks.pingweiguid}}=:4"
			args += ",p_pingweiguid"
		case "getavg_pwpm2":
			table.columns = append(table.columns, "pingweiguid")
			query = `SELECT AVG(position_value) FROM (
 SELECT CASE WHEN total IS NULL THEN ROW_NUMBER() OVER (ORDER BY total DESC NULLS LAST)
        ELSE RANK() OVER (ORDER BY total DESC NULLS LAST) END AS position_value
 FROM (SELECT ` + sum + " AS total" + judgeMarks + " GROUP BY {{marks.pingweiguid}},{{marks.pingweimark}}) totals\n) positions"
		}
	}
	return xuguFunctionScalarQuery(schema, []pgProcedureTable{table}, "NUMERIC(18,2)", "SELECT ROUND(score_result,2) FROM ("+query+") measured(score_result)", args)
}

func xuguSecondPriceBody(schema string) string {
	tables := []pgProcedureTable{{"item", "pingbiao_eval_dxgcfx", strings.Fields("biaoduanguid danweigcno mc je")}}
	const query = `WITH prices AS (
 SELECT DISTINCT CAST({{item.je}} AS NUMERIC(38,12)) AS price FROM {{item}}
 WHERE {{item.biaoduanguid}}=:1 AND {{item.danweigcno}}=:2 AND {{item.mc}}=:3 AND {{item.je}} IS NOT NULL
)
SELECT ROUND(COALESCE(MAX(CASE WHEN price_rank=2 THEN price END),MIN(price)),2)
 FROM (SELECT price, ROW_NUMBER() OVER (ORDER BY price) AS price_rank FROM prices) ranked`
	return xuguFunctionScalarQuery(schema, tables, "NUMERIC(18,2)", query, "p_biaoduanguid,p_danweigcno,p_mc")
}

func xuguDeviationBody(schema, name, scale string) (string, string) {
	prefix, divisor := "pianli_pm_", ""
	if strings.HasPrefix(name, "getpingweidf") {
		prefix, divisor = "pianli_df_", "/100.0"
	}
	result := "VARCHAR"
	outcomes := []string{"'优'", "'良'", "'中'", "'差'"}
	table := pgProcedureTable{"config", "pingbiao_pwdfsz", []string{"biaoduanguid"}}
	for _, suffix := range []string{"y", "s_l", "x_l", "s_z", "x_z", "c"} {
		table.columns = append(table.columns, prefix+suffix)
	}
	if !strings.HasSuffix(name, "jieguo") {
		result = "INTEGER"
		for i, suffix := range []string{"y", "l", "z", "c"} {
			column := prefix + "df_" + suffix
			table.columns = append(table.columns, column)
			outcomes[i] = "CAST({{config." + column + "}} AS INTEGER)"
		}
	}
	threshold := func(suffix string) string {
		return "ROUND(CAST({{config." + prefix + suffix + "}} AS NUMERIC(38,12))" + divisor + ",2)"
	}
	query := fmt.Sprintf(`SELECT (SELECT CASE
 WHEN p.dev<%s THEN %s
 WHEN p.dev>=%s AND p.dev<%s THEN %s
 WHEN p.dev>=%s AND p.dev<%s THEN %s
 WHEN p.dev>=%s THEN %s
 END FROM {{config}} CROSS JOIN (SELECT ROUND(:1,%s) AS dev FROM DUAL) p
 WHERE {{config.biaoduanguid}}=:2) FROM DUAL`,
		threshold("y"), outcomes[0], threshold("s_l"), threshold("x_l"), outcomes[1],
		threshold("s_z"), threshold("x_z"), outcomes[2], threshold("c"), outcomes[3], scale)
	return result, xuguFunctionScalarQuery(schema, []pgProcedureTable{table}, result, query, "p_pianlilv,p_biaoduanguid")
}

func xuguQingDanRoutineBody(schema string, function bool) string {
	tables := []pgProcedureTable{
		{"item", "pingbiao_tb_qingdanitem", strings.Fields("biaoduanguid qingdanno danweiguid danweigcno")},
		{"bid", "pingbiao_kaibiaotoubiao", strings.Fields("biaoduanguid danweiguid iscalculated")},
	}
	tableName := func(i int) string {
		name := "tmp_table"
		if i > 0 {
			name += fmt.Sprint(i)
		}
		return dialect.NewXugu().QualifyTable(schema, name)
	}
	var averages, results []string
	for i, price := range []struct{ column, label string }{
		{"laborunitprice", "人工费"}, {"materialunitprice", "材料费"}, {"machineunitprice", "机械费"},
		{"overheadunitprice", "管理费"}, {"profit", "利润"},
	} {
		tables[0].columns = append(tables[0].columns, price.column, price.column+"_ok")
		averages = append(averages, "AVG(CAST(a.{{item."+price.column+"_ok}} AS NUMERIC(38,12))) AS avg_"+price.column)
		results = append(results, fmt.Sprintf(`SELECT CAST(a.{{item.%s}} AS NUMERIC(38,12)) AS unitprice, a.avg_%s AS avg_value,
 '%s' AS xiangmuname, %d AS orderno, a.{{item.biaoduanguid}} AS biaoduanguid,
 a.{{item.qingdanno}} AS qingdanno, a.{{item.danweiguid}} AS danweiguid, a.{{item.danweigcno}} AS danweigcno
 FROM %s a WHERE a.{{item.danweiguid}}=p.target_bid`, price.column, price.column, price.label, i+1, tableName(i+1)))
	}
	decl, lookup, identifiers := xuguRoutineBindings(schema, tables)
	var statements strings.Builder
	statements.WriteString(lookup)
	// Native local temporary tables share their names with persistent objects
	// at creation. Probe visible persistent names before any cleanup.
	fmt.Fprintf(&statements, ` SELECT COUNT(*) INTO v_matches
 FROM (
  SELECT LOWER(t.TABLE_NAME) AS existing_name
  FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=%[1]s
  UNION ALL
  SELECT LOWER(v.VIEW_NAME)
  FROM ALL_VIEWS v JOIN ALL_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=%[1]s
 ) objs WHERE existing_name IN ('tmp_table','tmp_table1','tmp_table2','tmp_table3','tmp_table4','tmp_table5');
 IF v_matches>0 THEN
  RAISE_APPLICATION_ERROR(-20001,'getqingdanrcjgl: persistent object conflicts with session result table');
 END IF;
`, xuguRoutineSQLLiteral(schema))
	for i := range 6 {
		fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s;\n", xuguRoutineSQLLiteral("DROP TABLE IF EXISTS "+tableName(i)))
	}
	stage := `WITH items AS (
 SELECT a.* FROM {{item}} a WHERE a.{{item.biaoduanguid}}=:1 AND a.{{item.qingdanno}}=:2 AND a.{{item.danweigcno}}=:3
), prices AS (
 SELECT ` + strings.Join(averages, ", ") + ` FROM items a JOIN {{bid}} b
 ON a.{{item.biaoduanguid}}=b.{{bid.biaoduanguid}} AND a.{{item.danweiguid}}=b.{{bid.danweiguid}}
 WHERE b.{{bid.iscalculated}}='1'
)
SELECT a.*,p.* FROM items a CROSS JOIN prices p`
	fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s USING p_biaoduanguid,p_qingdanno,p_danweigcno;\n",
		xuguRoutineQuery("CREATE LOCAL TEMP TABLE "+tableName(1)+" AS "+stage, identifiers))
	for i := 2; i <= 5; i++ {
		fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s;\n",
			xuguRoutineSQLLiteral("CREATE LOCAL TEMP TABLE "+tableName(i)+" AS SELECT * FROM "+tableName(1)))
	}
	result := "CREATE LOCAL TEMP TABLE " + tableName(0) + " AS WITH p AS (SELECT CAST(:1 AS VARCHAR) AS target_bid FROM DUAL) " +
		strings.ReplaceAll(strings.Join(results, "\nUNION\n"), " a WHERE", " a CROSS JOIN p WHERE")
	fmt.Fprintf(&statements, " EXECUTE IMMEDIATE %s USING p_danweiguid;\n", xuguRoutineQuery(result, identifiers))
	if function {
		statements.WriteString(" RETURN 0;\n")
	}
	return decl + "BEGIN\n" + statements.String() + "END;"
}
