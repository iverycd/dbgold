package handler

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

func isMySQLGBase8aPair(src, dst string) bool { return src == "mysql" && dst == "gbase8a" }

// These sources select a schema inside the connection database. PostgreSQL
// compatibility alone does not establish support for another product.
func isGBase8aSchemaPair(src, dst string) bool {
	return dst == "gbase8a" && (src == "postgres" || src == "oracle")
}

func isGBase8aPair(src, dst string) bool {
	return isMySQLGBase8aPair(src, dst) || isGBase8aSchemaPair(src, dst)
}

func encodeGBase8aDistributions(d map[string]target.GBase8aDistribution) json.RawMessage {
	if len(d) == 0 {
		return nil
	}
	b, _ := json.Marshal(d)
	return b
}

// Match the planner's comma-separated glob syntax. An invalid exclusion
// must not silently turn a filtered task or trigger export into a full one.
func validateMySQLTableScope(mode, filter string) error {
	switch mode {
	case "all":
		return nil
	case "include", "exclude":
	default:
		return fmt.Errorf("请明确指定表范围")
	}
	found := false
	for _, raw := range strings.Split(filter, ",") {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			continue
		}
		if _, err := filepath.Match(pattern, ""); err != nil {
			return fmt.Errorf("无效的表名匹配规则 %q", pattern)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("请至少指定一个表名或通配符")
	}
	return nil
}

// The table endpoint must never interpret an object-only request as an
// unrestricted table migration. Preview shares this type with both endpoints.
func (req *startDataMigrationRequest) resolveGBase8aOptions(src string, preview bool) error {
	if err := validateMySQLTableScope(req.MigrateMode, req.TableFilter); err != nil {
		return err
	}
	if len(req.ExcludedObjects) > 0 {
		return fmt.Errorf("GBase 8a 请通过表筛选或显式对象选择指定迁移范围")
	}
	if req.MySQLReadStrategy != "" {
		return fmt.Errorf("GBase 8a 迁移不支持设置 mysql_read_strategy")
	}
	if req.ValidateData {
		return fmt.Errorf("GBase 8a 支持行数校验，暂不支持逐行内容校验")
	}
	if req.MigrateTriggers != nil && *req.MigrateTriggers {
		return fmt.Errorf("GBase 8a 暂不支持迁移触发器")
	}
	if src != "mysql" && req.MigrateRoutines != nil && *req.MigrateRoutines {
		return fmt.Errorf("迁往 GBase 8a 时仅 MySQL 源库支持迁移函数和存储过程")
	}
	if err := validateMigrationSelection(src, "gbase8a", req.MigrateObjects, req.TableNames, req.RoutineNames); err != nil {
		return err
	}
	if len(req.TableNames) > 0 && len(req.MigrateObjects) == 0 {
		return fmt.Errorf("指定对象表名时必须选择迁移对象类型")
	}
	if len(req.ViewNames)+len(req.MigrateObjects) > 0 {
		if !preview || len(req.ViewNames) > 0 && len(req.MigrateObjects) > 0 || req.MigrateMode != "all" || req.TableFilter != "" || req.OverwriteExisting || len(req.GBase8aDistributions) != 0 {
			return fmt.Errorf("表、对象和视图须分别选择迁移范围并使用对应的迁移入口")
		}
		if err := validateMySQLViewNames(req.ViewNames); err != nil {
			return err
		}
		req.MigrateContent = "schema_only"
		routines := selectsRoutines(req.MigrateObjects)
		req.MigrateRoutines = &routines
	} else if req.MigrateRoutines != nil && *req.MigrateRoutines {
		return fmt.Errorf("请通过对象迁移选择函数或存储过程")
	}
	switch req.MigrateContent {
	case "":
		req.MigrateContent = "both"
	case "both", "schema_only":
	case "data_only":
		if req.OverwriteExisting || len(req.GBase8aDistributions) > 0 {
			return fmt.Errorf("仅迁移数据时不能覆盖重建同名表或指定分布方式")
		}
	default:
		return fmt.Errorf("GBase 8a 迁移仅支持 both、schema_only 或 data_only")
	}
	for table, d := range req.GBase8aDistributions {
		if strings.TrimSpace(table) == "" {
			return fmt.Errorf("配置分布方式时必须填写源表名")
		}
		switch d.Mode {
		case "random", "replicated":
			if len(d.Columns) != 0 {
				return fmt.Errorf("仅哈希分布可指定分布列（表 %s）", table)
			}
		case "hash":
			if len(d.Columns) == 0 {
				return fmt.Errorf("哈希分布必须指定分布列（表 %s）", table)
			}
			seen := make(map[string]bool)
			for _, col := range d.Columns {
				k := strings.ToLower(col)
				if strings.TrimSpace(col) == "" || seen[k] {
					return fmt.Errorf("分布列不能为空或重复（表 %s）", table)
				}
				seen[k] = true
			}
		default:
			return fmt.Errorf("表 %s 的分布方式只能为 random、hash 或 replicated", table)
		}
	}
	req.CharInLength, req.UseNvarchar2, req.Distributed = false, false, false
	req.StripViewSchemas, req.ChangeOwner, req.IntraTableParallel = "", nil, 1
	return nil
}

// MySQL has no overload signatures. If both kinds share a name one selection
// applies to both, subject to the kinds explicitly requested by the user.
func listMySQLRoutineNames(c *gin.Context, conn *store.Connection, kinds []string) {
	selected := *conn
	if db := c.Query("database"); db != "" {
		selected.Database = db
	}
	if selected.Database == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择源数据库"})
		return
	}
	db, err := sql.Open("mysql", buildDSN(&selected))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()
	q := "SELECT DISTINCT ROUTINE_NAME FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?"
	fn, proc := slices.Contains(kinds, "functions"), slices.Contains(kinds, "procedures")
	if fn && !proc {
		q += " AND ROUTINE_TYPE = 'FUNCTION'"
	} else if proc && !fn {
		q += " AND ROUTINE_TYPE = 'PROCEDURE'"
	}
	names, err := readConnectionCatalogs(c.Request.Context(), db, q+" ORDER BY ROUTINE_NAME", selected.Database)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, names)
}
