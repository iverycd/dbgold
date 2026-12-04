package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/driver"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/stretchr/testify/require"
)

func TestXuguNamespaceLock(t *testing.T) {
	first := store.Connection{DBType: "xugu", Host: "127.0.0.1", Port: 5138, Database: "Catalog"}
	second := first
	second.Database = "CATALOG"
	require.Equal(t, migrationScope(&first, "Sales"), migrationScope(&second, "SALES"))
	require.NotEqual(t, migrationScope(&first, "Sales"), migrationScope(&second, "Accounts"))
}

func TestXuguMigrationEntryPoints(t *testing.T) {
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	GetSupportedPairs(c)
	var pairs []SupportedPair
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &pairs))
	var xuguPairs []SupportedPair
	for _, pair := range pairs {
		if pair.Source == "xugu" || pair.Target == "xugu" {
			xuguPairs = append(xuguPairs, pair)
		}
	}
	require.Equal(t, []SupportedPair{{Source: "mysql", Target: "xugu", SupportsViewMigration: true}}, xuguPairs)
	require.False(t, isSupportedIncrementalTarget("xugu"))
	_, err := driver.NewDriver("xugu")
	require.NoError(t, err)
	require.NoError(t, binding.Validator.ValidateStruct(&connectionRequest{Name: "dst", DBType: "xugu", Host: "db", Port: 5138, Database: "test", Username: "user", Password: "test"}))
	require.NoError(t, binding.Validator.ValidateStruct(&updateConnectionRequest{Name: "dst", DBType: "xugu", Host: "db", Port: 5138, Database: "test", Username: "user"}))
	require.NoError(t, binding.Validator.ValidateStruct(&submitTicketRequest{CaptchaID: "test", CaptchaCode: "code", SrcDBType: "mysql", DstDBType: "xugu"}))
	require.NoError(t, binding.Validator.ValidateStruct(&updateTicketInfoRequest{SrcDBType: "mysql", DstDBType: "xugu"}))
	row := batchRow{SrcDBType: "mysql", SrcHost: "src", SrcDatabase: "app", SrcUsername: "r",
		DstDBType: normalizeDBType("Xugu"), DstHost: "dst", DstDatabase: "xg_db", DstUsername: "w", TargetSchema: "MixedSchema"}
	validateBatchRow(&row, "3306", "5138")
	require.True(t, row.Supported, row.Reason)
	require.Equal(t, "MixedSchema", row.TargetSchema)
	row.SrcDBType = "oracle"
	validateBatchRow(&row, "1521", "5138")
	require.False(t, row.Supported)
	require.Empty(t, buildDSN(&store.Connection{DBType: "xugu", Host: "db", Port: 5138, Database: "d", Username: "u", Password: "p;IP=other"}))
}

func TestXuguOptionalMigrationModes(t *testing.T) {
	req := startDataMigrationRequest{ValidateData: true}
	require.ErrorContains(t, req.resolveCopyStrategies("mysql", "xugu", "both"), "逐行内容校验")
	req = startDataMigrationRequest{UseNvarchar2: true, CharInLength: true, Distributed: true, LowerCaseNames: true}
	require.NoError(t, req.resolveCopyStrategies("mysql", "xugu", "both"))
	require.False(t, req.CharInLength || req.UseNvarchar2 || req.Distributed)
	require.True(t, req.LowerCaseNames)
	owner, distributed := resolveOwnerAndDistribution("mysql", "xugu", true, true)
	require.False(t, owner || distributed)
	require.NoError(t, validateObjectMigrationOptions("mysql", "xugu", []string{"primary_keys", "indexes", "foreign_keys", "comments"}))
	require.ErrorContains(t, validateObjectMigrationOptions("mysql", "xugu", []string{"sequences"}), "自增列")
}

func TestXuguLegacyTrailingSpaceOptionIsIgnored(t *testing.T) {
	migrationHandlerTestDB(t)
	src := &store.Connection{OwnerID: 7, Name: "src", DBType: "mysql"}
	dst := &store.Connection{OwnerID: 7, Name: "dst", DBType: "xugu"}
	require.NoError(t, store.CreateConnection(src))
	require.NoError(t, store.CreateConnection(dst))
	for _, tc := range []struct {
		name    string
		handler gin.HandlerFunc
		options map[string]any
	}{
		{"start data append", StartDataMigration, map[string]any{"migrate_content": "data_only"}},
		{"preflight data append", PreflightDataMigration, map[string]any{"migrate_content": "data_only"}},
		{"preflight object only", PreflightDataMigration, map[string]any{"migrate_objects": []string{"indexes"}, "table_names": []string{"orders"}}},
		{"preflight view only", PreflightDataMigration, map[string]any{"view_names": []string{"order_count"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.options["src_conn_id"], tc.options["dst_conn_id"], tc.options["migrate_mode"] = src.ID, dst.ID, "all"
			// Trigger validation follows copy option resolution in both handlers and
			// prevents job creation or connection setup.
			tc.options["migrate_triggers"] = true
			send := func() *httptest.ResponseRecorder {
				body, err := json.Marshal(tc.options)
				require.NoError(t, err)
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("userID", uint(7))
				c.Set("role", "user")
				c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
				tc.handler(c)
				return recorder
			}
			baseline := send()
			require.Equal(t, http.StatusBadRequest, baseline.Code)
			require.Contains(t, baseline.Body.String(), "触发器迁移")
			tc.options["xugu_trim_trailing_spaces"] = true
			legacy := send()
			require.Equal(t, baseline.Code, legacy.Code)
			require.JSONEq(t, baseline.Body.String(), legacy.Body.String())
		})
	}
}

func TestXuguUnsupportedRequestsRejectedBeforeJobCreation(t *testing.T) {
	migrationHandlerTestDB(t)
	src := &store.Connection{OwnerID: 7, Name: "src", DBType: "mysql"}
	dst := &store.Connection{OwnerID: 7, Name: "dst", DBType: "xugu"}
	require.NoError(t, store.CreateConnection(src))
	require.NoError(t, store.CreateConnection(dst))
	for _, tc := range []struct {
		handler gin.HandlerFunc
		options map[string]any
		reason  string
	}{
		{StartDataMigration, map[string]any{"validate_data": true}, "逐行内容校验"},
		{PreflightDataMigration, map[string]any{"validate_data": true}, "逐行内容校验"},
		{StartObjectMigration, map[string]any{"migrate_objects": []string{"sequences"}, "table_names": []string{"orders"}}, "自增列"},
		{PreflightDataMigration, map[string]any{"migrate_objects": []string{"sequences"}, "table_names": []string{"orders"}}, "自增列"},
	} {
		tc.options["src_conn_id"], tc.options["dst_conn_id"], tc.options["migrate_mode"] = src.ID, dst.ID, "all"
		body, err := json.Marshal(tc.options)
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("userID", uint(7))
		c.Set("role", "user")
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		tc.handler(c)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Contains(t, recorder.Body.String(), tc.reason)
	}
	var count int64
	require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Count(&count).Error)
	require.Zero(t, count)
}
