package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"dbgold/datamigrate"
	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/stretchr/testify/require"
)

const tableTypeRepairPath = "/jobs/type-repair/repairs/orders"

func TestTableTypeRepairSupportedDirectionDeclarations(t *testing.T) {
	for _, pair := range supportedPairs {
		t.Run(pair.Source+"_to_"+pair.Target, func(t *testing.T) {
			job := &store.DataMigrationJob{SrcDBType: pair.Source, DstDBType: pair.Target, Status: "failed"}
			object := repair.Object{Kind: "table", SourceName: "T", TargetName: "T", Status: "failed"}
			response := repairObjectResponse(job, object)
			if isPGFamilyPair(pair.Source, pair.Target) {
				require.False(t, response.TableTypeEditable)
				require.False(t, response.TableAlterEditable)
				require.Contains(t, response.TableTypeBlocker, "原始计划")
				require.Contains(t, response.TableAlterBlocker, "原始计划")
				return
			}
			if pair.Target == "mongodb" || pair.Target == "gbase8a" {
				require.False(t, response.TableTypeEditable)
				require.False(t, response.TableAlterEditable)
				return
			}
			editable := pair.Target != "xugu" || pair.Source == "mysql"
			require.Equal(t, editable, response.TableTypeEditable)
			require.Equal(t, editable, response.TableAlterEditable)
			const desired = "DECIMAL(18,4)"
			types := map[string]string{"Amount": desired}
			sourceType := "integer"
			if pair.Source == "sqlserver" {
				sourceType = "int"
			}
			metadata := source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "Amount", DataType: sourceType}}}
			options := dialect.TypeOpt{TargetColumnTypes: types}
			name := func(s string) string { return s }
			version := dialect.MySQLVersion{Major: 8, Minor: 0, Patch: 30}
			var planner dialect.Dialect
			switch pair.Target {
			case "mysql":
				mysql := dialect.NewMySQL()
				if source.IsPGFamily(pair.Source) {
					units, _, err := mysql.PGTableStatementsWithTypes("APP", source.PGTable{Info: metadata}, version, name, options)
					require.NoError(t, err)
					require.Contains(t, dialect.JoinSQL(units), desired)
					return
				}
				if pair.Source == "oracle" {
					plan, err := mysql.PlanOracleMySQLTable("APP", &metadata, dialect.OracleMySQLOptions{Version: version, TargetColumnTypes: types}, name)
					require.NoError(t, err)
					require.Contains(t, dialect.JoinSQL(plan.Statements), desired)
					return
				}
				planner = mysql
			case "oracle":
				planner = dialect.NewOracle()
			case "dameng":
				if pair.Source == "dameng" {
					sql, found, err := damengnative.ReplaceTableColumnTypes(`CREATE TABLE "APP"."T"("Amount" INTEGER NOT NULL)`, map[string]string{"Amount": "INTEGER"}, types)
					require.NoError(t, err)
					require.True(t, found)
					require.Contains(t, sql, desired+" NOT NULL")
					return
				}
				planner = dialect.NewDaMeng()
			case "sqlserver":
				planner = dialect.NewSQLServer()
			case "oscar":
				planner = dialect.NewOscar()
			case "xugu":
				planner = dialect.NewXugu()
			default:
				require.True(t, source.IsPGFamily(pair.Target))
				planner = dialect.NewPostgres(pair.Target)
			}
			units, err := planner.CreateTableStatements("APP", &metadata, pair.Source, options, name)
			require.NoError(t, err)
			require.Contains(t, dialect.JoinSQL(units), desired)
		})
	}
}

type tableTypeTestReader struct {
	source.Reader
	precision int64
}

func (*tableTypeTestReader) DBType() string { return "mysql" }
func (*tableTypeTestReader) Close() error   { return nil }

func (*tableTypeTestReader) GetPrimaryKey(context.Context, string) ([]string, error) {
	return nil, nil
}

func (*tableTypeTestReader) ReadPage(_ context.Context, _ string, _ []string, offset int64, _ int64) ([]string, []string, [][]any, error) {
	if offset > 0 {
		return nil, nil, nil, nil
	}
	return []string{"Amount"}, []string{"DECIMAL"}, [][]any{{"1.234"}}, nil
}

func (r *tableTypeTestReader) GetTableDDLInfo(_ context.Context, name string) (*source.TableDDLInfo, error) {
	return &source.TableDDLInfo{
		TableName: name,
		Columns:   []source.ColumnInfo{{Name: "Amount", DataType: "decimal", Precision: r.precision, Scale: 3}},
	}, nil
}

type tableTypeTestWriter struct{ target.Writer }

func (*tableTypeTestWriter) DBType() string           { return "postgres" }
func (*tableTypeTestWriter) Close() error             { return nil }
func (*tableTypeTestWriter) Dialect() dialect.Dialect { return dialect.NewPostgres("postgres") }

type tableTypeHandlerFixture struct {
	reader       tableTypeTestReader
	targetExists bool
	opened       int
	original     repair.Object
}

func seedTableTypeHandler(t *testing.T, status string) *tableTypeHandlerFixture {
	t.Helper()
	db := repairPersistenceDB(t)
	require.NoError(t, db.AutoMigrate(&store.Connection{}, &store.DataMigrationJob{}, &store.DataMigrationReport{}, &store.MigrationRepairAttempt{}))
	src := &store.Connection{OwnerID: 1, DBType: "mysql", Host: "127.0.0.1", Port: 3306, Database: "sales", Username: "reader"}
	dst := &store.Connection{OwnerID: 1, DBType: "postgres", Host: "127.0.0.1", Port: 5432, Database: "target", Username: "writer"}
	require.NoError(t, store.CreateConnection(src))
	require.NoError(t, store.CreateConnection(dst))
	cfg := repairJSON(datamigrate.Config{Mode: "all", Content: "both", LowerCaseNames: true})
	j := &store.DataMigrationJob{
		JobID: "type-repair", OwnerID: 1, Status: "failed", SrcDBType: src.DBType, DstDBType: dst.DBType,
		SrcConnID: src.ID, DstConnID: dst.ID, SourceDatabase: src.Database, SourceConnectionDatabase: src.Database,
		DstConnDatabase: dst.Database, DstSchema: "app", RepairConfigJSON: cfg,
	}
	require.NoError(t, store.CreateDataMigrationJob(j))
	o := repair.Object{
		ID: "orders", Kind: "table", Name: "Orders", SourceName: "Orders", SourceTable: "Orders", Table: "orders", TargetName: "orders", Schema: "app",
		Status: status, OriginalStatus: "failed", DataStatus: "pending", Error: "原始失败\n原文细节", OriginalError: "原始失败\n原文细节",
		ColumnMapping: map[string]string{"Amount": "amount"},
	}
	b := &store.MigrationRepairBinding{
		JobID: j.JobID, SrcConnID: src.ID, DstConnID: dst.ID, SourceDatabase: src.Database, TargetSchema: o.Schema,
		SourceFingerprint: connectionFingerprint(src), TargetFingerprint: connectionFingerprint(dst), Configured: true, ConfigJSON: cfg, Version: 1,
	}
	require.NoError(t, store.SeedMigrationRepairs(b, []store.MigrationRepairObject{{JobID: j.JobID, ObjectID: o.ID, Version: 1, ObjectJSON: repairJSON(o)}}))
	f := &tableTypeHandlerFixture{reader: tableTypeTestReader{precision: 12}, original: o}
	previousOpen, previousAbsent := openTableTypeRepair, checkTableTypeTargetAbsent
	t.Cleanup(func() { openTableTypeRepair, checkTableTypeTargetAbsent = previousOpen, previousAbsent })
	openTableTypeRepair = func(_ context.Context, sourceConn, targetConn *store.Connection, binding *store.MigrationRepairBinding) (source.Reader, target.Writer, error) {
		require.Equal(t, src.ID, sourceConn.ID)
		require.Equal(t, dst.ID, targetConn.ID)
		require.Equal(t, o.Schema, binding.TargetSchema)
		f.opened++
		return &f.reader, &tableTypeTestWriter{}, nil
	}
	checkTableTypeTargetAbsent = func(_ context.Context, _ target.Writer, obj repair.Object) error {
		require.Equal(t, o.TargetName, obj.TargetName)
		if f.targetExists {
			return errors.New("目标表已存在")
		}
		return nil
	}
	return f
}

type tableTypeHandlerPreview struct {
	Version     int
	Operation   string
	Fingerprint string
	Blocker     string
	Columns     []repair.TableTypeColumn
	Units       []repair.Unit
}

func readTableTypeHandlerPreview(t *testing.T, req tableTypeRepairRequest) tableTypeHandlerPreview {
	t.Helper()
	r := repairRequest(t, http.MethodPost, tableTypeRepairPath, repairJSON(req), 1, PreviewMigrationRepairTableTypes)
	require.Equal(t, http.StatusOK, r.Code, r.Body.String())
	var preview tableTypeHandlerPreview
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &preview))
	return preview
}

func TestTableTypeRepairPreviewAndSaveKeepOriginalReportAndUseGeneratedSQL(t *testing.T) {
	f := seedTableTypeHandler(t, "failed")
	metadata := readTableTypeHandlerPreview(t, tableTypeRepairRequest{Version: 1, Operation: "create"})
	require.Equal(t, 1, metadata.Version)
	require.Empty(t, metadata.Fingerprint)
	require.Empty(t, metadata.Units)
	require.Len(t, metadata.Columns, 1)
	require.Equal(t, "Amount", metadata.Columns[0].SourceName)
	require.Equal(t, "amount", metadata.Columns[0].TargetName)

	req := tableTypeRepairRequest{Version: 1, ColumnTypes: map[string]string{"Amount": "NUMERIC(20,4)"}, ColumnMapping: map[string]string{"Amount": "amount_fixed"}}
	preview := readTableTypeHandlerPreview(t, req)
	require.NotEmpty(t, preview.Fingerprint)
	require.Len(t, preview.Units, 1)
	require.True(t, preview.Units[0].Selected)
	require.Contains(t, preview.Units[0].SQL, `CREATE TABLE "app"."orders"`)
	require.Contains(t, preview.Units[0].SQL, `"amount_fixed" NUMERIC(20,4)`)
	require.NotContains(t, preview.Units[0].SQL, "DROP")
	row, err := store.GetMigrationRepairObject("type-repair", "orders")
	require.NoError(t, err)
	require.Equal(t, 1, row.Version)
	require.JSONEq(t, repairJSON(f.original), row.ObjectJSON)

	req.PlanFingerprint = preview.Fingerprint
	body := struct {
		tableTypeRepairRequest
		Mode  string        `json:"mode"`
		Units []repair.Unit `json:"units"`
	}{req, "table_types", []repair.Unit{{SQL: `CREATE TABLE "other"."orders" (id text)`, Selected: true}}}
	response := repairRequest(t, http.MethodPut, tableTypeRepairPath, repairJSON(body), 1, SaveMigrationRepairDraft)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var saved struct {
		Object  repair.Object
		Version int
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &saved))
	require.Equal(t, 2, saved.Version)
	require.Equal(t, "draft", saved.Object.Status)
	require.Equal(t, f.original.OriginalError, saved.Object.OriginalError)
	require.Equal(t, preview.Units, saved.Object.Units)
	require.NotNil(t, saved.Object.TableTypePlan)
	require.Equal(t, 1, saved.Object.TableTypePlan.BindingVersion)
	require.Equal(t, map[string]string{"amount_fixed": "NUMERIC(20,4)"}, saved.Object.TableTypePlan.TargetTypes)
	var attempts int64
	require.NoError(t, store.DB.Model(&store.MigrationRepairAttempt{}).Count(&attempts).Error)
	require.Zero(t, attempts)
}

func TestTableTypeRepairRejectsUnauthorizedStaleAndUnsafeRequests(t *testing.T) {
	t.Run("unowned job or stale object never opens a connection", func(t *testing.T) {
		f := seedTableTypeHandler(t, "failed")
		r := repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1}`, 2, PreviewMigrationRepairTableTypes)
		require.Equal(t, http.StatusNotFound, r.Code, r.Body.String())
		r = repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":2}`, 1, PreviewMigrationRepairTableTypes)
		require.Equal(t, http.StatusConflict, r.Code, r.Body.String())
		require.Zero(t, f.opened)
	})
	t.Run("unknown outcome cannot be revised", func(t *testing.T) {
		f := seedTableTypeHandler(t, "unknown")
		r := repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1,"operation":"create"}`, 1, PreviewMigrationRepairTableTypes)
		require.Equal(t, http.StatusBadRequest, r.Code, r.Body.String())
		require.Zero(t, f.opened)
	})
	t.Run("existing target does not produce an executable preview", func(t *testing.T) {
		f := seedTableTypeHandler(t, "failed")
		f.targetExists = true
		r := repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1,"column_types":{"Amount":"NUMERIC(20,4)"}}`, 1, PreviewMigrationRepairTableTypes)
		require.Equal(t, http.StatusBadRequest, r.Code, r.Body.String())
		require.Contains(t, r.Body.String(), "目标表已存在")
	})
	t.Run("type field cannot contain statement boundaries", func(t *testing.T) {
		seedTableTypeHandler(t, "failed")
		r := repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1,"column_types":{"Amount":"INTEGER; INVALID"}}`, 1, PreviewMigrationRepairTableTypes)
		require.Equal(t, http.StatusBadRequest, r.Code, r.Body.String())
	})
	t.Run("narrowing a decimal reports the loss before save", func(t *testing.T) {
		seedTableTypeHandler(t, "failed")
		r := repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1,"column_types":{"Amount":"NUMERIC(20,2)"}}`, 1, PreviewMigrationRepairTableTypes)
		require.Equal(t, http.StatusBadRequest, r.Code, r.Body.String())
		require.Contains(t, r.Body.String(), "不能无损写入")
	})
	t.Run("changed override, source definition or connection binding invalidates a reviewed plan", func(t *testing.T) {
		f := seedTableTypeHandler(t, "failed")
		req := tableTypeRepairRequest{Version: 1, ColumnTypes: map[string]string{"Amount": "NUMERIC(20,4)"}}
		preview := readTableTypeHandlerPreview(t, req)
		req.PlanFingerprint = preview.Fingerprint
		save := func(req tableTypeRepairRequest) {
			t.Helper()
			body := struct {
				tableTypeRepairRequest
				Mode string `json:"mode"`
			}{req, "table_types"}
			r := repairRequest(t, http.MethodPut, tableTypeRepairPath, repairJSON(body), 1, SaveMigrationRepairDraft)
			require.Equal(t, http.StatusConflict, r.Code, r.Body.String())
		}
		altered := req
		altered.ColumnTypes = map[string]string{"Amount": "NUMERIC(21,4)"}
		save(altered)
		f.reader.precision++
		save(req)
		f.reader.precision--
		require.NoError(t, store.DB.Model(&store.MigrationRepairBinding{}).Where("job_id = ?", "type-repair").Update("version", 2).Error)
		save(req)
		row, err := store.GetMigrationRepairObject("type-repair", "orders")
		require.NoError(t, err)
		require.Equal(t, 1, row.Version)
		require.JSONEq(t, repairJSON(f.original), row.ObjectJSON)
	})
}
