// Package pgschema provides supplementary exclusions for PostgreSQL-compatible
// database schema dropdowns.
package pgschema

import "strings"

// IsHidden reports whether name should be excluded from schema dropdowns in
// addition to each caller's existing filters. Matching is case-sensitive and
// does not change the original schema name.
func IsHidden(name string) bool {
	switch name {
	case "sysaudit", "src_restrict", "sysmac", "anon", "sys_catalog",
		"dbms_sql", "xlog_record_read", "dbms_job", "dbms_scheduler", "dbms_session",
		"dbms_application_info", "dbms_profiler_proctable", "dbms_lock", "dbms_lob", "dbms_rowid", "dbms_xplan",
		"performance_schema", "xmltype", "audit":
		return true
	default:
		return strings.HasPrefix(name, "pg_toast_temp_")
	}
}

// IsSystem includes the vendor-specific schemas excluded by the connection
// picker. Use the same list for manually typed structure comparison scopes.
func IsSystem(name string) bool {
	switch name {
	case "information_schema", "pg_catalog", "pg_toast", "cstore", "dbe_perf",
		"snapshot", "blockchain", "db4ai", "prvt_ilm", "sys",
		"dbe_ilm_admin", "sqladvisor", "dbe_pldebugger", "dbe_pldeveloper", "dbe_sql_util",
		"pkg_util", "dbe_scheduler", "pkg_service", "dbe_raw", "dbe_utility",
		"dbe_output", "dbe_xml", "dbe_xmldom", "dbe_xmlparser", "dbe_describe",
		"dbe_stats", "dbe_profiler", "dbe_heat_map", "dbe_ilm", "dbe_compression",
		"dbe_xmlgen", "resource_manager", "dbe_file", "dbe_random", "dbe_application_info",
		"dbe_sql", "dbe_lob", "dbe_task", "dbe_match", "dbe_session",
		"pg_aoseg", "pg_bitmapindex", "sc_toolkit", "stat_perf", "_seaboxts_catalog",
		"_seaboxts_internal", "seaboxts_information", "sdaudit", "pg_temp_1", "pg_toast_temp_1",
		"dbms_pipe", "dbms_alert", "plvdate", "plvstr", "plvchr",
		"dbms_output", "plvsubst", "dbms_utility", "plvlex", "utl_file",
		"dbms_assert", "dbms_random", "oracle", "plunit", "wmsys",
		"mysql":
		return true
	}
	return IsHidden(name)
}
