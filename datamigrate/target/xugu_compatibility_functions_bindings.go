package target

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
)

// Resolve only the fixed business identifiers required by a preset. Reading
// the physical catalog at invocation keeps routines valid across table rebuilds.
func xuguRoutineBindings(schema string, tables []pgProcedureTable) (declarations, lookup string, identifiers map[string]string) {
	return xuguResolveRoutineBindings(schema, tables, true)
}

// Restrict mutations to real transactional target tables. A writable view
// can redirect the same DML to dependencies outside the target schema.
func xuguRoutineWritableBindings(schema string, tables []pgProcedureTable) (declarations, lookup string, identifiers map[string]string) {
	return xuguResolveRoutineBindings(schema, tables, false)
}

func xuguResolveRoutineBindings(schema string, tables []pgProcedureTable, readViews bool) (declarations, lookup string, identifiers map[string]string) {
	schemaName := xuguRoutineSQLLiteral(schema)
	schemaIdent := xuguRoutineSQLLiteral(dialect.NewXugu().QuoteIdent(schema))
	identifiers = map[string]string{
		"schema":      schemaIdent,
		"schema_name": xuguRoutineSQLLiteral(schemaName),
	}
	if len(tables) == 0 {
		return "", "", identifiers
	}
	var decl, body strings.Builder
	decl.WriteString(" v_matches BIGINT;\n v_obj_id INTEGER;\n v_obj_kind INTEGER;\n v_obj_name VARCHAR(128);\n")
	for _, table := range tables {
		tableName := xuguRoutineSQLLiteral(table.name)
		tableVar := "v_table_" + table.alias
		identifiers[table.alias] = tableVar
		fmt.Fprintf(&decl, " %s VARCHAR(520);\n", tableVar)
		tableFilter := " AND t.ENA_TRANS=TRUE"
		viewMatches := ""
		if readViews {
			tableFilter = ""
			viewMatches = fmt.Sprintf(`
  UNION ALL
  SELECT v.VIEW_ID, 1, v.VIEW_NAME
  FROM ALL_VIEWS v JOIN ALL_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=%s AND LOWER(v.VIEW_NAME)=%s`, schemaName, tableName)
		}
		fmt.Fprintf(&body, ` SELECT COUNT(*), MIN(obj_id), MIN(obj_kind), MIN(obj_name)
 INTO v_matches, v_obj_id, v_obj_kind, v_obj_name
 FROM (
  SELECT t.TABLE_ID AS obj_id, 0 AS obj_kind, t.TABLE_NAME AS obj_name
  FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID
  WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=%[1]s AND LOWER(t.TABLE_NAME)=%[2]s
    AND t.TABLE_TYPE IN (0,1) AND t.TEMP_TYPE=0%[6]s%[7]s
 ) objs;
 IF v_matches<>1 THEN
  RAISE_APPLICATION_ERROR(-20001, 'Missing or ambiguous target relation: %[3]s');
 END IF;
 %[4]s := %[5]s || '."' || REPLACE(v_obj_name,'"','""') || '"';
`, schemaName, tableName, table.name, tableVar, schemaIdent, tableFilter, viewMatches)
		if len(table.columns) == 0 {
			continue
		}
		columns := make([]string, len(table.columns))
		for i, column := range table.columns {
			columns[i] = xuguRoutineSQLLiteral(column)
		}
		columnNames := strings.Join(columns, ",")
		viewColumns := ""
		if readViews {
			viewColumns = `
  UNION ALL
  SELECT c.COL_NAME FROM ALL_VIEW_COLUMNS c
  WHERE v_obj_kind=1 AND c.DB_ID=CURRENT_DB_ID AND c.VIEW_ID=v_obj_id AND LOWER(c.COL_NAME) IN (` + columnNames + `)`
		}
		fmt.Fprintf(&body, ` FOR named_column IN (
  SELECT c.COL_NAME FROM ALL_COLUMNS c
  WHERE v_obj_kind=0 AND c.DB_ID=CURRENT_DB_ID AND c.TABLE_ID=v_obj_id AND LOWER(c.COL_NAME) IN (%[1]s)
   AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE%[2]s
 ) LOOP
  CASE LOWER(named_column.COL_NAME)
`, columnNames, viewColumns)
		for _, column := range table.columns {
			columnVar := "v_col_" + table.alias + "_" + column
			identifiers[table.alias+"."+column] = columnVar
			fmt.Fprintf(&decl, " %s VARCHAR(260);\n", columnVar)
			fmt.Fprintf(&body, `   WHEN %[1]s THEN
    IF %[2]s IS NOT NULL THEN
     RAISE_APPLICATION_ERROR(-20001, 'Ambiguous target column: %[3]s.%[4]s');
    END IF;
    %[2]s := '"' || REPLACE(named_column.COL_NAME,'"','""') || '"';
`, xuguRoutineSQLLiteral(column), columnVar, table.name, column)
		}
		body.WriteString("  END CASE;\n END LOOP;\n")
		for _, column := range table.columns {
			fmt.Fprintf(&body, ` IF %s IS NULL THEN
  RAISE_APPLICATION_ERROR(-20001, 'Missing target column: %s.%s');
 END IF;
`, identifiers[table.alias+"."+column], table.name, column)
		}
	}
	return decl.String(), body.String(), identifiers
}

// Values inside a routine's SQL are supplied by EXECUTE IMMEDIATE USING.
// Expressions emitted here contain only static SQL or quoted catalog names.
func xuguRoutineQuery(query string, identifiers map[string]string) string {
	var fragments []string
	start := 0
	for _, match := range pgProcedureIdentifier.FindAllStringSubmatchIndex(query, -1) {
		if match[0] > start {
			fragments = append(fragments, xuguRoutineSQLLiteral(query[start:match[0]]))
		}
		token := query[match[2]:match[3]]
		expression, ok := identifiers[token]
		if !ok {
			panic("unknown Xugu compatibility routine identifier: " + token)
		}
		fragments = append(fragments, expression)
		start = match[1]
	}
	if start < len(query) {
		fragments = append(fragments, xuguRoutineSQLLiteral(query[start:]))
	}
	return strings.Join(fragments, " || ")
}

func xuguFunctionScalarQuery(schema string, tables []pgProcedureTable, resultType, query, args string) string {
	decl, lookup, identifiers := xuguRoutineBindings(schema, tables)
	if args != "" {
		args = " USING " + args
	}
	return decl + " result_value " + resultType + ";\nBEGIN\n" + lookup +
		" EXECUTE IMMEDIATE " + xuguRoutineQuery(query, identifiers) + " INTO result_value" + args + ";\n" +
		" RETURN result_value;\nEND;"
}
