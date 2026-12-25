package handler

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"dbgold/datamigrate/source"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

func ListSchemaCompareTables(c *gin.Context) {
	listSchemaCompareTables(c, openQueryDB)
}

func listSchemaCompareTables(c *gin.Context, open func(*store.Connection) (*sql.DB, error)) {
	id, err := strconv.ParseUint(c.Query("connection_id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择源库连接"})
		return
	}
	conn, ok := getOwnedConnection(c, uint(id))
	if !ok {
		return
	}
	query := schemaCompareTableNamesQuery(conn.DBType)
	if query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该源库暂不支持结构比对"})
		return
	}
	ep := schemaCompareEndpoint{ConnectionID: conn.ID, Catalog: c.Query("catalog"), Namespace: c.Query("namespace")}
	if ep.Namespace == "" || source.IsPGFamily(conn.DBType) && ep.Catalog == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先选择源库的数据库 / Schema"})
		return
	}
	selected, err := resolveSchemaCompareEndpoint(conn, ep)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), queryTimeout)
	defer cancel()
	db, err := open(selected)
	if err != nil {
		schemaCompareError(c, err, selected)
		return
	}
	defer db.Close()
	if err := checkSchemaCompareAccess(ctx, db, selected, ep.Namespace); err != nil {
		schemaCompareError(c, err, selected)
		return
	}
	names, err := readConnectionCatalogs(ctx, db, query, ep.Namespace)
	if err != nil {
		schemaCompareError(c, fmt.Errorf("读取源库表名失败: %w", err), selected)
		return
	}
	slices.Sort(names)
	c.JSON(http.StatusOK, slices.Compact(names))
}

// Match the table inventory in diff.ReadCatalog, including tables that need
// manual review. Data comparison skips partition children and foreign tables.
func schemaCompareTableNamesQuery(product string) string {
	switch {
	case product == "mysql":
		return `SELECT TABLE_NAME FROM information_schema.TABLES
WHERE BINARY TABLE_SCHEMA=BINARY ? AND TABLE_TYPE='BASE TABLE'`
	case product == "dameng":
		return `SELECT OBJECT_NAME FROM ALL_OBJECTS WHERE OWNER=? AND OBJECT_TYPE='TABLE'`
	case source.IsPGFamily(product):
		return `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=$1 AND c.relkind IN ('r','p','f')`
	default:
		return ""
	}
}
