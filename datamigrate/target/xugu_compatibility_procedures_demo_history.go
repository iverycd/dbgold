package target

import (
	"strings"

	"dbgold/datamigrate/dialect"
)

const xuguDemoHistorySchemaQuery = `SELECT {{config.historydb_name}} FROM {{config}}
 WHERE CAST({{config.isnowuse}} AS VARCHAR)='1' AND CAST({{config.dbtype}} AS VARCHAR)='2'`

func xuguDemoMoveDataToHistory(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"lot", demoHistoryMain, strings.Fields("biaoduanguid pingbiaoisend historydb_name if_moved")},
		{"config", demoHistoryConfig, strings.Fields("historydb_name isnowuse dbtype")},
		{"log", "pingbiao_movedatalog", strings.Fields("logcontent logtime error_line biaoduanguid")},
		{"error_log", "pingbiao_movedataerror", strings.Fields("errorcontent errortime tablename biaoduanguid")},
	}
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	query := func(sql string) string { return xuguRoutineQuery(sql, identifiers) }
	body := declarations + strings.NewReplacer(
		"{{LOOKUP}}", lookup,
		"{{SCHEMA}}", xuguRoutineSQLLiteral(schema),
		"{{QUALIFIER}}", xuguRoutineSQLLiteral(xuguDemoSchemaQualifier(schema)),
		"{{LOT_ELIGIBLE}}", query(`SELECT 1 FROM {{lot}} WHERE {{lot.biaoduanguid}}=:1 AND CAST({{lot.pingbiaoisend}} AS VARCHAR)='1'
 AND COALESCE(CHAR_LENGTH(CAST({{lot.historydb_name}} AS VARCHAR)),0)=0 AND COALESCE(CAST({{lot.if_moved}} AS VARCHAR),'0')<>'1' FOR UPDATE`),
		"{{HISTORY_SCHEMA}}", query(xuguDemoHistorySchemaQuery),
		"{{MARK_MOVED}}", query(`UPDATE {{lot}} SET {{lot.historydb_name}}=:1,{{lot.if_moved}}='1' WHERE {{lot.biaoduanguid}}=:2`),
		"{{LOG_SUCCESS}}", query(`INSERT INTO {{log}}({{log.logcontent}},{{log.logtime}},{{log.error_line}},{{log.biaoduanguid}}) VALUES ('迁移成功',CURRENT_TIMESTAMP,'',:1)`),
		"{{LOG_FAILURE}}", query(`INSERT INTO {{log}}({{log.logcontent}},{{log.logtime}},{{log.error_line}},{{log.biaoduanguid}}) VALUES ('迁移失败',CURRENT_TIMESTAMP,'',:1)`),
		"{{LOG_ERROR}}", query(`INSERT INTO {{error_log}}({{error_log.errorcontent}},{{error_log.errortime}},{{error_log.tablename}},{{error_log.biaoduanguid}}) VALUES (:1,CURRENT_TIMESTAMP,:2,:3)`),
	).Replace(xuguDemoMoveDataToHistoryBody)
	return newXuguProcedure(schema, "proc_pb_movedata2historydb", "", xuguDemoLotParameters, body)
}

const xuguDemoMoveDataToHistoryBody = `
 v_eligible INT;
 v_archive_schema VARCHAR(128);
 v_archive_schema_name VARCHAR(128);
 v_archive_schema_id INT;
 v_source_schema_id INT;
 v_schema_count INT;
 v_archive_table_id INT;
 v_archive_table_name VARCHAR(128);
 v_table_count INT;
 v_source_columns VARCHAR(32767);
 v_archive_columns VARCHAR(32767);
 v_column_count INT;
 v_missing_columns INT;
 v_source_table VARCHAR(512);
 v_archive_table VARCHAR(512);
 v_where VARCHAR(512);
 v_expected BIGINT;
 v_changed BIGINT;
 v_failed_table VARCHAR(128);
 v_failure VARCHAR(4000);
 CURSOR move_tables IS
  SELECT t.TABLE_ID AS relation_id,t.TABLE_NAME AS relation_name,MIN(c.COL_NAME) AS lot_column,COUNT(*) AS lot_count
  FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
  JOIN ALL_COLUMNS c ON c.DB_ID=t.DB_ID AND c.TABLE_ID=t.TABLE_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME={{SCHEMA}} AND t.TABLE_TYPE IN (0,1) AND t.TEMP_TYPE=0 AND t.ENA_TRANS=TRUE
   AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE AND LOWER(c.COL_NAME)='biaoduanguid'
   AND LOWER(t.TABLE_NAME) NOT IN ('pingbiao_biaoduan','pingbiao_pw_logininfo','pingbiao_movedatalog',
    'pingbiao_movedataerror','pingbiao_meeting','pingbiao_buzhoulist')
  GROUP BY t.TABLE_ID,t.TABLE_NAME ORDER BY t.TABLE_NAME;
BEGIN
 {{LOOKUP}}
 SAVEPOINT dbgold_history_move;
 BEGIN
  v_failed_table := 'pingbiao_biaoduan';
  BEGIN
   EXECUTE IMMEDIATE {{LOT_ELIGIBLE}} INTO v_eligible USING p_biaoduanguid;
  EXCEPTION WHEN NO_DATA_FOUND THEN
   v_eligible := 0;
  END;
  IF v_eligible=1 THEN
   v_failed_table := 'pingbiao_historydbconfig';
   BEGIN
    EXECUTE IMMEDIATE {{HISTORY_SCHEMA}} INTO v_archive_schema;
   EXCEPTION WHEN NO_DATA_FOUND THEN
    v_archive_schema := NULL;
   END;
   IF COALESCE(CHAR_LENGTH(v_archive_schema),0)>0 THEN
    SELECT COUNT(*),MIN(SCHEMA_ID),MIN(SCHEMA_NAME) INTO v_schema_count,v_archive_schema_id,v_archive_schema_name FROM ALL_SCHEMAS
    WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=v_archive_schema;
    SELECT SCHEMA_ID INTO v_source_schema_id FROM ALL_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME={{SCHEMA}};
    IF v_schema_count<>1 OR v_archive_schema_id=v_source_schema_id THEN
     RAISE_APPLICATION_ERROR(-20001,'Invalid archive schema: '||v_archive_schema);
    END IF;
    FOR moving IN move_tables LOOP
     v_failed_table := moving.relation_name;
     IF moving.lot_count<>1 THEN
      RAISE_APPLICATION_ERROR(-20001,'Ambiguous BiaoDuanGuid in '||v_failed_table);
     END IF;
     SELECT COUNT(*),MIN(TABLE_ID),MIN(TABLE_NAME) INTO v_table_count,v_archive_table_id,v_archive_table_name
     FROM ALL_TABLES WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_ID=v_archive_schema_id AND TABLE_TYPE IN (0,1)
      AND TEMP_TYPE=0 AND ENA_TRANS=TRUE AND LOWER(TABLE_NAME)=LOWER(moving.relation_name);
     IF v_table_count<>1 THEN
      RAISE_APPLICATION_ERROR(-20001,'Missing or ambiguous archive relation: '||v_failed_table);
     END IF;
     SELECT COUNT(*) INTO v_table_count FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
     WHERE t.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME={{SCHEMA}} AND t.TABLE_TYPE IN (0,1)
      AND t.TEMP_TYPE=0 AND LOWER(t.TABLE_NAME)=LOWER(moving.relation_name);
     IF v_table_count<>1 THEN
      RAISE_APPLICATION_ERROR(-20001,'Multiple source relations match archive relation: '||v_archive_table_name);
     END IF;
     v_source_table := {{QUALIFIER}}||'"'||REPLACE(moving.relation_name,'"','""')||'"';
     v_archive_table := '"'||REPLACE(v_archive_schema_name,'"','""')||'"."'||REPLACE(v_archive_table_name,'"','""')||'"';
     EXECUTE IMMEDIATE 'LOCK TABLE '||v_source_table||' IN EXCLUSIVE MODE';
     EXECUTE IMMEDIATE 'LOCK TABLE '||v_archive_table||' IN EXCLUSIVE MODE';
     SELECT LISTAGG('"'||REPLACE(src.COL_NAME,'"','""')||'"',',') WITHIN GROUP (ORDER BY src.COL_NO),
      LISTAGG('"'||REPLACE(dst.col_name,'"','""')||'"',',') WITHIN GROUP (ORDER BY src.COL_NO),
      COUNT(*), SUM(CASE WHEN dst.matches=1 THEN 0 ELSE 1 END)
     INTO v_source_columns,v_archive_columns,v_column_count,v_missing_columns
     FROM ALL_COLUMNS src LEFT JOIN (
      SELECT LOWER(c.COL_NAME) AS folded,MIN(c.COL_NAME) AS col_name,COUNT(*) AS matches FROM ALL_COLUMNS c
      WHERE c.DB_ID=CURRENT_DB_ID AND c.TABLE_ID=v_archive_table_id AND COALESCE(c.IS_HIDE,FALSE)=FALSE
       AND COALESCE(c.DELETED,FALSE)=FALSE AND COALESCE(c.IS_VIRTUAL,FALSE)=FALSE GROUP BY LOWER(c.COL_NAME)
     ) dst ON dst.folded=LOWER(src.COL_NAME)
     WHERE src.DB_ID=CURRENT_DB_ID AND src.TABLE_ID=moving.relation_id AND COALESCE(src.IS_HIDE,FALSE)=FALSE
      AND COALESCE(src.DELETED,FALSE)=FALSE AND COALESCE(src.IS_VIRTUAL,FALSE)=FALSE;
     IF v_column_count=0 OR v_missing_columns<>0 THEN
      RAISE_APPLICATION_ERROR(-20001,'Missing or ambiguous archive columns in '||v_archive_table_name);
     END IF;
     v_where := ' WHERE "'||REPLACE(moving.lot_column,'"','""')||'"=:1';
     EXECUTE IMMEDIATE 'SELECT COUNT(*) FROM '||v_source_table||v_where INTO v_expected USING p_biaoduanguid;
     EXECUTE IMMEDIATE 'INSERT INTO '||v_archive_table||' ('||v_archive_columns||') SELECT '
      ||v_source_columns||' FROM '||v_source_table||v_where USING p_biaoduanguid;
     v_changed := SQL%ROWCOUNT;
     IF v_changed<>v_expected THEN
      RAISE_APPLICATION_ERROR(-20001,'Archive row count differs for '||v_archive_table_name);
     END IF;
    END LOOP;
    FOR moving IN move_tables LOOP
     IF LOWER(moving.relation_name)<>'pingbiao_kaibiaotoubiao' THEN
      v_failed_table := moving.relation_name;
      v_source_table := {{QUALIFIER}}||'"'||REPLACE(moving.relation_name,'"','""')||'"';
      v_where := ' WHERE "'||REPLACE(moving.lot_column,'"','""')||'"=:1';
      EXECUTE IMMEDIATE 'DELETE FROM '||v_source_table||v_where USING p_biaoduanguid;
     END IF;
    END LOOP;
    v_failed_table := 'pingbiao_biaoduan';
    EXECUTE IMMEDIATE {{MARK_MOVED}} USING v_archive_schema,p_biaoduanguid;
   END IF;
  END IF;
  v_failed_table := 'pingbiao_movedatalog';
  EXECUTE IMMEDIATE {{LOG_SUCCESS}} USING p_biaoduanguid;
 EXCEPTION WHEN OTHERS THEN
  v_failure := SQLERRM;
 END;
 IF v_failure IS NOT NULL THEN
  ROLLBACK TO SAVEPOINT dbgold_history_move;
  EXECUTE IMMEDIATE {{LOG_ERROR}} USING v_failure,v_failed_table,p_biaoduanguid;
  EXECUTE IMMEDIATE {{LOG_FAILURE}} USING p_biaoduanguid;
 END IF;
 RELEASE SAVEPOINT dbgold_history_move;
END;`

func xuguDemoMoveAllToHistory(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"lot", demoHistoryMain, strings.Fields("biaoduanguid pingbiaoisend historydb_name if_moved kaibiaodate")},
		{"config", demoHistoryConfig, strings.Fields("historydb_name isnowuse dbtype")},
	}
	declarations, lookup, identifiers := xuguRoutineBindings(schema, tables)
	call := "CALL " + dialect.NewXugu().QualifyTable(schema, "proc_pb_movedata2historydb") + "(:1)"
	body := declarations + strings.NewReplacer(
		"{{LOOKUP}}", lookup,
		"{{HISTORY_SCHEMA}}", xuguRoutineQuery(xuguDemoHistorySchemaQuery, identifiers),
		"{{CALL}}", xuguRoutineSQLLiteral(call),
		"{{ELIGIBLE_LOTS}}", xuguRoutineQuery(`SELECT {{lot.biaoduanguid}} FROM {{lot}}
 WHERE COALESCE(CHAR_LENGTH(CAST({{lot.historydb_name}} AS VARCHAR)),0)=0
  AND COALESCE(CAST({{lot.if_moved}} AS VARCHAR),'0')<>'1'
  AND EXTRACT(DAY FROM (CURRENT_DATE-CAST({{lot.kaibiaodate}} AS DATE)))>
   CASE WHEN CAST({{lot.pingbiaoisend}} AS VARCHAR)='1' THEN 28 ELSE 90 END
 ORDER BY {{lot.biaoduanguid}}`, identifiers),
	).Replace(`
 v_archive_schema VARCHAR(128);
 v_lot VARCHAR(4000);
 v_lots SYS_REFCURSOR;
BEGIN
 {{LOOKUP}}
 BEGIN
  EXECUTE IMMEDIATE {{HISTORY_SCHEMA}} INTO v_archive_schema;
 EXCEPTION WHEN NO_DATA_FOUND THEN
  RETURN;
 END;
 IF COALESCE(CHAR_LENGTH(v_archive_schema),0)>0 THEN
  OPEN v_lots FOR {{ELIGIBLE_LOTS}};
  LOOP
   FETCH v_lots INTO v_lot;
   EXIT WHEN v_lots%NOTFOUND;
   EXECUTE IMMEDIATE {{CALL}} USING v_lot;
  END LOOP;
  CLOSE v_lots;
 END IF;
END;`)
	return newXuguProcedure(schema, "proc_pingbiao_movealldata2historydb", "", "", body)
}
