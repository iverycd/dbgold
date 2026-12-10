package target

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
)

func xuguCompatibilityFunctions(schema string) []xuguRoutineSpec {
	fn := func(name, inputs, result, body string) xuguRoutineSpec {
		return newXuguFunction(schema, name, inputs, result, body)
	}
	uuidBody := " uuid_value VARCHAR(36);\nBEGIN\n uuid_value := GEN_RANDOM_UUID();\n RETURN TRANSLATE(uuid_value,'ABCDEF','abcdef');\nEND;"
	getCategoryInfoCount := xuguFunctionScalarQuery(schema, []pgProcedureTable{
		{"inf", "view_infomain", strings.Fields("infoid categorynum infostatuscode pubinwebdate")},
	}, "INTEGER", `SELECT COUNT(t.{{inf.infoid}}) FROM {{inf}} t
 WHERE t.{{inf.categorynum}}=:1 AND t.{{inf.infostatuscode}}=:2 AND t.{{inf.pubinwebdate}} BETWEEN :3 AND :4`,
		"p_categorynum,p_infostatuscode,p_startdate,p_enddate")
	getScore := xuguFunctionScalarQuery(schema, []pgProcedureTable{
		{"inf", "view_infomain", strings.Fields("infoid score")},
	}, "INTEGER", "SELECT COALESCE(MAX({{inf.score}}),0) FROM {{inf}} WHERE {{inf.infoid}}=:1", "p_infoid")
	getCategoryScore := xuguFunctionScalarQuery(schema, []pgProcedureTable{
		{"inf", "webdb_information", strings.Fields("infoid userguid pubinwebdate")},
		{"scr", "view_infomain", strings.Fields("infoid score")},
	}, "INTEGER", `SELECT COALESCE(SUM(COALESCE(s.max_score,0)),0)
 FROM {{inf}} i LEFT JOIN (
  SELECT {{scr.infoid}} AS score_info_id, CAST(MAX({{scr.score}}) AS INTEGER) AS max_score
  FROM {{scr}} GROUP BY {{scr.infoid}}
 ) s ON s.score_info_id=i.{{inf.infoid}}
 WHERE i.{{inf.userguid}}=:1 AND i.{{inf.pubinwebdate}} BETWEEN :2 AND :3`, "p_userguid,p_fromdate,p_todate")
	selectUsers := xuguFunctionScalarQuery(schema, []pgProcedureTable{{"usr", "frame_user", nil}}, "VARCHAR",
		"SELECT 'mysql count :' || CAST(COUNT(*) AS VARCHAR(30)) FROM {{usr}}", "")
	specs := []xuguRoutineSpec{
		fn("get_uuid", "", "VARCHAR", uuidBody),
		fn("auto_increase_itemid", "", "VARCHAR", xuguAutoIncreaseItemIDBody(schema)),
		fn("count_rows", "table_name VARCHAR, owner VARCHAR DEFAULT NULL", "NUMERIC", xuguCountRowsBody(schema)),
		fn("fun_getpy", "p_name VARCHAR", "VARCHAR", xuguPinyinInitialsBody()),
		fn("convertguid", "p_newguid VARCHAR, p_instr VARCHAR", "VARCHAR", xuguConvertGuidBody),
		fn("convertguidlist", "p_newguid VARCHAR, p_instr VARCHAR", "VARCHAR", xuguConvertGuidListBody),
		fn("getcategoryinfopubcount", "p_categorynum VARCHAR, p_infostatuscode INTEGER, p_startdate DATETIME, p_enddate DATETIME", "INTEGER", getCategoryInfoCount),
		fn("getscore", "p_infoid VARCHAR", "INTEGER", getScore),
		fn("getcategoryscore", "p_userguid VARCHAR, p_fromdate DATE, p_todate DATE", "INTEGER", getCategoryScore),
		fn("getchildoulist", "p_rootid VARCHAR", "CLOB", xuguChildOUListBody(schema)),
		fn("inter_arry", "p_seta VARCHAR, p_setb VARCHAR", "INTEGER", xuguInterArrayBody),
		fn("sec_to_dhm", "p_sec BIGINT", "VARCHAR", xuguSecondsToDHMBody),
		fn("selectallusercount", "", "VARCHAR", selectUsers),
		fn("stuff", "p_old VARCHAR, p_start INTEGER, p_length INTEGER, p_replace VARCHAR", "VARCHAR", xuguStuffBody),
		fn("getdate", "", "DATETIME", "BEGIN\n RETURN CAST(CURRENT_TIMESTAMP AS DATETIME(0));\nEND;"),
		fn("getrowid", "", "INTEGER", xuguGetRowIDBody),
		fn("isnull", "i_obj VARCHAR, i_obj2 VARCHAR", "VARCHAR", xuguIsNullBody),
		fn("newid", "", "VARCHAR", uuidBody),
	}
	specs = append(specs, xuguDemoCompatibilityFunctions(schema)...)
	return append(specs, xuguStatsCompatibilityFunctions(schema)...)
}

func xuguAutoIncreaseItemIDBody(schema string) string {
	decl, lookup, identifiers := xuguRoutineBindings(schema, []pgProcedureTable{{"items", "code_items", []string{"itemid"}}})
	const nextIDQuery = `SELECT MAX(item_id)+1 FROM (
 SELECT {{items.itemid}} AS item_id,
  ROW_NUMBER() OVER (ORDER BY {{items.itemid}}) AS row_num FROM {{items}}
) numbered WHERE row_num+(:1-1)=item_id`
	return decl + ` item_count BIGINT;
 min_id NUMERIC;
 next_id NUMERIC := 1;
BEGIN
` + lookup + " EXECUTE IMMEDIATE " + xuguRoutineQuery("SELECT COUNT(*), MIN({{items.itemid}}) FROM {{items}}", identifiers) + ` INTO item_count,min_id;
 IF item_count>0 THEN
  EXECUTE IMMEDIATE ` + xuguRoutineQuery(nextIDQuery, identifiers) + ` INTO next_id USING min_id;
 END IF;
 RETURN CAST(next_id AS VARCHAR(80));
END;`
}

func xuguCountRowsBody(schema string) string {
	return ` relation_sql VARCHAR(520);
 result_count NUMERIC;
BEGIN
 IF table_name IS NULL OR CHAR_LENGTH(table_name)=0 THEN
  RAISE_APPLICATION_ERROR(-20001,'count_rows requires a table name');
 END IF;
 IF owner IS NULL THEN
  relation_sql := ` + xuguRoutineSQLLiteral(dialect.NewXugu().QuoteIdent(schema)) + `;
 ELSE
  relation_sql := '"' || REPLACE(owner,'"','""') || '"';
 END IF;
 relation_sql := relation_sql || '."' || REPLACE(table_name,'"','""') || '"';
 EXECUTE IMMEDIATE 'SELECT COUNT(*) FROM ' || relation_sql INTO result_count;
 RETURN result_count;
END;`
}

const xuguGetRowIDBody = ` current_value VARCHAR;
 next_id INTEGER;
BEGIN
 SELECT CAST(@dbgold_getrowid AS VARCHAR) INTO current_value FROM DUAL;
 IF current_value IS NULL OR CHAR_LENGTH(current_value)=0 THEN
  RETURN NULL;
 END IF;
 next_id := CAST(current_value AS INTEGER) + 1;
 SET @dbgold_getrowid = next_id;
 RETURN next_id;
END;`

const xuguIsNullBody = `BEGIN
 IF CHAR_LENGTH(RTRIM(i_obj,' '))>200 OR CHAR_LENGTH(RTRIM(i_obj2,' '))>200 THEN
  RAISE_APPLICATION_ERROR(-20001,'value too long for type character varying(200)');
 END IF;
 RETURN COALESCE(LEFT(i_obj,200),LEFT(i_obj2,200));
END;`

const xuguSecondsToDHMBody = `BEGIN
 IF p_sec IS NULL THEN
  RETURN NULL;
 END IF;
 RETURN CAST(TRUNC(CAST(p_sec AS NUMERIC(30,0))/86400) AS VARCHAR(30)) || 'd '
  || CAST(TRUNC(MOD(p_sec,86400)/3600.0) AS VARCHAR(30)) || 'h '
  || CAST(TRUNC(MOD(p_sec,3600)/60.0) AS VARCHAR(30)) || 'm ';
END;`

const xuguStuffBody = ` start_index BIGINT := p_start;
 input_length INTEGER;
 selected_value VARCHAR;
 remaining VARCHAR := p_old;
 replaced_value VARCHAR := '';
 match_pos INTEGER;
 match_length INTEGER;
BEGIN
 IF p_old IS NULL OR p_start IS NULL OR p_length IS NULL OR p_replace IS NULL THEN
  RETURN NULL;
 END IF;
 input_length := CHAR_LENGTH(p_old);
 IF start_index<0 THEN
  start_index := input_length+start_index+1;
 END IF;
 IF start_index<=0 OR start_index>input_length OR p_length<=0 THEN
  RETURN p_old;
 END IF;
 selected_value := SUBSTR(p_old,CAST(start_index AS INTEGER),p_length);
 match_length := CHAR_LENGTH(selected_value);
 match_pos := INSTR(remaining,selected_value);
 WHILE match_pos>0 LOOP
  replaced_value := replaced_value || LEFT(remaining,match_pos-1) || p_replace;
  remaining := SUBSTR(remaining,match_pos+match_length);
  match_pos := INSTR(remaining,selected_value);
 END LOOP;
 RETURN replaced_value || remaining;
END;`

const xuguGUIDConversionDeclarations = ` instr_length INTEGER;
 start_index INTEGER;
 take_length INTEGER;
 prefix_value VARCHAR;
 suffix_value VARCHAR;
`

// Args in this block are local PL/SQL variables, including input_value,
// converted_value and p_newguid. Share it with the workflow procedure fallback.
const xuguGUIDConversion = ` IF input_value IS NULL THEN
  converted_value := '';
 ELSIF p_newguid IS NULL THEN
  converted_value := NULL;
 ELSE
  prefix_value := '';
  suffix_value := '';
  instr_length := CHAR_LENGTH(RTRIM(input_value,' '));
  IF OCTET_LENGTH(CONVERT(RTRIM(input_value,' '),'UTF8'))<=12 THEN
   take_length := instr_length;
  ELSE
   take_length := 12;
   IF instr_length>12 THEN
    prefix_value := SUBSTR(input_value,1,instr_length-12);
   END IF;
  END IF;
  start_index := CHAR_LENGTH(RTRIM(p_newguid,' '))-11;
  IF start_index<0 THEN
   start_index := CHAR_LENGTH(p_newguid)+start_index+1;
  END IF;
  IF start_index>0 AND take_length>0 THEN
   suffix_value := SUBSTR(p_newguid,start_index,take_length);
  END IF;
  converted_value := prefix_value || suffix_value;
 END IF;
`

const xuguConvertGuidBody = xuguGUIDConversionDeclarations + ` input_value VARCHAR := p_instr;
 converted_value VARCHAR;
BEGIN
` + xuguGUIDConversion + ` RETURN converted_value;
END;`

const xuguConvertGuidListStatements = ` IF raw_value IS NULL THEN RETURN NULL; END IF;
 delimiter_index := INSTR(raw_value,';');
 WHILE delimiter_index>0 LOOP
  input_value := LEFT(raw_value,delimiter_index-1);
` + xuguGUIDConversion + `  IF converted_value IS NULL THEN RETURN NULL; END IF;
  work_value := work_value || converted_value || ';';
  raw_value := SUBSTR(raw_value,delimiter_index+1);
  delimiter_index := INSTR(raw_value,';');
 END LOOP;
 RETURN work_value || raw_value;
`

const xuguConvertGuidListDeclarations = xuguGUIDConversionDeclarations + ` raw_value VARCHAR := p_instr;
 work_value VARCHAR := '';
 delimiter_index INTEGER;
 converted_value VARCHAR;
 input_value VARCHAR;
`

const xuguConvertGuidListBody = xuguConvertGuidListDeclarations + "BEGIN\n" + xuguConvertGuidListStatements + "END;"

const xuguInterArrayBody = ` matches INTEGER := 0;
 item_count INTEGER;
 item_index INTEGER := 0;
 previous_length INTEGER := 0;
 current_length INTEGER;
 remaining VARCHAR := p_seta;
 compact_a VARCHAR;
 prefix_value VARCHAR := '';
 item_value VARCHAR;
 current_value VARCHAR;
 delimiter_index INTEGER;
BEGIN
 IF p_seta IS NULL OR p_setb IS NULL THEN RETURN 0; END IF;
 SELECT REPLACE(p_seta,',','') INTO compact_a FROM DUAL;
 item_count := CHAR_LENGTH(p_seta)-CHAR_LENGTH(compact_a)+1;
 WHILE item_index<item_count LOOP
  delimiter_index := INSTR(remaining,',');
  IF delimiter_index=0 THEN
   item_value := remaining;
  ELSE
   item_value := LEFT(remaining,delimiter_index-1);
   remaining := SUBSTR(remaining,delimiter_index+1);
  END IF;
  IF item_index>0 THEN prefix_value := prefix_value || ','; END IF;
  prefix_value := prefix_value || item_value;
  item_index := item_index+1;
  current_length := TRUNC((OCTET_LENGTH(CONVERT(prefix_value,'UTF8'))-CHAR_LENGTH(prefix_value)+1)/2.0);
  IF item_index=1 THEN
   current_value := prefix_value;
  ELSIF current_length>previous_length THEN
   current_value := SUBSTR(compact_a,previous_length+1,current_length-previous_length);
  ELSE
   current_value := '';
  END IF;
  IF CHAR_LENGTH(current_value)>0
     AND INSTR(UTL_RAW.CAST_TO_RAW(',' || p_setb || ','),UTL_RAW.CAST_TO_RAW(',' || current_value || ','))>0 THEN
   matches := matches+1;
  END IF;
  IF CHAR_LENGTH(current_value)>0 AND matches=item_count THEN RETURN 1; END IF;
  IF current_length<=previous_length THEN RETURN 0; END IF;
  previous_length := current_length;
 END LOOP;
 RETURN 0;
END;`

func xuguPinyinInitialsBody() string {
	// Xugu VARCHAR is bounded to 60000 characters. Keep the mapping in chunks
	// and address only one chunk per character.
	const chunkSize = 16000
	var declarations, cases strings.Builder
	for start := 0; start < len(builtinPinyinInitials); start += chunkSize {
		end := min(start+chunkSize, len(builtinPinyinInitials))
		chunk := start/chunkSize + 1
		fmt.Fprintf(&declarations, " initials_%d CONSTANT VARCHAR(%d) := %s;\n", chunk, chunkSize, xuguRoutineSQLLiteral(builtinPinyinInitials[start:end]))
		fmt.Fprintf(&cases, "   WHEN %d THEN initial := SUBSTR(initials_%d,offset_in_chunk,1);\n", chunk, chunk)
	}
	return "/* Derived from Unicode 17.0.0 Unihan kMandarin, first reading (zh-Hans).\n" +
		builtinUnicodeLicense + "*/\n" + declarations.String() + `
 result_value VARCHAR;
 packed BIGINT;
 codepoint INTEGER;
 offset_in_chunk INTEGER;
 initial VARCHAR(1);
 word VARCHAR(4);
BEGIN
 IF p_name IS NULL OR CHAR_LENGTH(p_name)=0 THEN RETURN NULL; END IF;
 result_value := '';
 FOR i IN 1..CHAR_LENGTH(p_name) LOOP
  word := CONVERT(SUBSTR(p_name,i,1),'UTF8');
  packed := ASCII(word);
  IF OCTET_LENGTH(word)=3 THEN
   codepoint := (TRUNC(packed/65536)-224)*4096+
                (MOD(TRUNC(packed/256),256)-128)*64+(MOD(packed,256)-128);
  ELSIF OCTET_LENGTH(word)=4 THEN
   IF packed<0 THEN packed := packed+4294967296; END IF;
   codepoint := (TRUNC(packed/16777216)-240)*262144+
                (MOD(TRUNC(packed/65536),256)-128)*4096+
                (MOD(TRUNC(packed/256),256)-128)*64+(MOD(packed,256)-128);
  ELSE
   CONTINUE;
  END IF;
  IF codepoint BETWEEN 13312 AND 205705 THEN
   offset_in_chunk := MOD(codepoint-13312,16000)+1;
   CASE TRUNC((codepoint-13312)/16000)+1
` + cases.String() + `    ELSE initial := '?';
   END CASE;
   IF initial<>'?' THEN result_value := result_value || initial; END IF;
  END IF;
 END LOOP;
 RETURN NULLIF(result_value,'');
END;`
}

func xuguChildOUListBody(schema string) string {
	decl, lookup, identifiers := xuguRoutineBindings(schema, []pgProcedureTable{
		{"ou", "frame_ou", strings.Fields("ouguid parentouguid")},
	})
	// Use the native hierarchical query to detect cycles along each root path.
	// Keep the shallowest position of an OU reached through multiple roots.
	const query = `WITH input AS (SELECT CAST(:1 AS VARCHAR) AS parts FROM DUAL),
 roots AS (
  SELECT DISTINCT REGEXP_SUBSTR(parts,'[^,]+',1,LEVEL) AS root_node
  FROM input CONNECT BY LEVEL<=CHAR_LENGTH(parts)-CHAR_LENGTH(REPLACE(parts,',',''))+1
 ), ancestors AS (
  SELECT heir.node,LEVEL-1 AS depth,CONNECT_BY_ISCYCLE AS cycle_found
  FROM (
   SELECT CAST(t.{{ou.ouguid}} AS VARCHAR) AS node, CAST(t.{{ou.parentouguid}} AS VARCHAR) AS parent_node
   FROM {{ou}} t WHERE t.{{ou.ouguid}} IS NOT NULL
   UNION ALL
   SELECT root_node, CAST(NULL AS VARCHAR) FROM roots WHERE root_node IS NOT NULL
  ) heir
  START WITH heir.parent_node IS NULL AND heir.node IN (SELECT root_node FROM roots)
  CONNECT BY NOCYCLE PRIOR heir.node=heir.parent_node
 ), nodes AS (
  SELECT node,MIN(depth) AS depth,MAX(cycle_found) AS cycle_found FROM ancestors GROUP BY node
 ) SELECT MAX(cycle_found), LISTAGG(node,',') WITHIN GROUP (ORDER BY depth,node) FROM nodes`
	return decl + ` result_value CLOB;
 cycle_found INTEGER;
BEGIN
 IF p_rootid IS NULL OR CHAR_LENGTH(p_rootid)=0 THEN RETURN CAST('' AS CLOB); END IF;
` + lookup + " EXECUTE IMMEDIATE " + xuguRoutineQuery(query, identifiers) + ` INTO cycle_found,result_value USING p_rootid;
 IF cycle_found=1 THEN
  RAISE_APPLICATION_ERROR(-20001,'getchildoulist: cycle detected in frame_ou hierarchy');
 END IF;
 IF result_value IS NULL THEN RETURN CAST('' AS CLOB); END IF;
 RETURN result_value;
END;`
}
