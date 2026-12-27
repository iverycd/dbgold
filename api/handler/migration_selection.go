package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"dbgold/datamigrate/source"
	"dbgold/driver/mongodb"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

// migrationSelection is present only on requests with an explicit, per-job
// selection. Older clients use src_database for either a catalog or a schema.
// Keep those inputs separate here, especially for SQL Server sources.
type migrationSelection struct {
	SourceCatalog string `json:"source_catalog"`
	TargetCatalog string `json:"target_catalog"`
	SourceSchema  string `json:"source_schema"`
	TargetSchema  string `json:"target_schema"`

	// These describe the saved connection, never the selected copy.
	SourceDefaultCatalog string `json:"source_default_catalog"`
	TargetDefaultCatalog string `json:"target_default_catalog"`
	SourceFingerprint    string `json:"source_fingerprint,omitempty"`
	TargetFingerprint    string `json:"target_fingerprint,omitempty"`
}

func migrationCatalogCopy(saved *store.Connection, catalog string) (*store.Connection, error) {
	if saved.DBType == "oracle" || saved.DBType == "dameng" {
		if catalog != saved.Database {
			return nil, errors.New("服务或实例由连接确定，请选择 Schema")
		}
	} else if strings.TrimSpace(catalog) == "" || strings.IndexFunc(catalog, unicode.IsControl) >= 0 {
		return nil, errors.New("请选择有效的数据库")
	}
	switch saved.DBType {
	case "mongodb":
		if err := mongodb.ValidateDatabase(catalog); err != nil {
			return nil, err
		}
		copy := *saved
		copy.Database = catalog
		return &copy, nil
	case "mysql":
		if !schemaCompareNamespaceAllowed("mysql", catalog) {
			return nil, errors.New("请选择 MySQL 业务数据库")
		}
	case "sqlserver":
		switch strings.ToLower(catalog) {
		case "master", "tempdb", "model", "msdb":
			return nil, errors.New("请选择 SQL Server 业务数据库")
		}
	}
	return queryCatalogConnection(saved, catalog)
}

func validateSelectedSchema(product, schema string) error {
	if product == "mysql" || product == "mongodb" {
		if schema != "" {
			return errors.New("只需选择数据库，无需额外指定 Schema")
		}
		return nil
	}
	if strings.TrimSpace(schema) == "" || schema == "*" || strings.IndexFunc(schema, unicode.IsControl) >= 0 {
		return errors.New("请选择一个有效的 Schema")
	}
	if source.IsPGFamily(product) && !selectableStructureNamespace(product, schema) ||
		product == "dameng" && !schemaCompareNamespaceAllowed(product, schema) ||
		product == "sqlserver" && (strings.EqualFold(schema, "sys") || strings.EqualFold(schema, "INFORMATION_SCHEMA")) {
		return errors.New("请选择业务 Schema")
	}
	return nil
}

func selectedMigrationEndpoint(saved *store.Connection, database, schema, expected, fingerprint string) (*store.Connection, error) {
	if expected != saved.Database || fingerprint != "" && fingerprint != compareFingerprint(saved) {
		return nil, errors.New("已保存连接的数据库、端点或账号已变化，请重新选择连接和范围")
	}
	if err := validateSelectedSchema(saved.DBType, schema); err != nil {
		return nil, err
	}
	conn, err := migrationCatalogCopy(saved, database)
	if err != nil {
		return nil, err
	}
	conn.SavedConnection, conn.SelectedSchema = saved, schema
	return conn, nil
}

func validateSelectedTargetSchema(srcType, dstType, schema string) error {
	// The cross-vendor DM dialect uppercases all quoted identifiers. A quoted
	// owner may coexist with its uppercase namesake, so never silently redirect.
	if dstType == "dameng" && srcType != "dameng" && schema != strings.ToUpper(schema) {
		return errors.New("异构迁移到达梦暂不支持含小写字母的目标 Schema，请选择已有的大写 Schema")
	}
	return nil
}

// resolve runs after ownership checks and before creating readers, locks or
// job snapshots. Reject disagreement with the legacy driver arguments: a stale
// override there could otherwise silently select a different database.
func (s *migrationSelection) resolve(src, dst *store.Connection, srcDatabase, targetSchema string) (*store.Connection, *store.Connection, error) {
	if s == nil {
		return src, dst, nil
	}
	sourceConn, err := selectedMigrationEndpoint(src, s.SourceCatalog, s.SourceSchema, s.SourceDefaultCatalog, s.SourceFingerprint)
	if err != nil {
		return nil, nil, fmt.Errorf("源端：%w", err)
	}
	targetConn, err := selectedMigrationEndpoint(dst, s.TargetCatalog, s.TargetSchema, s.TargetDefaultCatalog, s.TargetFingerprint)
	if err != nil {
		return nil, nil, fmt.Errorf("目标端：%w", err)
	}
	if err := validateSelectedTargetSchema(src.DBType, dst.DBType, s.TargetSchema); err != nil {
		return nil, nil, err
	}
	sourceArg, targetArg := s.SourceSchema, s.TargetSchema
	if src.DBType == "mysql" || src.DBType == "sqlserver" {
		sourceArg = s.SourceCatalog
	}
	if dst.DBType == "mysql" {
		targetArg = s.TargetCatalog
	}
	if srcDatabase != sourceArg || targetSchema != targetArg {
		return nil, nil, errors.New("数据库或 Schema 与所选范围不一致，请重新选择")
	}
	s.SourceFingerprint, s.TargetFingerprint = compareFingerprint(src), compareFingerprint(dst)
	return sourceConn, targetConn, nil
}

// Metadata pickers address the same catalog as the subsequent assessment.
// Requests without catalog retain their previous, connection-based behavior.
func migrationMetadataConnection(c *gin.Context, saved *store.Connection, objects bool) (*store.Connection, bool) {
	params := c.Request.URL.Query()
	if !params.Has("catalog") && !params.Has("source_schema") {
		return saved, true
	}
	catalog := params.Get("catalog")
	conn, err := migrationCatalogCopy(saved, catalog)
	if err == nil && objects {
		if (conn.DBType == "sqlserver" || conn.DBType == "mysql") && c.Query("database") != "" && c.Query("database") != catalog {
			err = errors.New("对象清单与所选数据库不一致")
		} else if conn.DBType == "sqlserver" {
			conn.SelectedSchema = c.Query("source_schema")
			err = validateSelectedSchema(conn.DBType, conn.SelectedSchema)
		} else if conn.DBType != "mysql" && conn.DBType != "mongodb" {
			conn.SelectedSchema = c.Query("database")
			err = validateSelectedSchema(conn.DBType, conn.SelectedSchema)
		}
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return nil, false
	}
	return conn, true
}
