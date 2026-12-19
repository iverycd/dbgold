package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOracleReadStrategyOnDataRequests(t *testing.T) {
	testCopyStrategiesOnDataRequests(t, []copyStrategyRequestCase{
		{"Oracle default", "oracle", "gaussdb", "oracle_read_strategy", "", "both", false, true, ""},
		{"Oracle offset", "oracle", "gaussdb", "oracle_read_strategy", "offset", "both", false, true, "offset"},
		{"Oracle stream", "oracle", "gaussdb", "oracle_read_strategy", "stream", "both", false, true, "stream"},
		{"Oracle stream data", "oracle", "gaussdb", "oracle_read_strategy", "stream", "data_only", false, true, "stream"},
		{"Oracle invalid strategy", "oracle", "gaussdb", "oracle_read_strategy", "range", "both", false, false, ""},
		{"Oracle other source", "mysql", "gaussdb", "oracle_read_strategy", "stream", "both", false, false, ""},
		{"Oracle other target", "oracle", "postgres", "oracle_read_strategy", "offset", "both", false, false, ""},
		{"Oracle MongoDB", "oracle", "mongodb", "oracle_read_strategy", "stream", "both", false, false, ""},
		{"Oracle schema only", "oracle", "gaussdb", "oracle_read_strategy", "stream", "schema_only", false, false, ""},
		{"Oracle objects", "oracle", "gaussdb", "oracle_read_strategy", "stream", "", true, false, ""},
	})
}

func TestOracleReadStrategyIsolation(t *testing.T) {
	for _, req := range []startDataMigrationRequest{
		{ViewNames: []string{"V"}},
		{TableNames: []string{"T"}},
		{MigrateObjects: []string{"indexes"}},
		{MySQLReadStrategy: "offset"},
		{DamengWriteStrategy: "batch"},
	} {
		req.OracleReadStrategy = "stream"
		require.Error(t, req.resolveCopyStrategies("oracle", "gaussdb", "both"))
	}
	for _, tc := range []struct {
		handler gin.HandlerFunc
		scope   string
	}{
		{MigrateViews, `"view_names":["V"]`},
		{StartObjectMigration, `"migrate_objects":["indexes"],"table_names":["T"]`},
	} {
		body := `{"src_conn_id":1,"dst_conn_id":2,"oracle_read_strategy":"stream",` + tc.scope + `}`
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		tc.handler(c)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "OracleReadStrategy")
	}
}

func TestOracleReadStrategyStartupLog(t *testing.T) {
	migrationHandlerTestDB(t)
	// A closed local port confines this test to startup and its logging.
	src := &store.Connection{DBType: "oracle", Host: "127.0.0.1", Port: 1, Database: "test"}
	dst := &store.Connection{DBType: "gaussdb"}
	for _, tc := range []struct{ name, strategy, content, batch, want string }{
		{"legacy", "", "both", "", "分页读取，每页 5000 行"},
		{"stream", "stream", "data_only", "", "单次扫描（源库已停写），每 5000 行提交一次，表内写入并发上限 3"},
		{"schema", "", "schema_only", "", ""},
		{"batch", "", "both", "excel", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := &store.DataMigrationJob{JobID: tc.name, BatchID: tc.batch, Status: "running"}
			require.NoError(t, store.CreateDataMigrationJob(record))
			job := &datamigrate.Job{LogCh: make(chan string, 16)}
			runDataMigration(t.Context(), job, record, src, dst, migrationParams{
				MigrateContent: tc.content, OracleReadStrategy: tc.strategy, PageSize: 5000, IntraTableParallel: 3,
			})
			close(job.LogCh)
			var log strings.Builder
			for line := range job.LogCh {
				log.WriteString(line)
			}
			if tc.want == "" {
				require.NotContains(t, log.String(), "Oracle 普通表")
			} else {
				require.Contains(t, log.String(), tc.want)
			}
		})
	}
}
