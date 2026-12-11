package handler

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

type queryDefinition struct {
	Definition string `json:"definition"`
	Format     string `json:"format"`
}

type metaDefinitionQuery struct {
	query        string
	labels       []string // Populated for catalog properties without a single native source text.
	sourceColumn int
}

func sourceText(query string) metaDefinitionQuery { return metaDefinitionQuery{query: query} }
func catalogText(query string, labels ...string) metaDefinitionQuery {
	return metaDefinitionQuery{query: query, labels: labels}
}

func mysqlDefinition(p metadataParams) metaDefinitionQuery {
	switch p.kind {
	case "table", "view", "function", "procedure", "trigger":
		sourceColumn := 1
		if p.kind == "function" || p.kind == "procedure" || p.kind == "trigger" {
			sourceColumn = 2
		}
		return metaDefinitionQuery{query: "SHOW CREATE " + metadataKind(p.kind) + " " + quoteQueryMySQL(p.namespace) + "." + quoteQueryMySQL(p.name), sourceColumn: sourceColumn}
	case "index":
		return catalogText(`SELECT index_type,non_unique,seq_in_index,column_name,collation,sub_part FROM information_schema.statistics
 WHERE table_schema=:namespace AND table_name=:parent AND index_name=:name ORDER BY seq_in_index`, "类型", "非唯一", "顺序", "列", "排序", "前缀长度")
	case "constraint":
		return catalogText(`SELECT tc.constraint_type,kc.column_name,kc.referenced_table_schema,kc.referenced_table_name,kc.referenced_column_name
 FROM information_schema.table_constraints tc LEFT JOIN information_schema.key_column_usage kc
 ON kc.constraint_schema=tc.constraint_schema AND kc.table_name=tc.table_name AND kc.constraint_name=tc.constraint_name
 WHERE tc.table_schema=:namespace AND tc.table_name=:parent AND tc.constraint_name=:name ORDER BY kc.ordinal_position`,
			"类型", "列", "引用库", "引用表", "引用列")
	}
	return metaDefinitionQuery{}
}

func pgDefinition(p metadataParams) metaDefinitionQuery {
	switch p.kind {
	case "function", "procedure":
		return sourceText(`SELECT pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
 WHERE n.nspname=:namespace AND p.proname=:name AND oidvectortypes(p.proargtypes)=:signature`)
	case "view", "materialized_view":
		return sourceText(`SELECT pg_get_viewdef(c.oid,true)` + pgMetaRelations + ` WHERE n.nspname=:namespace AND c.relname=:name AND c.relkind IN ('v','m')`)
	case "index":
		return sourceText(`SELECT pg_get_indexdef(i.oid) FROM pg_class i JOIN pg_index k ON k.indexrelid=i.oid
 JOIN pg_class c ON c.oid=k.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace AND i.relname=:name AND c.relname=:parent`)
	case "constraint":
		return sourceText(`SELECT pg_get_constraintdef(k.oid,true) FROM pg_constraint k JOIN pg_class c ON c.oid=k.conrelid
 JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace AND c.relname=:parent AND k.conname=:name`)
	case "trigger":
		return sourceText(`SELECT pg_get_triggerdef(t.oid) FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
 JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace AND c.relname=:parent AND t.tgname=:name`)
	case "sequence":
		return catalogText(`SELECT data_type,start_value,minimum_value,maximum_value,increment,cycle_option FROM information_schema.sequences
 WHERE sequence_schema=:namespace AND sequence_name=:name`, "类型", "起始", "最小", "最大", "增量", "循环")
	case "table":
		return catalogText(`SELECT a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull,pg_get_expr(d.adbin,d.adrelid),
 col_description(c.oid,a.attnum) FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace
 LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
 WHERE n.nspname=:namespace AND c.relname=:name AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`,
			"列", "类型", "非空", "默认表达式", "注释")
	}
	return metaDefinitionQuery{}
}

func sqlServerDefinition(p metadataParams) metaDefinitionQuery {
	switch p.kind {
	case "view", "procedure", "function", "trigger":
		return sourceText(`SELECT m.definition FROM sys.objects o JOIN sys.schemas s ON s.schema_id=o.schema_id
 JOIN sys.sql_modules m ON m.object_id=o.object_id WHERE s.name=:namespace AND o.name=:name`)
	case "table":
		return catalogText(`SELECT c.name,TYPE_NAME(c.user_type_id),c.max_length,c.precision,c.scale,c.is_nullable,c.is_identity,d.definition
 FROM sys.columns c JOIN sys.tables t ON t.object_id=c.object_id JOIN sys.schemas s ON s.schema_id=t.schema_id
 LEFT JOIN sys.default_constraints d ON d.object_id=c.default_object_id WHERE s.name=:namespace AND t.name=:name ORDER BY c.column_id`,
			"列", "类型", "最大字节数", "精度", "小数位", "允许空值", "标识列", "默认表达式")
	case "index":
		return catalogText(`SELECT i.type_desc,i.is_unique,c.name,ic.key_ordinal,ic.is_descending_key,ic.is_included_column,i.filter_definition
 FROM sys.indexes i JOIN sys.objects o ON o.object_id=i.object_id JOIN sys.schemas s ON s.schema_id=o.schema_id
 JOIN sys.index_columns ic ON ic.index_id=i.index_id AND ic.object_id=i.object_id
 JOIN sys.columns c ON c.object_id=ic.object_id AND c.column_id=ic.column_id
 WHERE s.name=:namespace AND o.name=:parent AND i.name=:name ORDER BY ic.index_column_id`, "类型", "唯一", "列", "键序号", "降序", "包含列", "谓词")
	case "sequence":
		return catalogText(`SELECT TYPE_NAME(q.user_type_id),CONVERT(nvarchar(128),q.start_value),CONVERT(nvarchar(128),q.minimum_value),
 CONVERT(nvarchar(128),q.maximum_value),CONVERT(nvarchar(128),q.increment),q.is_cycling FROM sys.sequences q JOIN sys.schemas s ON s.schema_id=q.schema_id
 WHERE s.name=:namespace AND q.name=:name`, "类型", "起始", "最小", "最大", "增量", "循环")
	case "constraint":
		return catalogText(`SELECT o.type_desc,OBJECT_DEFINITION(o.object_id),COALESCE(kc.name,pc.name),OBJECT_SCHEMA_NAME(f.referenced_object_id),
 OBJECT_NAME(f.referenced_object_id),rc.name FROM sys.objects o JOIN sys.schemas s ON s.schema_id=o.schema_id
 LEFT JOIN sys.key_constraints k ON k.object_id=o.object_id LEFT JOIN sys.index_columns ic ON ic.object_id=k.parent_object_id AND ic.index_id=k.unique_index_id
 LEFT JOIN sys.columns kc ON kc.object_id=ic.object_id AND kc.column_id=ic.column_id
 LEFT JOIN sys.foreign_key_columns f ON f.constraint_object_id=o.object_id
 LEFT JOIN sys.columns pc ON pc.object_id=f.parent_object_id AND pc.column_id=f.parent_column_id
 LEFT JOIN sys.columns rc ON rc.object_id=f.referenced_object_id AND rc.column_id=f.referenced_column_id
 WHERE s.name=:namespace AND o.name=:name AND OBJECT_NAME(o.parent_object_id)=:parent ORDER BY ic.key_ordinal,f.constraint_column_id`,
			"类型", "表达式", "列", "引用 Schema", "引用表", "引用列")
	}
	return metaDefinitionQuery{}
}

// Oracle and DM8 store referential constraints separately from ordinary
// constraints. Their catalogs also expose system-generated NOT NULL rules.
func oracleConstraintProperties() metaDefinitionQuery {
	return catalogText(`SELECT c.constraint_type,cc.column_name,c.search_condition,rc.owner,rc.table_name,rcc.column_name,c.delete_rule,c.status
 FROM all_constraints c LEFT JOIN all_cons_columns cc ON cc.owner=c.owner AND cc.constraint_name=c.constraint_name
 LEFT JOIN all_constraints rc ON rc.owner=c.r_owner AND rc.constraint_name=c.r_constraint_name
 LEFT JOIN all_cons_columns rcc ON rcc.owner=rc.owner AND rcc.constraint_name=rc.constraint_name AND rcc.position=cc.position
 WHERE c.owner=:namespace AND c.table_name=:parent AND c.constraint_name=:name ORDER BY cc.position`,
		"类型", "列", "条件", "引用 Schema", "引用表", "引用列", "删除动作", "状态")
}

func oscarDefinition(p metadataParams) metaDefinitionQuery {
	switch p.kind {
	case "table":
		return sourceText(`SELECT SYS_GET_TABLEDEF FROM V_SYS_TABLE WHERE SCHEMANAME=:namespace AND TABLENAME=:name`)
	case "view":
		return sourceText(`SELECT VIEW_DEFINITION FROM INFO_SCHEM.V_SYS_VIEWS WHERE TABLE_SCHEM=:namespace AND TABLE_NAME=:name`)
	case "sequence":
		return sourceText(`SELECT SYS_GET_SEQUENCEDEF(c.OID) FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE WHERE n.NSPNAME=:namespace AND c.RELNAME=:name AND c.RELKIND='S'`)
	case "materialized_view":
		return sourceText(`SELECT QUERY FROM ALL_MVIEWS WHERE OWNER=:namespace AND MVIEW_NAME=:name`)
	case "procedure", "function":
		return sourceText(`SELECT p.prosrc FROM info_schem.v_sys_proc p JOIN info_schem.v_sys_namespace n ON n.oid=p.pronamespace WHERE n.nspname=:namespace AND p.proname=:name AND CAST(p.oid AS VARCHAR(64))=:signature`)
	case "trigger":
		return sourceText(`SELECT TEXT FROM ALL_SOURCE WHERE OWNER=:namespace AND NAME=:name AND TYPE=UPPER(:kind) ORDER BY LINE`)
	case "index":
		return catalogText(`SELECT NON_UNIQUE,TYPE,ORDINAL_POSITION,COLUMN_NAME,ASC_OR_DESC,FILTER_CONDITION FROM V_SYS_INDEX_STATISTICS WHERE TABLE_SCHEM=:namespace AND TABLE_NAME=:parent AND INDEX_NAME=:name ORDER BY ORDINAL_POSITION`, "非唯一", "类型", "顺序", "列", "排序", "谓词")
	case "constraint":
		return catalogText(`SELECT c.constraint_type,cc.column_name,c.search_condition,c.r_owner,c.r_constraint_name FROM all_constraints c LEFT JOIN all_cons_columns cc ON cc.owner=c.owner AND cc.constraint_name=c.constraint_name WHERE c.owner=:namespace AND c.table_name=:parent AND c.constraint_name=:name ORDER BY cc.position`, "类型", "列", "条件", "引用 Schema", "引用约束")
	}
	return metaDefinitionQuery{}
}

func xgDefinition(p metadataParams) metaDefinitionQuery {
	switch p.kind {
	case "table":
		return catalogText(`SELECT c.COL_NAME,c.TYPE_NAME,c.SCALE,c.NOT_NULL,c.DEF_VAL,c.COMMENTS FROM ALL_COLUMNS c JOIN ALL_TABLES t ON t.DB_ID=c.DB_ID AND t.TABLE_ID=c.TABLE_ID`+xgTableJoin+` AND t.TABLE_NAME=:name AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE ORDER BY c.COL_NO`, "列", "类型", "尺度", "非空", "默认表达式", "注释")
	case "view":
		return sourceText(`SELECT v.DEFINE FROM ALL_VIEWS v` + xgViewJoin + ` AND v.VIEW_NAME=:name`)
	case "function", "procedure":
		return sourceText(`SELECT p.DEFINE` + xgRoutineJoin + ` AND p.PROC_NAME=:name AND CAST(p.PROC_ID AS VARCHAR(64))=:signature`)
	case "index":
		return catalogText(`SELECT i.INDEX_TYPE,i.IS_UNIQUE,i."KEYS"`+xgIndexJoin+` AND t.TABLE_NAME=:parent AND i.INDEX_NAME=:name`, "类型", "唯一", "键")
	case "constraint":
		return catalogText(`SELECT k.CONS_TYPE,k.DEFINE,k.REF_TABLE_ID,k.UPDATE_ACTION,k.DELETE_ACTION`+xgConstraintJoin+` AND t.TABLE_NAME=:parent AND k.CONS_NAME=:name`, "类型", "定义", "引用表 ID", "更新动作", "删除动作")
	case "trigger":
		return sourceText(`SELECT g.DEFINE` + xgTriggerJoin + ` AND g.TRIG_NAME=:name AND t.TABLE_NAME=:parent`)
	case "sequence":
		return catalogText(`SELECT z.CURR_VAL,z.STEP_VAL,z.MIN_VAL,z.MAX_VAL,z.IS_CYCLE`+xgSequenceJoin+` AND z.SEQ_NAME=:name`, "当前值", "增量", "最小", "最大", "循环")
	}
	return metaDefinitionQuery{}
}

func (r *metadataReader) definition(ctx context.Context, p metadataParams) (queryDefinition, error) {
	var d metaDefinitionQuery
	switch r.product {
	case "mysql":
		d = mysqlDefinition(p)
	case "sqlserver":
		d = sqlServerDefinition(p)
	case "oracle", "dameng":
		if p.kind == "constraint" {
			d = oracleConstraintProperties()
			break
		}
		p.kind = metadataKind(p.kind)
		q := `SELECT DBMS_METADATA.GET_DDL(:kind,:name,:namespace)`
		if r.product == "oracle" {
			q += " FROM dual"
		}
		d = sourceText(q)
	case "oscar":
		d = oscarDefinition(p)
	case "xugu":
		d = xgDefinition(p)
	default:
		d = pgDefinition(p)
	}
	// XuGu V12 provides exact table and index DDL. Older installations may
	// expose only the catalog properties assembled above.
	if r.product == "xugu" && (p.kind == "table" || p.kind == "index") {
		source, err := r.selectRows(ctx, `SELECT DBMS_METADATA.GET_DDL(UPPER(:kind),:name,:namespace)`, p)
		if err == nil && len(source) == 1 && len(source[0]) == 1 && strings.TrimSpace(source[0][0]) != "" {
			return queryDefinition{Format: "source", Definition: source[0][0]}, nil
		}
		if ctx.Err() != nil {
			return queryDefinition{}, ctx.Err()
		}
	}
	if d.query == "" {
		return queryDefinition{}, sql.ErrNoRows
	}
	// MySQL SHOW CREATE has no bind positions. Its identifiers have already
	// been quoted as identifiers, so never scan them for catalog bind markers.
	var rows [][]string
	var err error
	if r.product == "mysql" && strings.HasPrefix(d.query, "SHOW CREATE ") {
		rows, err = r.selectNativeRows(ctx, d.query, nil)
	} else {
		rows, err = r.selectRows(ctx, d.query, p)
	}
	if err != nil {
		return queryDefinition{}, err
	}
	if r.product == "mysql" && p.kind == "constraint" && len(rows) > 0 && strings.EqualFold(rows[0][0], "CHECK") {
		// CHECK_CONSTRAINTS was introduced with enforced checks in MySQL 8.
		// Older servers never return a CHECK row, so never query that catalog.
		rows, err = r.selectRows(ctx, `SELECT check_clause FROM information_schema.check_constraints WHERE constraint_schema=:namespace AND constraint_name=:name`, p)
		if err != nil {
			return queryDefinition{}, err
		}
		d.labels = []string{"检查条件"}
	}
	format, body := "source", strings.Builder{}
	for _, row := range rows {
		if len(d.labels) > 0 {
			format = "catalog"
			if len(row) != len(d.labels) {
				return queryDefinition{}, fmt.Errorf("目录列数不符：预期 %d，收到 %d", len(d.labels), len(row))
			}
			var fields []string
			for i, label := range d.labels {
				if row[i] != "" {
					fields = append(fields, label+" = "+row[i])
				}
			}
			body.WriteString(strings.Join(fields, "  |  "))
		} else {
			if len(row) <= d.sourceColumn {
				return queryDefinition{}, fmt.Errorf("目录缺少定义列")
			}
			body.WriteString(row[d.sourceColumn])
		}
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
	}
	text := strings.TrimSpace(body.String())
	if text == "" {
		return queryDefinition{}, sql.ErrNoRows
	}
	return queryDefinition{Definition: text, Format: format}, nil
}
