package target

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
)

func xuguBaseProcedures(schema string) []xuguRoutineSpec {
	return []xuguRoutineSpec{
		xuguWorkflowMove(schema, false),
		xuguWorkflowMove(schema, true),
		xuguCreatePVI(schema),
		xuguAutoMarkCount(schema),
		xuguProcurement(schema),
		xuguDeletePVI(schema),
		xuguDeleteNotice(schema),
	}
}

// Xugu native dynamic SQL accepts numbered binds and supplies repeated
// occurrences of one placeholder from the same argument.
var xuguPresetBind = regexp.MustCompile(`\$([0-9]+)`)

func xuguPresetBinds(sql string) string {
	return xuguPresetBind.ReplaceAllString(sql, `:${1}`)
}

func xuguExec(query string, identifiers map[string]string, args ...string) string {
	statement := " EXECUTE IMMEDIATE " + xuguRoutineQuery(query, identifiers)
	if len(args) > 0 {
		statement += " USING " + strings.Join(args, ", ")
	}
	return statement + ";\n"
}

func xuguTableColumns(alias string, columns []string, qualifier string) string {
	var names []string
	for _, column := range columns {
		names = append(names, qualifier+"{{"+alias+"."+column+"}}")
	}
	return strings.Join(names, ",")
}

func xuguWorkflowMove(schema string, toMain bool) xuguRoutineSpec {
	name, tag := compatibilityProcedureName, "1"
	if toMain {
		name, tag = compatibilityMainProcedureName, ""
	}
	tables := []pgProcedureTable{{"pvi", "workflow_pvi", strings.Fields("processversioninstanceguid mainpviguid tag")}}
	for i, spec := range changeDataToHistoryTables {
		suffix := strconv.Itoa(i + 1)
		tables = append(tables, pgProcedureTable{"src" + suffix, spec.source, spec.columns},
			pgProcedureTable{"dst" + suffix, spec.history, spec.columns})
	}
	decl, lookup, ids := xuguRoutineWritableBindings(schema, tables)
	var body strings.Builder
	body.WriteString(decl + ` v_instances SYS_REFCURSOR;
 v_guid VARCHAR(128);
 v_added BIGINT;
 v_removed BIGINT;
 v_root BOOLEAN;
BEGIN
 IF p_processversioninstanceguid IS NULL OR p_processversioninstanceguid='' THEN
  RAISE_APPLICATION_ERROR(-20001,'A process GUID is required');
 END IF;
` + lookup)
	// Xugu cannot compose DELETE RETURNING with a data-modifying CTE. Protect
	// each source/destination pair from concurrent writes between copy and
	// delete, using one lock order for both directions.
	body.WriteString(xuguExec("LOCK TABLE {{pvi}} IN EXCLUSIVE MODE", ids))
	for _, table := range tables[1:] {
		body.WriteString(xuguExec("LOCK TABLE {{"+table.alias+"}} IN EXCLUSIVE MODE", ids))
	}
	body.WriteString(" OPEN v_instances FOR " + xuguRoutineQuery(`SELECT DISTINCT p.{{pvi.processversioninstanceguid}}
 FROM {{pvi}} AS p WHERE p.{{pvi.mainpviguid}}=:1 AND p.{{pvi.processversioninstanceguid}}<>:1
 ORDER BY p.{{pvi.processversioninstanceguid}}`, ids) + ` USING p_processversioninstanceguid;
 LOOP
  FETCH v_instances INTO v_guid;
  v_root := v_instances%NOTFOUND;
  IF v_root THEN
   v_guid := p_processversioninstanceguid;
  END IF;
`)
	for i, spec := range changeDataToHistoryTables {
		suffix := strconv.Itoa(i + 1)
		src, dst := "src"+suffix, "dst"+suffix
		if toMain {
			src, dst = dst, src
		}
		srcKey := "{{" + src + "." + spec.key + "}}"
		insertSQL := "INSERT INTO {{" + dst + "}} (" + xuguTableColumns(dst, spec.columns, "") + ") SELECT " +
			xuguTableColumns(src, spec.columns, "s.") + " FROM {{" + src + "}} AS s WHERE s." + srcKey + "=:1"
		body.WriteString(xuguExec(insertSQL, ids, "v_guid"))
		body.WriteString(" v_added := SQL%ROWCOUNT;\n")
		body.WriteString(xuguExec("DELETE FROM {{"+src+"}} WHERE "+srcKey+"=:1", ids, "v_guid"))
		body.WriteString(` v_removed := SQL%ROWCOUNT;
 IF v_added<>v_removed THEN
  RAISE_APPLICATION_ERROR(-20001,'Workflow move inserted and deleted different row counts');
 END IF;
`)
	}
	body.WriteString(" EXIT WHEN v_root;\n")
	body.WriteString(xuguExec("UPDATE {{pvi}} SET {{pvi.tag}}="+xuguRoutineSQLLiteral(tag)+
		" WHERE {{pvi.processversioninstanceguid}}=:1 AND {{pvi.mainpviguid}}=:2", ids, "v_guid", "p_processversioninstanceguid"))
	body.WriteString(" END LOOP;\n CLOSE v_instances;\nEND;")
	return newXuguProcedure(schema, name, "", "p_processversioninstanceguid VARCHAR", body.String())
}

func xuguCreatePVI(schema string) xuguRoutineSpec {
	decl, lookup, ids := xuguRoutineWritableBindings(schema, createPVITables)
	ids["uuid"] = xuguRoutineSQLLiteral("TRANSLATE(GEN_RANDOM_UUID(),'ABCDEF','abcdef')")
	var replacements []string
	for name, query := range createPVIQueries {
		query = strings.ReplaceAll(query, "{{uuid}}::varchar", "{{uuid}}")
		query = strings.ReplaceAll(query, "::text", "")
		replacements = append(replacements, "{{"+name+"}}", xuguRoutineQuery(xuguPresetBinds(query), ids))
	}
	for _, table := range createPVITables[7:] {
		prefix := "INSERT INTO {{" + table.alias + "}} (" + xuguTableColumns(table.alias, table.columns, "") + ") "
		replacements = append(replacements, "{{INSERT_"+strings.ToUpper(table.alias)+"}}", xuguRoutineQuery(prefix, ids))
	}
	body := strings.TrimPrefix(createPVIBody, "DECLARE\n")
	body = strings.Replace(body, pgProcedureIdentifierDeclarations, decl, 1)
	body = strings.Replace(body, pgProcedureResolveIdentifiers, lookup, 1)
	body = strings.NewReplacer(
		"EXECUTE ", "EXECUTE IMMEDIATE ", "INTO STRICT ", "INTO ",
		"{{CAT}}.statement_timestamp()::timestamp", "CURRENT_TIMESTAMP",
		"{{CAT}}.strpos(handle_url,'?')", "INSTR(handle_url,CHR(63))", "'?'", "CHR(63)",
	).Replace(body)
	body = xuguCreatePVIError.ReplaceAllStringFunc(body, func(clause string) string {
		message := xuguCreatePVIError.FindStringSubmatch(clause)[1]
		return "EXCEPTION WHEN NO_DATA_FOUND THEN RAISE_APPLICATION_ERROR(-20001,'" + message +
			"'); WHEN TOO_MANY_ROWS THEN RAISE_APPLICATION_ERROR(-20001,'" + message + "');"
	})
	body = xuguRaiseException.ReplaceAllString(body, "RAISE_APPLICATION_ERROR(-20001,'$1');")
	body = xuguCreatePVIUUID.ReplaceAllString(body, "$1 := TRANSLATE(GEN_RANDOM_UUID(),'ABCDEF','abcdef');")
	// Replace only the numbered binds in the fixed VALUES templates. Other
	// replacements already contain Xugu query expressions.
	body = strings.NewReplacer(replacements...).Replace(xuguPresetBinds(body))
	parameters := "p_processguid VARCHAR, p_processversioninstanceguid VARCHAR, p_userguid VARCHAR, p_username VARCHAR, p_workitemguid VARCHAR, p_ouguid VARCHAR, p_handleurl IN OUT VARCHAR DEFAULT NULL"
	return newXuguProcedure(schema, "createpvi", "", parameters, body)
}

var xuguCreatePVIError = regexp.MustCompile(`EXCEPTION WHEN NO_DATA_FOUND OR TOO_MANY_ROWS THEN\s+RAISE EXCEPTION '([^']+)';`)
var xuguRaiseException = regexp.MustCompile(`RAISE EXCEPTION '([^']+)';`)
var xuguCreatePVIUUID = regexp.MustCompile(`EXECUTE IMMEDIATE \{\{UUID_QUERY\}\} INTO ([a-z_]+);`)

func xuguAutoMarkCount(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"examuser", "examuserlist", strings.Fields("examguid userguid code enddate examispass")},
		{"exam", "examlist", strings.Fields("examguid singlescore multiscore judgescore")},
		{"question", "examquestionlist", strings.Fields("examguid subjectguid ischeck")},
		{"result", "examresultlist", strings.Fields("examguid userguid subjectguid answerid")},
		{"answer", "examanswer", strings.Fields("subjectguid isright answerguid")},
	}
	decl, lookup, ids := xuguRoutineWritableBindings(schema, tables)
	const userMatch = ` WHERE u.{{examuser.examguid}}=:1 AND u.{{examuser.userguid}}=:2`
	const updateScore = `UPDATE {{examuser}} AS u SET {{examuser.code}}=:1`
	updateMatch := strings.NewReplacer(":1", ":2", ":2", ":3").Replace(userMatch)
	completeScore := updateScore + `, {{examuser.enddate}}=CAST(CURRENT_TIMESTAMP AS TIMESTAMP(0)), {{examuser.examispass}}=`
	queries := map[string]string{
		"INITIAL_SCORE": `SELECT u.{{examuser.code}} FROM {{examuser}} AS u` + userMatch + ` FOR UPDATE`,
		"RESPONSES": `SELECT r.{{result.subjectguid}},r.{{result.answerid}},q.{{question.ischeck}}
 FROM {{result}} AS r JOIN {{question}} AS q ON q.{{question.examguid}}=r.{{result.examguid}}
 AND q.{{question.subjectguid}}=r.{{result.subjectguid}}
 WHERE q.{{question.examguid}}=:1 AND r.{{result.userguid}}=:2 AND q.{{question.ischeck}} IN ('0','1','2')`,
		"QUESTION_SCORE": `SELECT CASE :1 WHEN '0' THEN e.{{exam.singlescore}} WHEN '1' THEN e.{{exam.multiscore}}
 WHEN '2' THEN e.{{exam.judgescore}} END FROM {{exam}} AS e WHERE e.{{exam.examguid}}=:2`,
		"ANSWER_COUNTS": `SELECT COUNT(*),COUNT(CASE WHEN INSTR(:1,a.{{answer.answerguid}})>0 THEN 1 END)
 FROM {{answer}} AS a WHERE a.{{answer.subjectguid}}=:2 AND a.{{answer.isright}}='1'`,
		"MARK_NO_THRESHOLD": completeScore + "'2'" + updateMatch,
		"MARK_FAILED":       completeScore + "'0'" + updateMatch,
		"MARK_PASSED":       completeScore + "'1'" + updateMatch,
		"SAVE_SCORE":        updateScore + updateMatch,
	}
	const declarations = ` accumulated_score INTEGER;
 question_score INTEGER;
 right_count BIGINT;
 matched_count BIGINT;
 initial_score SYS_REFCURSOR;
 responses SYS_REFCURSOR;
 subject_guid VARCHAR;
 answer_id VARCHAR;
 question_type VARCHAR;
`
	const statements = ` OPEN initial_score FOR {{INITIAL_SCORE}} USING p_examguid,p_userguid;
 FETCH initial_score INTO accumulated_score;
 IF initial_score%NOTFOUND THEN
  CLOSE initial_score;
  RETURN;
 END IF;
 CLOSE initial_score;
 OPEN responses FOR {{RESPONSES}} USING p_examguid,p_userguid;
 LOOP
  FETCH responses INTO subject_guid,answer_id,question_type;
  EXIT WHEN responses%NOTFOUND;
  BEGIN
   EXECUTE IMMEDIATE {{QUESTION_SCORE}} INTO question_score USING question_type,p_examguid;
  EXCEPTION WHEN NO_DATA_FOUND THEN
   RAISE_APPLICATION_ERROR(-20001,'automarkcount: expected one examlist scoring record');
  WHEN TOO_MANY_ROWS THEN
   RAISE_APPLICATION_ERROR(-20001,'automarkcount: expected one examlist scoring record');
  END;
  IF question_score IS NULL THEN
   RAISE_APPLICATION_ERROR(-20001,'automarkcount: examlist score is missing');
  END IF;
  EXECUTE IMMEDIATE {{ANSWER_COUNTS}} INTO right_count,matched_count USING answer_id,subject_guid;
  IF right_count=matched_count THEN
   accumulated_score := accumulated_score+question_score;
  END IF;
  IF p_passcode=0 THEN
   EXECUTE IMMEDIATE {{MARK_NO_THRESHOLD}} USING accumulated_score,p_examguid,p_userguid;
  ELSIF p_passcode>accumulated_score THEN
   EXECUTE IMMEDIATE {{MARK_FAILED}} USING accumulated_score,p_examguid,p_userguid;
  ELSIF accumulated_score>=p_passcode AND p_passcode>0 THEN
   EXECUTE IMMEDIATE {{MARK_PASSED}} USING accumulated_score,p_examguid,p_userguid;
  ELSE
   EXECUTE IMMEDIATE {{SAVE_SCORE}} USING accumulated_score,p_examguid,p_userguid;
  END IF;
 END LOOP;`
	var replacements []string
	for key, query := range queries {
		replacements = append(replacements, "{{"+key+"}}", xuguRoutineQuery(query, ids))
	}
	body := decl + declarations + "BEGIN\n" + lookup + strings.NewReplacer(replacements...).Replace(statements) + "\n CLOSE responses;\nEND;"
	return newXuguProcedure(schema, "automarkcount", "", "p_examguid VARCHAR, p_userguid VARCHAR, p_passcode INTEGER", body)
}

func xuguProcurement(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"lot", "cg_biaoduaninfo", strings.Fields("biaoduanguid isweizbrtuibzj weizbrtuibzjdate")},
		{"link", "cg_zbgsandbd", strings.Fields("gonggaoguid biaoduanguid")},
		{"award", "cg_zhongbiaodetail", strings.Fields("biaoduanguid danweiguid")},
		{"bidder", "cg_toubiaodanwei", strings.Fields("biaoduanguid danweiguid iszhongbiao bzjisback")},
	}
	decl, lookup, ids := xuguRoutineWritableBindings(schema, tables)
	queries := []string{
		`UPDATE {{lot}} AS lot SET {{lot.isweizbrtuibzj}}='1', {{lot.weizbrtuibzjdate}}=CURRENT_TIMESTAMP
 WHERE EXISTS (SELECT 1 FROM {{link}} AS lnk WHERE lnk.{{link.gonggaoguid}}=:1
 AND lnk.{{link.biaoduanguid}}=lot.{{lot.biaoduanguid}})`,
		`UPDATE {{bidder}} AS bidder SET {{bidder.iszhongbiao}}='1'
 WHERE CHAR_LENGTH(bidder.{{bidder.danweiguid}})>0 AND EXISTS (
 SELECT 1 FROM {{award}} AS award JOIN {{link}} AS lnk ON lnk.{{link.biaoduanguid}}=award.{{award.biaoduanguid}}
 WHERE lnk.{{link.gonggaoguid}}=:1 AND award.{{award.biaoduanguid}}=bidder.{{bidder.biaoduanguid}}
 AND award.{{award.danweiguid}}=bidder.{{bidder.danweiguid}})`,
		`UPDATE {{bidder}} AS bidder SET {{bidder.bzjisback}}='1'
 WHERE CHAR_LENGTH(bidder.{{bidder.danweiguid}})>0
 AND EXISTS (SELECT 1 FROM {{award}} AS award JOIN {{link}} AS lnk ON lnk.{{link.biaoduanguid}}=award.{{award.biaoduanguid}}
 WHERE lnk.{{link.gonggaoguid}}=:1 AND award.{{award.biaoduanguid}}=bidder.{{bidder.biaoduanguid}}
 AND CHAR_LENGTH(award.{{award.danweiguid}})>0)
 AND NOT EXISTS (SELECT 1 FROM {{award}} AS award WHERE award.{{award.biaoduanguid}}=bidder.{{bidder.biaoduanguid}}
 AND award.{{award.danweiguid}}=bidder.{{bidder.danweiguid}})`,
	}
	var body strings.Builder
	body.WriteString(decl + "BEGIN\n" + lookup)
	for _, query := range queries {
		body.WriteString(xuguExec(query, ids, "p_gonggaoguid"))
	}
	body.WriteString("END;")
	return newXuguProcedure(schema, "proc_cg_afterzbgs", "", "p_gonggaoguid VARCHAR", body.String())
}

func xuguDeleteNotice(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"notice", "cg_zhaobiaogginfo", strings.Fields("gonggaoguid pvi_guid")},
		{"lot", "cg_biaoduaninfo", strings.Fields("biaoduanguid gonggaoisselected")},
		{"link", "cg_zbggandbd", strings.Fields("gonggaoguid biaoduanguid")},
		{"qualification", "cg_zhaobiaogg_zizhireq", []string{"gonggaoguid"}},
	}
	decl, lookup, ids := xuguRoutineWritableBindings(schema, tables)
	var body strings.Builder
	body.WriteString(decl + " v_pvi_guid VARCHAR;\nBEGIN\n" + lookup)
	body.WriteString(" BEGIN\n EXECUTE IMMEDIATE " + xuguRoutineQuery(`SELECT notice.{{notice.pvi_guid}} FROM {{notice}} AS notice
 WHERE notice.{{notice.gonggaoguid}}=:1 FOR UPDATE`, ids) + ` INTO v_pvi_guid USING p_gonggaoguid;
 EXCEPTION WHEN NO_DATA_FOUND THEN
  v_pvi_guid := NULL;
 END;
`)
	for _, query := range []string{
		`UPDATE {{lot}} AS lot SET {{lot.gonggaoisselected}}='0' WHERE EXISTS (
 SELECT 1 FROM {{link}} AS lnk WHERE lnk.{{link.gonggaoguid}}=:1 AND lnk.{{link.biaoduanguid}}=lot.{{lot.biaoduanguid}})`,
		`DELETE FROM {{link}} WHERE {{link.gonggaoguid}}=:1`,
		`DELETE FROM {{qualification}} WHERE {{qualification.gonggaoguid}}=:1`,
		`DELETE FROM {{notice}} WHERE {{notice.gonggaoguid}}=:1`,
	} {
		body.WriteString(xuguExec(query, ids, "p_gonggaoguid"))
	}
	body.WriteString(" IF CHAR_LENGTH(v_pvi_guid)>0 THEN\n")
	body.WriteString(xuguExec("CALL "+dialect.NewXugu().QualifyTable(schema, deleteProcessVersionInstanceName)+"(:1)", ids, "v_pvi_guid"))
	body.WriteString(" END IF;\nEND;")
	return newXuguProcedure(schema, "proc_cg_gonggaoinfo_delete", "", "p_gonggaoguid VARCHAR", body.String())
}

func xuguDeletePVI(schema string) xuguRoutineSpec {
	const name = deleteProcessVersionInstanceName
	tables := []pgProcedureTable{
		{"attachinfo", "frame_attachinfo", []string{"cliengguid"}},
		{"attachstorage", "frame_attachstorage", []string{"cliengguid"}},
		{"activity", "workflow_activity_instance", []string{"processversioninstanceguid"}},
		{"activityhistory", "workflow_activity_instance_his", []string{"processversioninstanceguid"}},
		{"mistablerow", "workflow_pvi_mistablerow", []string{"pviguid"}},
		{"mistablerowhistory", "workflow_pvi_mistablerow_his", []string{"pviguid"}},
		{"material", "workflow_pvi_material", []string{"processversioninstanceguid"}},
		{"materialhistory", "workflow_pvi_material_his", []string{"processversioninstanceguid"}},
		{"transition", "workflow_transition_instance", []string{"processversioninstanceguid"}},
		{"transitionhistory", "workflow_transition_i_history", []string{"processversioninstanceguid"}},
		{"workitem", "workflow_workitem", []string{"processversioninstanceguid"}},
		{"workitemhistory", "workflow_workitem_history", []string{"processversioninstanceguid"}},
		{"opinion", "workflow_pvi_opinion", []string{"pviguid"}},
		{"opinionhistory", "workflow_pvi_opinion_his", []string{"pviguid"}},
		{"definition", "workflow_def", []string{"pviguid"}},
		{"context", "workflow_context_value", []string{"processversioninstanceguid"}},
		{"contexthistory", "workflow_context_value_history", []string{"processversioninstanceguid"}},
		{"message", "messages_center", []string{"pviguid"}},
		{"messagehistory", "messages_center_histroy", []string{"pviguid"}},
		{"pvi", "workflow_pvi", []string{"processversioninstanceguid", "mainpviguid"}},
	}
	decl, lookup, ids := xuguRoutineWritableBindings(schema, tables)
	var body strings.Builder
	body.WriteString(decl + ` v_instances SYS_REFCURSOR;
 v_guid VARCHAR;
 v_root BOOLEAN;
BEGIN
 IF p_dpviguid IS NULL OR p_dpviguid='' THEN
  RETURN;
 END IF;
` + lookup)
	body.WriteString(xuguExec("LOCK TABLE {{pvi}} IN EXCLUSIVE MODE", ids))
	body.WriteString(" OPEN v_instances FOR " + xuguRoutineQuery(`SELECT DISTINCT p.{{pvi.processversioninstanceguid}}
 FROM {{pvi}} AS p WHERE p.{{pvi.mainpviguid}}=:1 AND p.{{pvi.processversioninstanceguid}}<>:1
 ORDER BY p.{{pvi.processversioninstanceguid}}`, ids) + ` USING p_dpviguid;
 LOOP
  FETCH v_instances INTO v_guid;
  v_root := v_instances%NOTFOUND;
  IF v_root THEN
   v_guid := p_dpviguid;
  END IF;
`)
	for _, table := range tables {
		rootOnly := slices.Contains([]string{"message", "messagehistory"}, table.alias)
		if rootOnly {
			body.WriteString(" IF v_root THEN\n")
		}
		body.WriteString(xuguExec(fmt.Sprintf("DELETE FROM {{%s}} WHERE {{%s.%s}}=:1", table.alias, table.alias, table.columns[0]), ids, "v_guid"))
		if rootOnly {
			body.WriteString(" END IF;\n")
		}
	}
	body.WriteString(" EXIT WHEN v_root;\n END LOOP;\n CLOSE v_instances;\nEND;")
	return newXuguProcedure(schema, name, "", "p_dpviguid VARCHAR", body.String())
}
