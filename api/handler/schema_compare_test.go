package handler

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/diff"
	"dbgold/store"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSchemaCompareCatalogErrors(t *testing.T) {
	for _, tc := range []struct {
		role, stage string
		limit       time.Duration
		cause       error
		status      int
		want        string
	}{
		{"源库", "读取外键和检查约束清单", schemaCompareTimeout, context.DeadlineExceeded, 504, "源库 MySQL「app-9.4.1-sp1」在「读取外键和检查约束清单」阶段超时。本次请求的总时限为 90 秒。"},
		{"目标库", "读取外键引用规则", schemaCompareTimeout, context.DeadlineExceeded, 504, "目标库 MySQL「app-9.4.1-sp1」在「读取外键引用规则」阶段超时。本次请求的总时限为 90 秒。"},
		{"源库", "读取外键列映射", schemaApplyTimeout, context.DeadlineExceeded, 504, "源库 MySQL「app-9.4.1-sp1」在「读取外键列映射」阶段超时。本次请求的总时限为 180 秒。"},
		{"目标库", "读取外键列映射", schemaCompareTimeout, errors.New("access denied (private-value)"), 502, "读取目标库结构: 读取 mysql 的 app-9.4.1-sp1 结构: 读取外键列映射: access denied (***)"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			cause := fmt.Errorf("读取 mysql 的 app-9.4.1-sp1 结构: %w", &diff.CatalogStageError{Stage: tc.stage, Err: tc.cause})
			err := schemaCatalogReadError(tc.role, "mysql", "app-9.4.1-sp1", tc.limit, cause)
			require.ErrorIs(t, err, tc.cause)
			response := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(response)
			schemaCompareError(c, err, &store.Connection{Password: "private-value"})
			require.Equal(t, tc.status, response.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.want), response.Body.String())
		})
	}
}

func TestSchemaCompareEmptyTableSelectionUsesWholeSchema(t *testing.T) {
	req := schemaCompareRequest{
		Source: schemaCompareEndpoint{ConnectionID: 1, Namespace: "source"},
		Target: schemaCompareEndpoint{ConnectionID: 2, Namespace: "target"},
		Tables: []string{},
	}
	require.NoError(t, validateSchemaCompareRequest(&req))
	require.Nil(t, req.Tables)
}

func TestSchemaCompareDatabaseSelection(t *testing.T) {
	for _, tc := range []struct {
		product, catalog, namespace, database string
	}{
		{"postgres", "Sales 2026", "public", "Sales 2026"},
		{"vastbase", "", "public", "saved"},
		{"mysql", "Sales", "Sales", "Sales"},
		{"mysql", "", "Sales", "Sales"},
		{"dameng", "", "APP", "saved"},
	} {
		saved := &store.Connection{DBType: tc.product, Database: "saved"}
		chosen, err := resolveSchemaCompareEndpoint(saved, schemaCompareEndpoint{Catalog: tc.catalog, Namespace: tc.namespace})
		require.NoError(t, err)
		require.NotSame(t, saved, chosen)
		require.Equal(t, tc.database, chosen.Database)
		require.Equal(t, "saved", saved.Database)
	}
	for _, tc := range []struct{ product, catalog, namespace string }{
		{"mysql", "a", "b"}, {"mysql", "", "information_schema"},
		{"dameng", "other", "APP"}, {"dameng", "", "SYSDBA"},
		{"postgres", "app", "pg_catalog"}, {"gaussdb", "app", "dbe_perf"},
		{"kingbase", "app", "sys_catalog"}, {"postgres", "app\x00", "public"},
	} {
		_, err := resolveSchemaCompareEndpoint(&store.Connection{DBType: tc.product}, schemaCompareEndpoint{Catalog: tc.catalog, Namespace: tc.namespace})
		require.Error(t, err, "%+v", tc)
	}
}

func TestSchemaCompareDatabaseScopeAndAccess(t *testing.T) {
	saved := &store.Connection{DBType: "postgres", Database: "default", Host: "127.0.0.1", Port: 5432}
	selected, err := resolveSchemaCompareEndpoint(saved, schemaCompareEndpoint{Catalog: "other", Namespace: "public"})
	require.NoError(t, err)
	catalog := diff.Catalog{Namespace: "public"}
	require.NotEqual(t, schemaCompareScope(saved, catalog), schemaCompareScope(selected, catalog))
	require.Equal(t, migrationScope(selected, "public"), schemaCompareScope(selected, catalog))

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	for _, result := range []*sqlmock.Rows{
		sqlmock.NewRows([]string{"db", "schema"}),
		sqlmock.NewRows([]string{"db", "schema"}).AddRow("default", "public"),
		sqlmock.NewRows([]string{"db", "schema"}).AddRow("other", "PUBLIC"),
	} {
		mock.ExpectQuery("has_schema_privilege").WithArgs("public").WillReturnRows(result)
		require.Error(t, checkSchemaCompareAccess(t.Context(), db, selected, "public"))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaCompareResponseIncludesAlignedColumnsOutsideCachedPlan(t *testing.T) {
	catalog := func(typ string) diff.Catalog {
		return diff.Catalog{Product: "postgres", Tables: map[string]*diff.Table{
			"orders": {Name: "orders", Columns: []diff.Column{
				{ColumnInfo: source.ColumnInfo{Name: "id", DataType: "integer"}},
				{ColumnInfo: source.ColumnInfo{Name: "amount", DataType: typ}},
			}},
		}}
	}
	changes, tables := diff.BuildComparison(catalog("integer"), catalog("bigint"), diff.Options{})
	require.Len(t, changes, 1)
	plan := &schemaComparePlan{ID: "preview", Changes: changes, sourceConfig: "private"}
	body, err := json.Marshal(schemaCompareResponse{schemaComparePlan: plan, Tables: tables})
	require.NoError(t, err)
	var response struct {
		ID      string        `json:"plan_id"`
		Changes []diff.Change `json:"changes"`
		Tables  []struct {
			Columns []struct {
				Status        string   `json:"status"`
				ChangedFields []string `json:"changed_fields"`
				ChangeIDs     []string `json:"change_ids"`
			} `json:"columns"`
		} `json:"tables"`
	}
	require.NoError(t, json.Unmarshal(body, &response))
	require.NotContains(t, string(body), "private")
	require.Equal(t, "preview", response.ID)
	require.Len(t, response.Changes, 1)
	require.Len(t, response.Tables, 1)
	columns := response.Tables[0].Columns
	require.Len(t, columns, 2)
	require.Equal(t, "same", columns[0].Status)
	require.Equal(t, []string{"type"}, columns[1].ChangedFields)
	require.Equal(t, []string{response.Changes[0].ID}, columns[1].ChangeIDs)
	cached, err := json.Marshal(plan)
	require.NoError(t, err)
	require.NotContains(t, string(cached), `"tables"`)
}

func TestSchemaComparePreviewRespectsOwnerExpiryAndSingleUse(t *testing.T) {
	cache := schemaComparePlanCache{plans: map[string]*schemaComparePlan{}}
	now := time.Now()
	valid := &schemaComparePlan{ID: "test", owner: 1, ExpiresAt: now.Add(time.Minute)}
	cache.save(valid, now)
	require.Nil(t, cache.get(valid.ID, 2, now, true))
	require.Same(t, valid, cache.get(valid.ID, 1, now, false))
	require.Same(t, valid, cache.get(valid.ID, 1, now, true))
	require.Nil(t, cache.get(valid.ID, 1, now, true))

	cache.save(valid, now)
	require.Nil(t, cache.get(valid.ID, 1, valid.ExpiresAt, false))
}

func TestSchemaComparePreviewCanOnlyBeClaimedOnceConcurrently(t *testing.T) {
	cache := schemaComparePlanCache{plans: map[string]*schemaComparePlan{}}
	now := time.Now()
	plan := &schemaComparePlan{ID: "shared", owner: 7, ExpiresAt: now.Add(time.Minute)}
	cache.save(plan, now)

	var workers sync.WaitGroup
	claims := make(chan *schemaComparePlan, 8)
	for range cap(claims) {
		workers.Go(func() { claims <- cache.get(plan.ID, plan.owner, now, true) })
	}
	workers.Wait()
	close(claims)
	successful := 0
	for claim := range claims {
		if claim == plan {
			successful++
		}
	}
	require.Equal(t, 1, successful)
}

func TestSchemaApplyRejectsClientSQL(t *testing.T) {
	router := gin.New()
	router.POST("/apply", ApplyTableSchemaChanges)
	req := httptest.NewRequest(http.MethodPost, "/apply",
		strings.NewReader(`{"plan_id":"test","change_ids":["id"],"sql":["ALTER TABLE example ADD x integer"]}`))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestSchemaApplySelectionRejectsMissingDependencyManualAndTamperedID(t *testing.T) {
	plan := &schemaComparePlan{Changes: []diff.Change{
		{ID: "create", Status: diff.Applicable, SQL: []string{"CREATE"}},
		{ID: "comment", Status: diff.Applicable, SQL: []string{"COMMENT"}, DependsOn: []string{"create"}},
		{ID: "manual", Status: diff.Manual},
	}}
	for _, invalid := range [][]string{{"comment"}, {"manual"}, {"create", "made-up"}, {"create", "create"}, {}} {
		_, err := selectSchemaChanges(plan, invalid)
		require.Error(t, err, "selection %v", invalid)
	}
	selected, err := selectSchemaChanges(plan, []string{"comment", "create"})
	require.NoError(t, err)
	require.Equal(t, plan.Changes[:2], selected)
}

func TestSchemaApplyGroupsNewTableAndIndexesBeforeForeignKeys(t *testing.T) {
	groups := groupSchemaChanges([]diff.Change{
		{ID: "fk", Table: "A", Order: 50, DependsOn: []string{"A", "B"}},
		{ID: "idx", Table: "A", Order: 30},
		{ID: "B", Table: "B", Order: 10},
		{ID: "A", Table: "A", Order: 10},
	})
	require.Len(t, groups, 3)
	require.Equal(t, "A", groups[0].changes[0].ID)
	require.Equal(t, "idx", groups[0].changes[1].ID)
	require.Equal(t, "B", groups[1].changes[0].ID)
	require.Equal(t, "fk", groups[2].changes[0].ID)
}

func TestSchemaApplyDDLFailureIsolatesOtherTables(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectExec("DDL A").WillReturnError(errors.New("invalid column"))
	mock.ExpectExec("DDL B").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectClose()

	results := executeSchemaChanges(context.Background(), db, diff.Catalog{Product: "dameng"}, []diff.Change{
		{ID: "a", Table: "A", Order: 10, SQL: []string{"DDL A"}},
		{ID: "a2", Table: "A", Order: 20, SQL: []string{"DDL A2"}},
		{ID: "b", Table: "B", Order: 10, SQL: []string{"DDL B"}},
		{ID: "fk", Table: "B", Order: 50, DependsOn: []string{"a", "b"}, SQL: []string{"DDL FK"}},
	}, nil)
	require.Len(t, results, 4)
	require.Equal(t, schemaFailed, results[0].Status)
	require.Equal(t, schemaSkipped, results[1].Status)
	require.Equal(t, schemaApplied, results[2].Status)
	require.Equal(t, schemaSkipped, results[3].Status)
	require.NoError(t, db.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaApplyUnknownDDLStopsSubsequentChanges(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectExec("DDL A").WillReturnError(driver.ErrBadConn)
	mock.ExpectClose()

	results := executeSchemaChanges(context.Background(), db, diff.Catalog{Product: "dameng"}, []diff.Change{
		{ID: "a", Table: "A", SQL: []string{"DDL A"}},
		{ID: "b", Table: "B", SQL: []string{"DDL B"}},
	}, nil)
	require.Len(t, results, 2)
	require.Equal(t, schemaUnknown, results[0].Status)
	require.Equal(t, schemaSkipped, results[1].Status)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaApplyGuardsMySQLCommentWithWriteLock(t *testing.T) {
	const original = "CREATE TABLE `Orders` (`Id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT 'old', PRIMARY KEY (`Id`)) ENGINE=InnoDB"
	const update = "ALTER TABLE `app`.`Orders` MODIFY COLUMN `Id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT 'new'"
	for _, tc := range []struct {
		name, previousComment, status string
	}{
		{"same column", "old", schemaApplied},
		{"comment modified after catalog reread", "original", schemaFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectExec("SET SESSION lock_wait_timeout=5").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("LOCK TABLES `app`.`Orders` WRITE").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("SET SESSION sql_mode='', sql_quote_show_create=1").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery("SHOW CREATE TABLE `app`.`Orders`").
				WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("Orders", original))
			if tc.status == schemaApplied {
				mock.ExpectExec(schemaMySQLDDLCommentMode).WithArgs("NO_ZERO_DATE").WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec(update).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec("UNLOCK TABLES").WillReturnResult(sqlmock.NewResult(0, 0))
			}
			mock.ExpectClose()
			status, err := executeSchemaStatementChange(context.Background(), db, diff.Catalog{Product: "mysql", Namespace: "app", Mode: "NO_ZERO_DATE"},
				diff.Change{Table: "Orders", Object: "Id", Kind: "column_comment", Expected: "new", Target: tc.previousComment, SQL: []string{update}})
			require.Equal(t, tc.status, status)
			if tc.status == schemaApplied {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "目标列定义已变化")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
