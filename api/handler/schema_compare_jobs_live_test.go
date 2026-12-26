package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/diff"
	"dbgold/store"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Use a dedicated test server. All DDL is confined to private schemas created
// for this test. Only the application job store uses the temporary SQLite file.
func TestSchemaCompareJobsPostgresLive(t *testing.T) {
	if os.Getenv("DBGOLD_SCHEMA_COMPARE_TEST_DDL") != "1" || os.Getenv("DBGOLD_SCHEMA_COMPARE_POSTGRES_PORT") == "" {
		t.Skip("requires dedicated PostgreSQL fixtures with DBGOLD_SCHEMA_COMPARE_TEST_DDL=1")
	}
	port, err := strconv.Atoi(os.Getenv("DBGOLD_SCHEMA_COMPARE_POSTGRES_PORT"))
	require.NoError(t, err)
	require.Positive(t, port)
	f := newSchemaJobsFixture(t, buildSchemaComparison)
	f.r.POST("/api/schema/compare/apply", ApplyTableSchemaChanges)
	conn := &store.Connection{OwnerID: 3, Name: "jobs-live", DBType: "postgres", Host: "127.0.0.1", Port: port, Database: "postgres", Username: "postgres", Password: os.Getenv("DBGOLD_SCHEMA_COMPARE_TEST_PASSWORD")}
	require.NoError(t, store.CreateConnection(conn))
	db, err := openQueryDB(conn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	exec := func(stmt string) {
		t.Helper()
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	prefix := "jobs_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	src, dst := prefix+"_src", prefix+"_dst"
	for _, name := range []string{src, dst} {
		exec("CREATE SCHEMA " + name)
		t.Cleanup(func() {
			cleanupCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			_, err := db.ExecContext(cleanupCtx, "DROP SCHEMA "+name+" CASCADE")
			require.NoError(t, err)
		})
		exec("CREATE TABLE " + name + ".parent (id integer PRIMARY KEY)")
		exec("CREATE TABLE " + name + ".logs (id integer)")
	}
	exec("CREATE TABLE " + dst + ".region (id integer PRIMARY KEY)")
	exec("ALTER TABLE " + dst + ".parent ADD COLUMN region_id integer REFERENCES " + dst + ".region(id)")
	exec("CREATE TABLE " + src + ".child (id integer PRIMARY KEY, parent_id integer, CONSTRAINT fk_child FOREIGN KEY(parent_id) REFERENCES " + src + ".parent(id))")
	f.req = schemaCompareRequest{
		Source: schemaCompareEndpoint{ConnectionID: conn.ID, Catalog: conn.Database, Namespace: src},
		Target: schemaCompareEndpoint{ConnectionID: conn.ID, Catalog: conn.Database, Namespace: dst},
		Tables: []string{"child"},
	}
	compare := func(parent string) (string, schemaJobReport) {
		t.Helper()
		path := f.submit(parent)
		var state struct {
			store.AnalysisJob
			Report *schemaJobReport `json:"report"`
		}
		require.Eventually(t, func() bool {
			res := f.request("GET", path, "owner", nil)
			return res.Code == 200 && json.Unmarshal(res.Body.Bytes(), &state) == nil && state.Status != "running"
		}, 10*time.Second, 25*time.Millisecond)
		require.Equal(t, "done", state.Status, state.Summary)
		require.NotNil(t, state.Report)
		require.True(t, state.Report.CanApply)
		return path, *state.Report
	}
	apply := func(report schemaJobReport, want int) {
		t.Helper()
		var ids []string
		for _, change := range report.Changes {
			if change.Status == diff.Applicable {
				ids = append(ids, change.ID)
			}
		}
		require.NotEmpty(t, ids)
		body, err := json.Marshal(schemaApplyRequest{PlanID: report.PlanID, ChangeIDs: ids})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(ctx, "POST", "/api/schema/compare/apply", bytes.NewReader(body))
		request.Header.Set("role", "owner")
		res := httptest.NewRecorder()
		f.r.ServeHTTP(res, request)
		require.Equal(t, want, res.Code, res.Body.String())
		if want != 200 {
			return
		}
		var out struct {
			Results []schemaApplyResult `json:"results"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &out))
		require.Len(t, out.Results, len(ids))
		for _, r := range out.Results {
			require.Equal(t, schemaApplied, r.Status, r.Error)
		}
	}
	path, initial := compare("")
	require.Len(t, initial.Tables, 1)
	require.Equal(t, "child", initial.Tables[0].SourceName)
	var detail diff.TableComparison
	raw := f.request("GET", path+"/tables/0", "owner", nil)
	require.Equal(t, 200, raw.Code)
	require.NoError(t, json.Unmarshal(raw.Body.Bytes(), &detail))
	require.Len(t, detail.Columns, 2)
	require.Len(t, initial.Changes, 2)
	for _, change := range initial.Changes {
		require.Equal(t, "child", change.Table)
		require.Equal(t, diff.Applicable, change.Status, change.Reason)
	}
	require.Equal(t, "table_missing", initial.Changes[0].Kind)
	require.Equal(t, "foreign", initial.Changes[1].Kind)
	require.Contains(t, initial.Changes[1].DependsOn, initial.Changes[0].ID)
	require.Contains(t, f.request("GET", path+"/changes/"+initial.Changes[1].ID, "owner", nil).Body.String(), "fk_child")
	// Expire this preview without sleeping. The persisted report must not
	// restore execution rights, while a recheck gets its own preview.
	require.Nil(t, schemaComparePlans.get(initial.PlanID, 3, initial.ExpiresAt, false))
	require.Contains(t, f.request("GET", path, "owner", nil).Body.String(), `"can_apply":false`)
	apply(initial, 409)
	next, stale := compare(path + "/recheck")
	require.NotEqual(t, initial.PlanID, stale.PlanID)
	exec("ALTER TABLE " + dst + ".parent DROP CONSTRAINT parent_pkey")
	apply(stale, 409)
	var absent bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL", dst+".child").Scan(&absent))
	require.True(t, absent)
	exec("ALTER TABLE " + dst + ".parent ADD PRIMARY KEY (id)")
	_, conflict := compare(next + "/recheck")
	exec("CREATE VIEW " + dst + ".child AS SELECT 1 AS id")
	apply(conflict, 409)
	exec("DROP VIEW " + dst + ".child")
	_, changed := compare(next + "/recheck")
	exec("ALTER TABLE " + src + ".child ADD COLUMN changed integer")
	apply(changed, 409)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL", dst+".child").Scan(&absent))
	require.True(t, absent)
	_, valid := compare(next + "/recheck")
	// Transitive dependencies and PG relations named like a foreign key
	// cannot affect the selected child's definition or DDL.
	exec("ALTER TABLE " + dst + ".region ADD COLUMN memo integer")
	exec("CREATE TABLE " + dst + ".fk_child (id integer)")
	exec("ALTER TABLE " + src + ".logs ADD COLUMN unrelated integer")
	exec("ALTER TABLE " + dst + ".logs ADD COLUMN unrelated integer")
	apply(valid, 200)
	apply(valid, 409)
	var fkCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM pg_constraint WHERE contype='f' AND conrelid=$1::regclass AND confrelid=$2::regclass", dst+".child", dst+".parent").Scan(&fkCount))
	require.Equal(t, 1, fkCount)

	// An otherwise unrelated column still invalidates a full-schema preview.
	f.req.Tables = nil
	exec("ALTER TABLE " + src + ".child ADD COLUMN memo integer")
	_, full := compare("")
	require.Len(t, full.Tables, 5)
	exec("ALTER TABLE " + dst + ".logs ADD COLUMN other integer")
	apply(full, 409)

	f.req.Tables = []string{"region", "missing"}
	_, partial := compare("")
	require.Len(t, partial.Tables, 2)
	require.Len(t, partial.Changes, 2)
	byTable := map[string]string{}
	for _, c := range partial.Changes {
		byTable[c.Table] = c.Kind
		require.Equal(t, diff.Manual, c.Status)
	}
	require.Equal(t, map[string]string{"region": "table_extra", "missing": "table_unsupported"}, byTable)
	f.req.Tables = []string{"missing"}
	_, missing := compare("")
	require.Len(t, missing.Tables, 1)
	require.Len(t, missing.Changes, 1)
	require.Contains(t, missing.Changes[0].Reason, "均未找到")
}
