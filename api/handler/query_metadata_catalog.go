package handler

import (
	"context"
	"fmt"
	"strings"
)

// Catalog queries normalize rows to (object, type, parent, signature) and
// (table, column, type, nullability, primary-key membership, ordinal).
// Keeping the parent/signature prevents identically named indexes, triggers
// and overloaded functions from sharing a definition in the object browser.
type metadataSQL struct{ objects, columns string }

func namespaceQuery(product string) string {
	switch product {
	case "mysql":
		_, q := connectionCatalogQuery(product)
		return q
	case "dameng":
		return `SELECT USERNAME FROM ALL_USERS WHERE USERNAME NOT IN ('SYS','SYSDBA','SYSAUDITOR','SYSSSO','SYSDBO','CTISYS','SYSUSERS') OR USERNAME=USER ORDER BY USERNAME`
	case "xugu":
		return `SELECT schema_name FROM all_schemas WHERE db_id=CURRENT_DB_ID AND (is_sys=FALSE OR schema_name=CURRENT_SCHEMA()) ORDER BY schema_name`
	case "sqlserver":
		return `SELECT name FROM sys.schemas WHERE name NOT IN ('sys','INFORMATION_SCHEMA') AND schema_id<16384 ORDER BY name`
	default:
		return `SELECT nspname FROM pg_namespace WHERE nspname<>'information_schema' AND substr(nspname,1,3)<>'pg_' AND has_schema_privilege(oid,'USAGE') ORDER BY nspname`
	}
}

const mysqlMetaObjects = `SELECT TABLE_NAME,CASE TABLE_TYPE WHEN 'VIEW' THEN 'view' ELSE 'table' END,'','' FROM information_schema.tables WHERE table_schema=:namespace
 UNION ALL SELECT routine_name,LOWER(routine_type),'','' FROM information_schema.routines WHERE routine_schema=:namespace
 UNION ALL SELECT trigger_name,'trigger',event_object_table,'' FROM information_schema.triggers WHERE trigger_schema=:namespace
 UNION ALL SELECT DISTINCT index_name,'index',table_name,'' FROM information_schema.statistics WHERE table_schema=:namespace
 UNION ALL SELECT constraint_name,'constraint',table_name,'' FROM information_schema.table_constraints WHERE table_schema=:namespace`
const mysqlMetaColumns = `SELECT table_name m_table,column_name m_column,column_type m_dtype,is_nullable m_nullable,
 CASE WHEN column_key='PRI' THEN 1 ELSE 0 END m_pk,ordinal_position m_ordinal FROM information_schema.columns WHERE table_schema=:namespace`

const pgMetaRelations = ` FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace `
const pgMetaObjects = `SELECT c.relname,CASE c.relkind WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized_view' WHEN 'S' THEN 'sequence' ELSE 'table' END,'',''` + pgMetaRelations + `
 WHERE n.nspname=:namespace AND c.relkind IN ('r','p','f','v','m','S')
 UNION ALL SELECT i.relname,'index',c.relname,'' FROM pg_index x JOIN pg_class i ON i.oid=x.indexrelid
 JOIN pg_class c ON c.oid=x.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace
 UNION ALL SELECT k.conname,'constraint',c.relname,'' FROM pg_constraint k JOIN pg_class c ON c.oid=k.conrelid
 JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace
 UNION ALL SELECT t.tgname,'trigger',c.relname,'' FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
 JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace AND NOT t.tgisinternal`
const pgMetaColumns = `SELECT c.relname m_table,a.attname m_column,format_type(a.atttypid,a.atttypmod) m_dtype,
 NOT a.attnotnull m_nullable,EXISTS (SELECT 1 FROM pg_constraint pk WHERE pk.conrelid=c.oid AND pk.contype='p' AND a.attnum=ANY(pk.conkey)) m_pk,
 a.attnum m_ordinal FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=:namespace AND c.relkind IN ('r','p','f','v','m') AND a.attnum>0 AND NOT a.attisdropped`

const sqlServerMetaObjects = `SELECT o.name,CASE o.type WHEN 'U' THEN 'table' WHEN 'V' THEN 'view' WHEN 'SO' THEN 'sequence'
 WHEN 'P' THEN 'procedure' WHEN 'PC' THEN 'procedure' WHEN 'TR' THEN 'trigger' WHEN 'TA' THEN 'trigger'
 WHEN 'FN' THEN 'function' WHEN 'IF' THEN 'function' WHEN 'TF' THEN 'function' WHEN 'FS' THEN 'function' WHEN 'FT' THEN 'function'
 ELSE 'constraint' END,COALESCE(OBJECT_NAME(o.parent_object_id),''),''
 FROM sys.objects o JOIN sys.schemas s ON s.schema_id=o.schema_id WHERE s.name=:namespace AND o.is_ms_shipped=0
 AND o.type IN ('U','V','SO','P','PC','TR','TA','FN','IF','TF','FS','FT','PK','UQ','F','C','D')
 UNION ALL SELECT i.name,'index',o.name,'' FROM sys.indexes i JOIN sys.objects o ON o.object_id=i.object_id
 JOIN sys.schemas s ON s.schema_id=o.schema_id WHERE s.name=:namespace AND i.name IS NOT NULL AND i.is_hypothetical=0`
const sqlServerMetaColumns = `SELECT o.name m_table,c.name m_column,TYPE_NAME(c.user_type_id) m_dtype,c.is_nullable m_nullable,
 CASE WHEN EXISTS(SELECT 1 FROM sys.index_columns ic JOIN sys.indexes i ON i.object_id=ic.object_id AND i.index_id=ic.index_id
 WHERE i.is_primary_key=1 AND ic.object_id=o.object_id AND ic.column_id=c.column_id AND ic.key_ordinal>0) THEN 1 ELSE 0 END m_pk,
 c.column_id m_ordinal FROM sys.columns c JOIN sys.objects o ON o.object_id=c.object_id JOIN sys.schemas s ON s.schema_id=o.schema_id
 WHERE s.name=:namespace AND o.type IN ('U','V')`

const oracleMetaObjects = `SELECT o.object_name,CASE o.object_type WHEN 'MATERIALIZED VIEW' THEN 'materialized_view' ELSE LOWER(o.object_type) END,NULL,NULL
 FROM all_objects o WHERE o.owner=:namespace AND o.object_type IN ('TABLE','VIEW','MATERIALIZED VIEW','FUNCTION','PROCEDURE','SEQUENCE')
 AND (o.object_type<>'TABLE' OR NOT EXISTS (SELECT 1 FROM all_mviews m WHERE m.owner=o.owner AND m.mview_name=o.object_name))
 UNION ALL SELECT i.index_name,'index',i.table_name,NULL FROM all_indexes i WHERE i.owner=:namespace
 UNION ALL SELECT c.constraint_name,'constraint',c.table_name,NULL FROM all_constraints c WHERE c.owner=:namespace
 UNION ALL SELECT t.trigger_name,'trigger',t.table_name,NULL FROM all_triggers t WHERE t.owner=:namespace`
const oracleMetaColumns = `SELECT c.table_name m_table,c.column_name m_column,c.data_type m_dtype,c.nullable m_nullable,
 CASE WHEN EXISTS(SELECT 1 FROM all_constraints k JOIN all_cons_columns kc ON kc.owner=k.owner AND kc.constraint_name=k.constraint_name
 WHERE k.owner=c.owner AND k.table_name=c.table_name AND k.constraint_type='P' AND kc.column_name=c.column_name) THEN 1 ELSE 0 END m_pk,
 c.column_id m_ordinal FROM all_tab_columns c WHERE c.owner=:namespace`

// DM8 exposes materialized views as ordinary VIEW rows in ALL_OBJECTS.
const damengMetaObjects = `SELECT o.object_name,CASE WHEN o.object_type='VIEW' AND EXISTS
 (SELECT 1 FROM SYS.USER_MVIEWS m WHERE m.MVIEW_NAME=o.object_name AND m.SCHID=(SELECT ID FROM SYS.SYSOBJECTS WHERE TYPE$='SCH' AND NAME=o.owner))
 THEN 'materialized_view' ELSE LOWER(o.object_type) END,NULL,NULL FROM all_objects o
 WHERE o.owner=:namespace AND o.object_type IN ('TABLE','VIEW','FUNCTION','PROCEDURE','SEQUENCE')
 UNION ALL SELECT i.index_name,'index',i.table_name,NULL FROM all_indexes i WHERE i.owner=:namespace
 UNION ALL SELECT c.constraint_name,'constraint',c.table_name,NULL FROM all_constraints c WHERE c.owner=:namespace
 UNION ALL SELECT t.trigger_name,'trigger',t.table_name,NULL FROM all_triggers t WHERE t.owner=:namespace`

const oscarMetaObjects = `SELECT table_name,CASE table_type WHEN 'VIEW' THEN 'view' WHEN 'MATERIALIZED VIEW' THEN 'materialized_view' WHEN 'MATERIALIZED_VIEW' THEN 'materialized_view' ELSE 'table' END,'',''
 FROM V_SYS_TABLES WHERE table_schem=:namespace AND table_type IN ('TABLE','BASE TABLE','VIEW','KSTORE','MATERIALIZED VIEW','MATERIALIZED_VIEW')
 UNION ALL SELECT c.relname,'sequence','','' FROM sys_class c JOIN sys_namespace n ON n.oid=c.relnamespace WHERE n.nspname=:namespace AND c.relkind='S'
 UNION ALL SELECT p.proname,CASE p.proisfunc WHEN 1 THEN 'function' ELSE 'procedure' END,'',CAST(p.oid AS VARCHAR(64))
 FROM info_schem.v_sys_proc p JOIN info_schem.v_sys_namespace n ON n.oid=p.pronamespace WHERE n.nspname=:namespace AND p.proisfunc IN (0,1)
 UNION ALL SELECT trigger_name,'trigger',table_name,'' FROM all_triggers WHERE owner=:namespace
 UNION ALL SELECT DISTINCT index_name,'index',table_name,'' FROM v_sys_index_statistics WHERE table_schem=:namespace AND index_name IS NOT NULL
 UNION ALL SELECT constraint_name,'constraint',table_name,'' FROM all_constraints WHERE owner=:namespace`
const oscarMetaColumns = `SELECT c.table_name m_table,c.column_name m_column,t.type_name m_dtype,c.is_nullable m_nullable,
 CASE WHEN EXISTS(SELECT 1 FROM v_sys_primary_keys k WHERE k.table_schem=c.table_schem AND k.table_name=c.table_name AND k.column_name=c.column_name) THEN 1 ELSE 0 END m_pk,
 c.ordinal_position m_ordinal FROM info_schem.v_sys_columns c LEFT JOIN info_schem.v_sys_type_info t ON t.data_type=c.data_type WHERE c.table_schem=:namespace AND c.ordinal_position>0`

const xgTableJoin = ` JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=:namespace`
const xgViewJoin = ` JOIN ALL_SCHEMAS s ON s.DB_ID=v.DB_ID AND s.SCHEMA_ID=v.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=:namespace`
const xgRoutineJoin = ` FROM ALL_PROCEDURES p JOIN ALL_SCHEMAS s ON s.DB_ID=p.DB_ID AND s.SCHEMA_ID=p.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=:namespace`
const xgIndexJoin = ` FROM ALL_INDEXES i JOIN ALL_TABLES t ON t.DB_ID=i.DB_ID AND t.TABLE_ID=i.TABLE_ID` + xgTableJoin
const xgConstraintJoin = ` FROM ALL_CONSTRAINTS k JOIN ALL_TABLES t ON t.DB_ID=k.DB_ID AND t.TABLE_ID=k.TABLE_ID` + xgTableJoin
const xgTriggerJoin = ` FROM ALL_TRIGGERS g JOIN ALL_TABLES t ON t.DB_ID=g.DB_ID AND t.TABLE_ID=g.OBJ_ID` + xgTableJoin
const xgSequenceJoin = ` FROM ALL_SEQUENCES z JOIN ALL_SCHEMAS s ON s.DB_ID=z.DB_ID AND s.SCHEMA_ID=z.SCHEMA_ID WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=:namespace`
const xgMetaObjects = `SELECT t.TABLE_NAME,'table','','' FROM ALL_TABLES t` + xgTableJoin + ` AND t.TABLE_TYPE IN (0,1)
 UNION ALL SELECT v.VIEW_NAME,'view','','' FROM ALL_VIEWS v` + xgViewJoin + `
 UNION ALL SELECT p.PROC_NAME,CASE WHEN p.RET_TYPE IS NULL OR TRIM(p.RET_TYPE)='' THEN 'procedure' ELSE 'function' END,'',CAST(p.PROC_ID AS VARCHAR(64))` + xgRoutineJoin + `
 UNION ALL SELECT i.INDEX_NAME,'index',t.TABLE_NAME,''` + xgIndexJoin + `
 UNION ALL SELECT k.CONS_NAME,'constraint',t.TABLE_NAME,''` + xgConstraintJoin + `
 UNION ALL SELECT g.TRIG_NAME,'trigger',t.TABLE_NAME,''` + xgTriggerJoin + `
 UNION ALL SELECT z.SEQ_NAME,'sequence','',''` + xgSequenceJoin
const xgMetaColumns = `SELECT t.TABLE_NAME m_table,c.COL_NAME m_column,c.TYPE_NAME m_dtype,NOT c.NOT_NULL m_nullable,
 0 m_pk,c.COL_NO m_ordinal
 FROM ALL_COLUMNS c JOIN ALL_TABLES t ON t.DB_ID=c.DB_ID AND t.TABLE_ID=c.TABLE_ID` + xgTableJoin + `
 AND t.TABLE_TYPE IN (0,1) AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE
 UNION ALL SELECT v.VIEW_NAME,c.COL_NAME,c.TYPE_NAME,TRUE,0,c.COL_NO FROM ALL_VIEW_COLUMNS c JOIN ALL_VIEWS v ON v.DB_ID=c.DB_ID AND v.VIEW_ID=c.VIEW_ID` + xgViewJoin

func (r *metadataReader) catalog(ctx context.Context, p metadataParams) (metadataSQL, error) {
	switch r.product {
	case "mysql":
		return metadataSQL{mysqlMetaObjects, mysqlMetaColumns}, nil
	case "sqlserver":
		return metadataSQL{sqlServerMetaObjects, sqlServerMetaColumns}, nil
	case "oracle":
		return metadataSQL{oracleMetaObjects, oracleMetaColumns}, nil
	case "dameng":
		return metadataSQL{damengMetaObjects, oracleMetaColumns}, nil
	case "oscar":
		return metadataSQL{oscarMetaObjects, oscarMetaColumns}, nil
	case "xugu":
		return metadataSQL{xgMetaObjects, xgMetaColumns}, nil
	default:
		// PostgreSQL before 11 and some compatible engines lack pg_proc.prokind.
		rows, err := r.selectRows(ctx, `SELECT attname FROM pg_attribute WHERE attrelid='pg_proc'::regclass AND attname IN ('prokind','proisagg') AND NOT attisdropped`, p)
		if err != nil {
			return metadataSQL{}, err
		}
		kind, filter := "'function'", "TRUE"
		for _, row := range rows {
			if row[0] == "prokind" {
				kind = "CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END"
				filter = "p.prokind IN ('p','f','w')"
				break
			}
			if row[0] == "proisagg" {
				filter = "NOT p.proisagg"
			}
		}
		routines := fmt.Sprintf(` UNION ALL SELECT p.proname,%s,'',oidvectortypes(p.proargtypes) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname=:namespace AND %s`, kind, filter)
		return metadataSQL{pgMetaObjects + routines, pgMetaColumns}, nil
	}
}

func metadataKind(kind string) string { return strings.ToUpper(strings.ReplaceAll(kind, " ", "_")) }
