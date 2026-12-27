package handler

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

func isPGFamilyPair(src, dst string) bool {
	return source.IsPGFamily(src) && source.IsPGFamily(dst)
}

func withPGFamilyPairs(pairs []SupportedPair) []SupportedPair {
	products := source.PGFamilyProducts()
	for _, src := range products {
		for _, dst := range products {
			pairs = append(pairs, SupportedPair{
				Source: src, Target: dst, SupportsCheckConstraints: true,
				SupportsTriggers: true, SupportsRoutines: true, SupportsViewMigration: true,
			})
		}
	}
	return pairs
}

// Compare the effective schema separately in the planner. The scope key already
// normalizes product aliases, DNS names and loopback addresses, ignoring users.
func pgFamilySameEndpoint(src, dst *store.Connection) bool {
	return isPGFamilyPair(src.DBType, dst.DBType) && migrationScope(src, "") == migrationScope(dst, "")
}

func migrationChangeOwner(src, dst string, requested *bool) bool {
	if isPGFamilyPair(src, dst) && requested == nil {
		return false
	}
	return resolveChangeOwner(dst, requested)
}

func selectsRoutines(objects []string) bool {
	return slices.Contains(objects, "functions") || slices.Contains(objects, "procedures")
}

// A routine signature can contain commas. Keep it intact and match the catalog
// selection on the server, never by constructing a SQL call from the request.
func validateMigrationSelection(src, dst string, objects, tables, routines []string) error {
	wantsRoutines := selectsRoutines(objects)
	nameKind := "签名"
	if isMySQLGBase8aPair(src, dst) {
		nameKind = "名称"
	}
	if wantsRoutines && !isPGFamilyPair(src, dst) && !isMySQLGBase8aPair(src, dst) {
		return fmt.Errorf("仅 PG 内核数据库互迁及 MySQL → GBase 8a 支持选择函数和存储过程")
	}
	if !wantsRoutines && len(routines) > 0 {
		return fmt.Errorf("指定例程%s时必须选择函数或存储过程", nameKind)
	}
	if wantsRoutines && len(routines) == 0 {
		return fmt.Errorf("请至少选择一个函数或存储过程%s", nameKind)
	}
	for _, signature := range routines {
		if strings.TrimSpace(signature) == "" {
			return fmt.Errorf("函数和存储过程%s不能为空", nameKind)
		}
	}
	needsTables := slices.ContainsFunc(objects, func(kind string) bool {
		return kind != "functions" && kind != "procedures"
	})
	if needsTables && len(tables) == 0 {
		return fmt.Errorf("迁移表对象时请至少选择一张表")
	}
	if wantsRoutines && !needsTables && len(tables) > 0 {
		return fmt.Errorf("仅迁移函数或存储过程时请勿指定表")
	}
	for _, name := range tables {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("表名不能为空")
		}
	}
	return nil
}

func resolveRoutineMigration(src, dst, content string, requested *bool) bool {
	if isMySQLGBase8aPair(src, dst) {
		return content != "data_only" && requested != nil && *requested
	}
	return isPGFamilyPair(src, dst) && content != "data_only" && (requested == nil || *requested)
}

// Table, object and view preflight share a request type. Only a table task
// inherits the routine and trigger defaults.
func (req *startDataMigrationRequest) resolvePGFamilyOptions(src, dst string, preview bool) error {
	if !isPGFamilyPair(src, dst) {
		if slices.Contains(req.MigrateObjects, "triggers") {
			return fmt.Errorf("请在对象迁移中单独选择触发器")
		}
		if req.MigrateRoutines != nil && *req.MigrateRoutines || len(req.RoutineNames) > 0 || selectsRoutines(req.MigrateObjects) {
			return fmt.Errorf("仅 PG 内核数据库互迁支持迁移函数和存储过程")
		}
		return nil
	}
	if !preview && len(req.MigrateObjects)+len(req.TableNames)+len(req.RoutineNames)+len(req.ViewNames) > 0 {
		return fmt.Errorf("普通表迁移请使用表筛选条件，指定对象或视图请使用对应的迁移入口")
	}
	if err := validateMigrationSelection(src, dst, req.MigrateObjects, req.TableNames, req.RoutineNames); err != nil {
		return err
	}
	if req.MigrateContent == "" {
		req.MigrateContent = "both"
	}
	if req.MigrateContent != "both" && req.MigrateContent != "schema_only" && req.MigrateContent != "data_only" {
		return fmt.Errorf("PG 内核互迁的 migrate_content 只支持 both、schema_only 或 data_only")
	}
	if len(req.ViewNames) > 0 && len(req.TableNames) > 0 {
		return fmt.Errorf("视图迁移不能同时指定表")
	}
	if len(req.MigrateObjects)+len(req.ViewNames) > 0 {
		req.MigrateContent = "schema_only"
		wantTriggers, wantRoutines := slices.Contains(req.MigrateObjects, "triggers"), selectsRoutines(req.MigrateObjects)
		req.MigrateTriggers, req.MigrateRoutines = &wantTriggers, &wantRoutines
		req.OverwriteExisting = false
	} else if len(req.TableNames) > 0 {
		return fmt.Errorf("预检指定表对象时必须选择迁移对象类型")
	}
	if err := validateDataValidationMode(req.MigrateContent, req.ValidateData); err != nil {
		return err
	}
	if req.MigrateContent == "data_only" {
		if req.OverwriteExisting || req.MigrateRoutines != nil && *req.MigrateRoutines || req.MigrateTriggers != nil && *req.MigrateTriggers {
			return fmt.Errorf("仅迁移数据时不能启用覆盖重建、触发器或例程迁移")
		}
		disabled := false
		req.ChangeOwner = &disabled
	}
	req.CharInLength, req.UseNvarchar2, req.StripViewSchemas = false, false, ""
	req.Distributed = false
	req.IntraTableParallel = 1
	return nil
}

// ListConnectionRoutines lists overloads for object selection. It performs no
// database writes and does not return function bodies or connection credentials.
func ListConnectionRoutines(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "连接 ID 无效"})
		return
	}
	conn, ok := getOwnedConnection(c, uint(id))
	if !ok {
		return
	}
	conn, ok = migrationMetadataConnection(c, conn, true)
	if !ok {
		return
	}
	if !source.IsPGFamily(conn.DBType) && conn.DBType != "mysql" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅 PG 内核源库和 MySQL 支持查询例程"})
		return
	}
	var kinds []string
	if query := c.Query("kinds"); query != "" {
		kinds = strings.Split(query, ",")
		for _, kind := range kinds {
			if kind != "functions" && kind != "procedures" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "例程类型只支持 functions、procedures"})
				return
			}
		}
	}
	if conn.DBType == "mysql" {
		listMySQLRoutineNames(c, conn, kinds)
		return
	}
	ctx := c.Request.Context()
	reader, err := buildSrcReaderContext(ctx, conn, c.Query("database"), source.ConnPoolConfig{}, conn.DBType)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer reader.Close()
	catalog, ok := reader.(interface {
		ListPGFamilyRoutines(context.Context, ...string) ([]string, error)
	})
	if !ok {
		c.JSON(http.StatusBadGateway, gin.H{"error": "源库无法列出函数和存储过程"})
		return
	}
	names, err := catalog.ListPGFamilyRoutines(ctx, kinds...)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if names == nil {
		names = []string{}
	}
	c.JSON(http.StatusOK, names)
}
