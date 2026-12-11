package handler

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/config"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/stretchr/testify/require"
)

type worksheetFixture struct {
	t  *testing.T
	r  *gin.Engine
	id uint
}
type executionReply struct {
	Status, Transaction string
	SessionLost         bool `json:"session_lost"`
	Steps               []worksheetStep
}

func newWorksheetFixture(t *testing.T, conn *store.Connection, opener func(context.Context, *store.Connection, string) (worksheetBackend, error)) *worksheetFixture {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	previous, previousDB := queryWorkbench, store.DB
	require.NoError(t, store.InitWithError(&config.Config{SQLitePath: dbPath}))
	require.NoError(t, store.CreateConnection(conn))
	stop, err := StartQueryWorkspaces(dbPath, "fixture", 16<<20, time.Minute)
	require.NoError(t, err)
	if opener != nil {
		queryWorkbench.open = opener
	}
	t.Cleanup(func() { stop(); _ = store.Close(); store.DB = previousDB; queryWorkbench = previous })
	r := gin.New()
	r.Use(func(c *gin.Context) {
		id, _ := strconv.Atoi(c.GetHeader("X-User"))
		c.Set("userID", uint(id))
		c.Set("role", "user")
		c.Next()
	})
	r.POST("/legacy", ExecuteQuery)
	r.POST("/s", CreateQueryWorksheet)
	r.DELETE("/s/:sid", DeleteQueryWorksheet)
	r.POST("/s/:sid/e", StartWorksheetExecution)
	r.GET("/s/:sid/e/:eid", GetWorksheetExecution)
	r.POST("/s/:sid/e/:eid/cancel", CancelWorksheetExecution)
	r.GET("/s/:sid/e/:eid/p/:rid", GetWorksheetPage)
	return &worksheetFixture{t: t, r: r, id: conn.ID}
}
func (f *worksheetFixture) req(method, path string, body any, user, want int) []byte {
	f.t.Helper()
	b, err := json.Marshal(body)
	require.NoError(f.t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User", strconv.Itoa(user))
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	require.Equal(f.t, want, w.Code, w.Body.String())
	return w.Body.Bytes()
}
func responseID(t *testing.T, data []byte) string {
	t.Helper()
	var obj struct{ ID string }
	require.NoError(t, json.Unmarshal(data, &obj))
	require.NotEmpty(t, obj.ID)
	return obj.ID
}
func (f *worksheetFixture) session() string {
	f.t.Helper()
	return "/s/" + responseID(f.t, f.req("POST", "/s", gin.H{"connection_id": f.id}, 1, 201))
}
func (f *worksheetFixture) start(s, text string) string {
	f.t.Helper()
	r := gin.H{"sql": text, "mode": "script", "confirmed": true, "confirmation_text": "fixture", "request_id": uuid.NewString()}
	return s + "/e/" + responseID(f.t, f.req("POST", s+"/e", r, 1, 202))
}
func (f *worksheetFixture) wait(path string) executionReply {
	f.t.Helper()
	var reply executionReply
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		require.NoError(f.t, json.Unmarshal(f.req("GET", path, nil, 1, 200), &reply))
		if reply.Status != "running" {
			return reply
		}
		time.Sleep(15 * time.Millisecond)
	}
	f.t.Fatalf("execution still running %s", path)
	return reply
}
func (f *worksheetFixture) run(s, text string) (string, executionReply) {
	f.t.Helper()
	path := f.start(s, text)
	reply := f.wait(path)
	require.Equal(f.t, "success", reply.Status, "%+v", reply.Steps)
	return path, reply
}
func (f *worksheetFixture) first(path string, r executionReply, offset int) any {
	f.t.Helper()
	set := r.Steps[len(r.Steps)-1].Results[0]
	var data struct{ Rows [][]any }
	require.NoError(f.t, json.Unmarshal(f.req("GET", fmt.Sprintf("%s/p/%s?offset=%d&limit=1", path, set.ID, offset), nil, 1, 200), &data))
	require.Len(f.t, data.Rows, 1)
	return data.Rows[0][0]
}
func sqliteWorksheet(t *testing.T) *worksheetFixture {
	file := filepath.Join(t.TempDir(), "business.db")
	return newWorksheetFixture(t, &store.Connection{Name: "fixture", OwnerID: 1, DBType: "postgres", Env: "production"}, func(ctx context.Context, _ *store.Connection, _ string) (worksheetBackend, error) {
		db, err := sql.Open("sqlite", file)
		if err != nil {
			return nil, err
		}
		db.SetMaxIdleConns(0)
		c, err := db.Conn(ctx)
		if err != nil {
			db.Close()
			return nil, err
		}
		return &pinnedWorksheet{product: "postgres", db: db, conn: c}, nil
	})
}
func TestWorksheetHTTPPagingIsolationAndScriptFailure(t *testing.T) {
	f := sqliteWorksheet(t)
	s := f.session()
	other := f.session()
	req := gin.H{"sql": "SELECT 1; CREATE TEMP TABLE local_t(id int);", "mode": "script", "request_id": "first"}
	f.req("POST", s+"/e", req, 1, 409)
	require.Nil(t, queryWorkbench.sessions[strings.TrimPrefix(s, "/s/")].current)
	req["confirmed"] = true
	req["confirmation_text"] = "fixture"
	path := s + "/e/" + responseID(t, f.req("POST", s+"/e", req, 1, 202))
	require.Equal(t, "success", f.wait(path).Status)
	require.Equal(t, path, s+"/e/"+responseID(t, f.req("POST", s+"/e", req, 1, 202)))
	f.req("POST", s+"/e", gin.H{"sql": "SELECT 9", "mode": "script", "request_id": "first"}, 1, 409)
	path, rs := f.run(s, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1801) SELECT i FROM n;")
	require.Equal(t, 1801, rs.Steps[0].Results[0].RowCount)
	require.EqualValues(t, 1501, f.first(path, rs, 1500))
	require.EqualValues(t, 1501, f.first(path, rs, 1500))
	f.req("GET", path, nil, 2, 404)
	f.req("GET", other+"/e/"+filepath.Base(path), nil, 1, 404)
	f.run(s, "BEGIN; INSERT INTO local_t VALUES(1);")
	fail := f.wait(f.start(s, "SELECT * FROM local_t; SELECT * FROM missing; INSERT INTO local_t VALUES(2);"))
	require.Equal(t, "failed", fail.Status)
	require.Len(t, fail.Steps, 2)
	require.Contains(t, fail.Steps[1].Error, "missing")
	require.Equal(t, "active", fail.Transaction)
	f.run(s, "ROLLBACK;")
	p, r := f.run(s, "SELECT COUNT(*) FROM local_t;")
	require.EqualValues(t, 0, f.first(p, r, 0))
	require.Equal(t, "failed", f.wait(f.start(other, "SELECT * FROM local_t")).Status)
	f.run(other, "CREATE TABLE rollback_on_close(id int);")
	f.run(s, "BEGIN; INSERT INTO rollback_on_close VALUES(1);")
	f.req("GET", path, nil, 1, 404)
	f.req("POST", s+"/e", req, 1, 409)
	f.req("DELETE", s, nil, 2, 404)
	f.req("DELETE", s, nil, 1, 204)
	f.req("GET", p, nil, 1, 404)
	empty, state := f.run(other, "SELECT COUNT(*) FROM rollback_on_close")
	require.EqualValues(t, 0, f.first(empty, state, 0))
	queryWorkbench.expire(time.Now().Add(time.Hour))
	items, err := os.ReadDir(queryWorkbench.dir)
	require.NoError(t, err)
	require.Empty(t, items)
}
func TestWorksheetSpoolRetainsPartialRows(t *testing.T) {
	s, e, step := new(queryWorksheet), &worksheetExecution{dir: t.TempDir()}, new(worksheetStep)
	out := &stepOutput{session: s, execution: e, step: step}
	require.NoError(t, out.columns([]string{"dup", "dup"}, []string{"BIGINT", "TEXT"}))
	for i := 0; i < 130; i++ {
		require.NoError(t, out.row([]any{int64(9007199254740993), "line\nvalue"}))
	}
	require.NoError(t, out.command(3))
	require.NoError(t, out.columns([]string{"x"}, []string{"TEXT"}))
	require.NoError(t, out.row([]any{nil}))
	require.NoError(t, out.finish(false))
	rows, count, err := step.Results[0].spool.page(129, 1)
	require.NoError(t, err)
	require.Equal(t, 130, count)
	require.JSONEq(t, `["9007199254740993","line\nvalue"]`, string(rows[0]))
	require.True(t, step.Results[0].Complete)
	require.EqualValues(t, 3, step.Results[1].AffectedRows)
	require.False(t, step.Results[2].Complete)
	require.Equal(t, 1, step.Results[2].RowCount)
}
func TestWorksheetDiskFailureKeepsPublishedRows(t *testing.T) {
	s, err := newQuerySpool(t.TempDir())
	require.NoError(t, err)
	for i := 0; i < 64; i++ {
		require.NoError(t, s.append([]any{i}))
	}
	require.NoError(t, s.file.Close())
	require.NoError(t, s.append([]any{64}))
	require.True(t, errors.Is(s.finish(), os.ErrClosed))
	_, count, err := s.page(62, 2)
	require.NoError(t, err)
	require.Equal(t, 64, count)
}

type interruptedWorksheet struct {
	calls, closes int
}

func (w *interruptedWorksheet) transaction() string { return "idle" }
func (w *interruptedWorksheet) close()              { w.closes++ }
func (w *interruptedWorksheet) execute(_ context.Context, b queryBatch, out worksheetOutput) error {
	w.calls++
	if b.RiskLevel != "readonly" {
		return driver.ErrBadConn
	}
	if err := out.columns([]string{"id"}, []string{"INT"}); err != nil {
		return err
	}
	for i := 0; i < 131; i++ {
		if err := out.row([]any{i}); err != nil {
			return err
		}
	}
	return errors.New("fixture: result stream interrupted")
}

func TestWorksheetInterruptionsDoNotReplay(t *testing.T) {
	backend := new(interruptedWorksheet)
	f := newWorksheetFixture(t, &store.Connection{Name: "fixture", OwnerID: 1, DBType: "postgres"}, func(context.Context, *store.Connection, string) (worksheetBackend, error) { return backend, nil })
	s := f.session()
	p := f.start(s, "SELECT 1")
	r := f.wait(p)
	require.Equal(t, "failed", r.Status)
	require.Len(t, r.Steps, 1)
	require.False(t, r.Steps[0].Results[0].Complete)
	require.Equal(t, 131, r.Steps[0].Results[0].RowCount)
	require.EqualValues(t, 130, f.first(p, r, 130))
	require.Contains(t, r.Steps[0].Error, "interrupted")
	req := gin.H{"sql": "UPDATE t SET v=1", "mode": "script", "request_id": "lost-write", "confirmed": true}
	id := responseID(t, f.req("POST", s+"/e", req, 1, 202))
	r = f.wait(s + "/e/" + id)
	require.Equal(t, "unknown", r.Status)
	require.True(t, r.SessionLost)
	require.Equal(t, id, responseID(t, f.req("POST", s+"/e", req, 1, 202)))
	req["request_id"] = "again"
	f.req("POST", s+"/e", req, 1, 410)
	f.req("DELETE", s, nil, 1, 204)
	require.Equal(t, 2, backend.calls)
	require.Equal(t, 1, backend.closes)
	records, err := store.ListQueryAudits(store.QueryAuditFilter{OwnerID: 1})
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, "unknown", records[0].Status)
	require.True(t, records[1].Truncated)
}

func TestWorksheetRestartCleansOnlyExecutionDirectories(t *testing.T) {
	previous := queryWorkbench
	defer func() { queryWorkbench = previous }()
	path := filepath.Join(t.TempDir(), "app.db")
	stop, err := StartQueryWorkspaces(path, "fixture", 0, 0)
	require.NoError(t, err)
	dir := queryWorkbench.dir
	stop()
	leftover, err := os.MkdirTemp(dir, "execution-")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(leftover, "rows-1"), []byte("[1]\n"), 0600))
	sentinel := filepath.Join(dir, "unrelated")
	require.NoError(t, os.WriteFile(sentinel, nil, 0600))
	stop, err = StartQueryWorkspaces(path, "fixture", 0, 0)
	require.NoError(t, err)
	defer stop()
	require.NoFileExists(t, filepath.Join(leftover, "rows-1"))
	require.FileExists(t, sentinel)
}

func TestWorksheetScriptSizeIsSeparateFromLegacyAPI(t *testing.T) {
	f := sqliteWorksheet(t)
	s := f.session()
	long := "/*" + strings.Repeat("a", 1<<20) + "*/ SELECT 1"
	_, r := f.run(s, long)
	require.Equal(t, 1, r.Steps[0].Results[0].RowCount)
	_, err := analyzeQuerySQL(long)
	require.ErrorContains(t, err, "1 MiB")
	queryWorkbench.maxBytes = 32
	f.req("POST", s+"/e", gin.H{"sql": strings.Repeat(" ", 32) + "SELECT 1", "mode": "script", "request_id": "size"}, 1, 413)
}

func TestWorksheetTDSStateTracksOnlyDriverTransactionEvents(t *testing.T) {
	w := &pinnedWorksheet{product: "sqlserver", tds: new(tdsTransactions)}
	w.tds.Log(context.Background(), msdsn.LogMessages, "BEGIN TRANSACTION from PRINT")
	require.Equal(t, "idle", w.transaction())
	w.tds.Log(context.Background(), msdsn.LogTransaction, "BEGIN TRANSACTION 0102")
	require.Equal(t, "active", w.transaction())
	w.tds.Log(context.Background(), msdsn.LogTransaction, "ROLLBACK TRANSACTION 0102")
	require.Equal(t, "idle", w.transaction())
}
