package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"dbgold/diff"
	"dbgold/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type schemaJobsFixture struct {
	*testing.T
	m        *schemaJobManager
	r        *gin.Engine
	src, dst store.Connection
	req      schemaCompareRequest
}

func newSchemaJobsFixture(t *testing.T, build schemaJobBuilder) *schemaJobsFixture {
	t.Helper()
	setupAnalysisDB(t)
	f := &schemaJobsFixture{T: t, m: &schemaJobManager{build: build, timeout: schemaJobTimeout, slots: make(chan struct{}, 1)}, r: gin.New()}
	for i, conn := range []*store.Connection{&f.src, &f.dst} {
		*conn = store.Connection{OwnerID: 3, Name: fmt.Sprintf("conn%d", i), Host: "localhost", Port: 5432, DBType: "postgres", Database: "saved", Username: "tester", Password: "private+password"}
		require.NoError(t, store.CreateConnection(conn))
	}
	f.req = schemaCompareRequest{
		Source: schemaCompareEndpoint{ConnectionID: f.src.ID, Catalog: "from", Namespace: "public"},
		Target: schemaCompareEndpoint{ConnectionID: f.dst.ID, Catalog: "to", Namespace: "public"},
	}
	f.r.Use(func(c *gin.Context) {
		role := c.GetHeader("role")
		owner := uint(7)
		if role == "owner" {
			owner = 3
		}
		c.Set("userID", owner)
		c.Set("role", role)
		c.Next()
	})
	f.m.register(f.r.Group("/api"))
	t.Cleanup(func() {
		f.m.active.Range(func(_, v any) bool { v.(*schemaRun).cancel(); return true })
		require.Eventually(t, func() bool {
			empty := true
			f.m.active.Range(func(_, _ any) bool { empty = false; return false })
			return empty
		}, 3*time.Second, 5*time.Millisecond)
	})
	return f
}

func (f *schemaJobsFixture) request(method, suffix, role string, body any) *httptest.ResponseRecorder {
	f.Helper()
	data, err := json.Marshal(body)
	require.NoError(f.T, err)
	ctx, cancel := context.WithCancel(f.Context())
	defer cancel() // Browser has gone away as soon as the request completed.
	r := httptest.NewRequestWithContext(ctx, method, "/api/schema/compare/jobs"+suffix, bytes.NewReader(data))
	r.Header.Set("role", role)
	res := httptest.NewRecorder()
	f.r.ServeHTTP(res, r)
	return res
}

func (f *schemaJobsFixture) submit(path string) string {
	f.Helper()
	resp := f.request("POST", path, "owner", f.req)
	require.Equal(f.T, 202, resp.Code, resp.Body.String())
	var result store.AnalysisJob
	require.NoError(f.T, json.Unmarshal(resp.Body.Bytes(), &result))
	require.NotEmpty(f.T, result.JobID)
	return "/" + result.JobID
}

func (f *schemaJobsFixture) wait(path string) store.AnalysisJob {
	f.Helper()
	require.Eventually(f.T, func() bool { _, ok := f.m.active.Load(path[1:]); return !ok }, 5*time.Second, 10*time.Millisecond)
	job, err := store.GetAnalysisJob(store.SchemaCompareKind, path[1:], 3, false)
	require.NoError(f.T, err)
	return *job
}

func TestSchemaCompareJobsHistoryAndLazyDetails(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	writer, flags := stdlog.Writer(), stdlog.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		stdlog.SetOutput(writer)
		stdlog.SetFlags(flags)
	})
	release := make(chan struct{})
	f := newSchemaJobsFixture(t, func(ctx context.Context, owner uint, src, dst *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (*schemaCompareResponse, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= schemaCompareTimeout || limit <= schemaCompareTimeout || src.Database != "from" || dst.Database != "to" || len(req.Tables) != 0 {
			return nil, errors.New("unexpected deadline or scope")
		}
		progress("读取列定义", 1, 3)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		tables := make([]diff.TableComparison, 2001)
		for i := range tables {
			tables[i] = diff.TableComparison{SourceName: fmt.Sprintf("Table%d", i), Status: "same"}
		}
		tables[0] = diff.TableComparison{SourceName: "ACT_FLOW_CATEGORY", ExpectedName: "act_flow_category",
			TargetMissing: true, Status: "review", Reason: "rowguid：长度单位需要人工核查"}
		raw := `{"source_name":"Orders","status":"different","change_ids":["id1"],"columns":[{"kind":"column","source":{"name":"Price","comment":"hidden detail"},"expected":{"name":"price"},"target":{"name":"PRICE"}}],"keys":[{"kind":"index","source":{"name":"IDX"},"expected":{"name":"idx"},"target":{"name":"iDx"}}]}`
		if err := json.Unmarshal([]byte(raw), &tables[2000]); err != nil {
			return nil, err
		}
		return &schemaCompareResponse{
			schemaComparePlan: &schemaComparePlan{ID: uuid.NewString(), owner: owner, request: req,
				Changes: []diff.Change{{ID: "id1", Table: "Orders", Kind: "column_comment", Status: diff.Applicable, Source: "column original", Target: "column target", Expected: "column expected", SQL: []string{"COMMENT ON ..."}}}},
			Tables: tables,
		}, nil
	})
	path := f.submit("")
	require.Eventually(t, func() bool {
		job, err := store.GetAnalysisJob(store.SchemaCompareKind, path[1:], 3, false)
		return err == nil && job.Stage == "读取列定义" && job.Done == 1 && job.Total == 3
	}, 3*time.Second, 30*time.Millisecond)
	running := f.request("GET", path, "owner", nil)
	require.Equal(t, 200, running.Code)
	require.NotContains(t, running.Body.String(), `"report"`)
	require.Equal(t, 409, f.request("POST", path+"/recheck", "owner", nil).Code)
	require.Equal(t, 404, f.request("GET", path+"/tables/0", "owner", nil).Code)
	for _, suffix := range []string{"/recheck", "/cancel"} {
		require.Equal(t, 404, f.request("POST", path+suffix, "other", nil).Code)
	}
	close(release)
	job := f.wait(path)
	require.Equal(t, "done", job.Status, job.Summary)
	for _, field := range []string{"trace_id=" + job.JobID, "encode_elapsed=", "save_elapsed=", "directory_bytes=", "detail_count=2002"} {
		require.Contains(t, log.String(), field)
	}
	require.NotContains(t, log.String(), "hidden detail")
	require.NotContains(t, log.String(), "private+password")
	require.Equal(t, 2001, job.Done)
	require.Equal(t, "mismatch", job.Outcome)
	require.NotContains(t, job.ConfigJSON+job.ReportJSON, "private+password")
	response := f.request("GET", path, "owner", nil)
	require.Equal(t, 200, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.NotContains(t, response.Body.String(), "hidden detail")
	require.NotContains(t, response.Body.String(), "column original")
	var out struct {
		Config schemaCompareRequest `json:"config"`
		Report schemaJobReport      `json:"report"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
	require.Equal(t, f.req, out.Config)
	require.True(t, out.Report.CanApply)
	require.NotEmpty(t, out.Report.PlanID)
	require.Len(t, out.Report.Tables, 2001)
	require.True(t, out.Report.Tables[0].TargetMissing)
	var detail diff.TableComparison
	require.NoError(t, json.Unmarshal(f.request("GET", path+"/tables/0", "owner", nil).Body.Bytes(), &detail))
	require.True(t, detail.TargetMissing)
	require.Equal(t, "review", detail.Status)
	require.Equal(t, out.Report.Tables[0].Reason, detail.Reason)
	require.Equal(t, []string{"COMMENT ON ..."}, out.Report.Changes[0].SQL)
	last := out.Report.Tables[2000]
	require.Equal(t, 2000, last.TableIndex)
	require.Empty(t, last.Columns)
	require.ElementsMatch(t, []string{"Price", "price", "PRICE", "IDX", "idx", "iDx"}, last.SearchNames)
	require.Contains(t, f.request("GET", path+"/tables/2000", "owner", nil).Body.String(), "hidden detail")
	require.Contains(t, f.request("GET", path+"/changes/id1", "owner", nil).Body.String(), "column original")
	require.Equal(t, 404, f.request("GET", path+"/tables/2001", "owner", nil).Code)
	require.Equal(t, 404, f.request("GET", path+"/changes/not-in-report", "owner", nil).Code)
	for _, suffix := range []string{"", "/tables/2000", "/changes/id1"} {
		require.Equal(t, 404, f.request("GET", path+suffix, "other", nil).Code)
	}
	list := f.request("GET", "?status=done", "owner", nil).Body.String()
	require.Contains(t, list, job.JobID)
	require.NotContains(t, list, "config")
	require.NotContains(t, list, "Orders")
	require.NotContains(t, f.request("GET", "", "other", nil).Body.String(), job.JobID)
	admin := f.request("GET", path, "admin", nil).Body.String()
	require.Contains(t, admin, `"can_apply":false`)
	require.NotContains(t, admin, out.Report.PlanID)
	plan := schemaComparePlans.get(out.Report.PlanID, 3, time.Now(), true)
	require.NotNil(t, plan)
	require.Equal(t, "column original", plan.Changes[0].Source)
	require.Equal(t, schemaConnectionDigest(&f.src), plan.sourceConfig)
	require.Equal(t, schemaConnectionDigest(&f.dst), plan.targetConfig)
	require.Contains(t, f.request("GET", path, "owner", nil).Body.String(), `"can_apply":false`)
	require.Equal(t, 200, f.request("GET", path+"/tables/2000", "owner", nil).Code)
	require.Equal(t, 409, f.request("POST", path+"/cancel", "owner", nil).Code)

	child := f.wait(f.submit(path + "/recheck"))
	require.Equal(t, job.JobID, child.ParentID)
	require.Equal(t, job.ConfigJSON, child.ConfigJSON)
	var next schemaJobReport
	require.NoError(t, json.Unmarshal([]byte(child.ReportJSON), &next))
	require.NotEqual(t, plan.ID, next.PlanID)
	require.Nil(t, schemaComparePlans.get(next.PlanID, 3, next.ExpiresAt, false))
	require.Contains(t, f.request("GET", "/"+child.JobID, "owner", nil).Body.String(), `"can_apply":false`)
	require.NoError(t, store.UpdateConnection(f.src.ID, map[string]any{"host": "elsewhere"}))
	require.Equal(t, 409, f.request("POST", path+"/recheck", "owner", nil).Code)
	require.NoError(t, store.DeleteConnection(f.src.ID))
	require.Equal(t, 409, f.request("POST", path+"/recheck", "owner", nil).Code)
	require.Equal(t, 200, f.request("GET", path+"/tables/2000", "owner", nil).Code)
}

func TestSchemaCompareJobsRejectInvalidRequest(t *testing.T) {
	f := newSchemaJobsFixture(t, nil)
	require.Equal(t, 400, f.request("POST", "", "owner", gin.H{"sql": "DROP"}).Code)
	require.Equal(t, 404, f.request("POST", "", "other", f.req).Code)
	bad := f.req
	bad.Target = bad.Source
	require.Equal(t, 400, f.request("POST", "", "owner", bad).Code)
	bad.Target.Namespace = "pg_catalog"
	require.Equal(t, 400, f.request("POST", "", "owner", bad).Code)
	bad = f.req
	bad.Tables = []string{""}
	require.Equal(t, 400, f.request("POST", "", "owner", bad).Code)
	require.NoError(t, store.UpdateConnection(f.src.ID, map[string]any{"db_type": "oracle"}))
	require.Equal(t, 400, f.request("POST", "", "owner", f.req).Code)
	var n int64
	require.NoError(t, store.DB.Model(&store.AnalysisJob{}).Count(&n).Error)
	require.Zero(t, n)
}

func TestSchemaCompareJobsCancellationAndFailures(t *testing.T) {
	for _, scenario := range []string{"cancel", "timeout", "error", "panic", "report", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			id := uuid.NewString()
			started, release := make(chan struct{}), make(chan struct{})
			f := newSchemaJobsFixture(t, func(ctx context.Context, owner uint, src, dst *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (*schemaCompareResponse, error) {
				if len(req.Tables) != 1 || req.Tables[0] != "Orders" {
					return nil, errors.New("unexpected selection")
				}
				close(started)
				switch scenario {
				case "cancel", "timeout":
					<-ctx.Done()
				case "error":
					return nil, errors.New("读取列定义 private%2Bpassword " + buildDSN(src))
				case "panic":
					panic("private+password")
				case "interrupted":
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &schemaCompareResponse{schemaComparePlan: &schemaComparePlan{ID: id, owner: owner}, Tables: []diff.TableComparison{{SourceName: "Orders"}}}, nil
			})
			f.req.Tables = []string{"Orders", "Orders"}
			if scenario == "timeout" {
				f.m.timeout = 100 * time.Millisecond
			}
			if scenario == "report" {
				// Fail after the job directory update, while inserting the details.
				require.NoError(t, store.DB.Exec("CREATE TRIGGER fail_report BEFORE INSERT ON schema_comparison_details BEGIN SELECT RAISE(ABORT, 'cannot save'); END").Error)
			}
			path := f.submit("")
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("worker did not start")
			}
			want := "failed"
			if scenario == "cancel" {
				queued := f.submit("")
				require.Equal(t, 200, f.request("POST", queued+"/cancel", "owner", nil).Code)
				require.Equal(t, "cancelled", f.wait(queued).Status)
				require.Equal(t, 200, f.request("POST", path+"/cancel", "owner", nil).Code)
				want = "cancelled"
			}
			if scenario == "interrupted" {
				require.NoError(t, store.InterruptAnalyses())
				close(release)
				want = "interrupted"
			}
			job := f.wait(path)
			require.Equal(t, want, job.Status, job.Summary)
			require.Empty(t, job.ReportJSON)
			require.NotContains(t, job.Summary, "password")
			require.NotContains(t, job.Summary, "host=localhost")
			if scenario == "error" {
				require.Contains(t, job.Summary, "读取列定义")
			}
			require.Nil(t, schemaComparePlans.get(id, 3, time.Now(), false))
			var n int64
			require.NoError(t, store.DB.Model(&store.SchemaComparisonDetail{}).Count(&n).Error)
			require.Zero(t, n)
		})
	}
}

func TestSchemaCompareJobsOutliveSynchronousTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSchemaJobsFixture(t, func(ctx context.Context, owner uint, src, dst *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (*schemaCompareResponse, error) {
			progress("读取源库列定义", 0, 0)
			select {
			case <-time.After(2 * time.Minute):
				return &schemaCompareResponse{schemaComparePlan: &schemaComparePlan{ID: uuid.NewString(), owner: owner}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		start := time.Now()
		path := f.submit("")
		synctest.Wait()
		require.Less(t, time.Since(start), time.Second)
		time.Sleep(schemaCompareTimeout + time.Second)
		resp := f.request("GET", path, "owner", nil)
		require.Contains(t, resp.Body.String(), `"status":"running"`)
		require.Contains(t, resp.Body.String(), "读取源库列定义")
		time.Sleep(30 * time.Second)
		job := f.wait(path)
		require.Equal(t, "done", job.Status, job.Summary)
		var report schemaJobReport
		require.NoError(t, json.Unmarshal([]byte(job.ReportJSON), &report))
		require.NotNil(t, schemaComparePlans.get(report.PlanID, job.OwnerID, time.Now(), true))
	})
}

func TestSchemaCompareJobsConcurrentReports(t *testing.T) {
	release := make(chan struct{})
	f := newSchemaJobsFixture(t, func(ctx context.Context, owner uint, src, dst *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (*schemaCompareResponse, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &schemaCompareResponse{schemaComparePlan: &schemaComparePlan{ID: uuid.NewString(), owner: owner}, Tables: make([]diff.TableComparison, 701)}, nil
	})
	f.m.slots = make(chan struct{}, 4)
	paths := []string{f.submit(""), f.submit(""), f.submit(""), f.submit("")}
	close(release)
	for _, path := range paths {
		job := f.wait(path)
		require.Equal(t, "done", job.Status, job.Summary)
		var report schemaJobReport
		require.NoError(t, json.Unmarshal([]byte(job.ReportJSON), &report))
		require.NotNil(t, schemaComparePlans.get(report.PlanID, job.OwnerID, time.Now(), true))
	}
}

func TestSchemaCompareJobsCancelAtCompletion(t *testing.T) {
	prepared := make(chan string, 1)
	release := make(chan struct{})
	f := newSchemaJobsFixture(t, func(ctx context.Context, owner uint, src, dst *store.Connection, req schemaCompareRequest, limit time.Duration, progress func(string, int, int)) (*schemaCompareResponse, error) {
		id := uuid.NewString()
		prepared <- id
		select {
		case <-release:
		case <-ctx.Done():
		}
		return &schemaCompareResponse{schemaComparePlan: &schemaComparePlan{ID: id, owner: owner}}, nil
	})
	path := f.submit("")
	var planID string
	select {
	case planID = <-prepared:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}
	close(release)
	cancel := f.request("POST", path+"/cancel", "owner", nil)
	job := f.wait(path)
	plan := schemaComparePlans.get(planID, job.OwnerID, time.Now(), true)
	switch cancel.Code {
	case 200:
		require.Equal(t, "cancelled", job.Status)
		require.Empty(t, job.ReportJSON)
		require.Nil(t, plan)
	case 409:
		require.Equal(t, "done", job.Status)
		require.NotEmpty(t, job.ReportJSON)
		require.NotNil(t, plan)
	default:
		t.Fatalf("unexpected cancel response %d", cancel.Code)
	}
}
