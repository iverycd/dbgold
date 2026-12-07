package target

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

const xuguRepairUnionView = `-- revise target view
CREATE OR REPLACE VIEW "Mixed"."View" ("Text") AS
SELECT CAST('first' AS VARCHAR(32)) FROM DUAL
UNION ALL SELECT CAST(q'[second; a\b]' AS VARCHAR(32)) FROM DUAL;
`

func TestValidateXuguManualRepair(t *testing.T) {
	for _, tc := range []struct {
		name string
		obj  repair.Object
		good string
		bad  []string
	}{
		{name: "view", obj: repair.Object{Kind: "view", TargetName: "View"}, good: xuguRepairUnionView,
			bad: []string{`CREATE VIEW "Elsewhere"."View" AS SELECT ID FROM "Base"`, `CREATE VIEW "Mixed"."Other" AS SELECT 1 FROM DUAL`,
				`CREATE MATERIALIZED VIEW "View" AS SELECT 1 FROM DUAL`, `CREATE VIEW "View" AS SELECT 1 FROM DUAL; DROP VIEW "Other"`,
				`CREATE VIEW "View" AS WITH a AS (DELETE FROM "Base") SELECT * FROM a`,
				`CREATE VIEW "View" AS SELECT 'a\b' FROM DUAL`, `CREATE VIEW "View" AS SELECT 1 FROM DUAL /* a /* b */ c */`,
				`CREATE VIEW "View" AS SELECT 1 FROM DUAL /*! guard */`, `CREATE VIEW "View" AS SELECT 1 FROM DUAL;;`,
				"-- decoy\rCREATE VIEW \"View\" AS SELECT 1 FROM DUAL\nCREATE VIEW \"Other\" AS SELECT 2 FROM DUAL",
				`CREATE VIEW "Catalog"."Mixed"."View" AS SELECT 1 FROM DUAL`, `CREATE VIEW Different AS SELECT 1 FROM DUAL`}},
		{name: "unqualified native name", obj: repair.Object{Kind: "view", TargetName: "VIEW_1"}, good: "-- revised\r\ncreate view view_1 as select 1 from dual"},
		{name: "historical view without generated DDL", obj: repair.Object{Kind: "view", TargetName: "View", Legacy: true}, good: xuguRepairUnionView},
		{name: "quoted unicode and doubled quote", obj: repair.Object{Kind: "view", TargetName: `名"称`}, good: `CREATE VIEW "名""称" AS SELECT 1 FROM DUAL`},
		{name: "ordinary table", obj: repair.Object{Kind: "table", TargetName: "Base", Table: "Base"},
			good: `CREATE TABLE "Mixed"."Base" ("ID" BIGINT NOT NULL, "V" VARCHAR(32) DEFAULT 'abc;def')`,
			bad: []string{`CREATE TABLE "Base" AS SELECT 1 FROM DUAL`, `CREATE TABLE "Base" ("ID" BIGINT) AS SELECT 1 FROM DUAL`,
				`CREATE TABLE "Base" (SELECT 1 FROM DUAL)`,
				`CREATE TABLE IF NOT EXISTS "Base" ("ID" BIGINT)`, `CREATE TEMP TABLE "Base" ("ID" BIGINT)`,
				`CREATE TABLE "Base" ("ID" INT) PARTITION BY RANGE ("ID")`, `ALTER TABLE "Base" ADD "ID" INT`, `DROP TABLE "Base"`}},
		{name: "primary key", obj: repair.Object{Kind: "primary_key", TargetName: "PkBase", Table: "Base"},
			good: `ALTER TABLE "Mixed"."Base" ADD CONSTRAINT "PkBase" PRIMARY KEY ("ID" ASC, "Order" DESC)`,
			bad: []string{`ALTER TABLE "Base" ADD CONSTRAINT "OtherPK" PRIMARY KEY ("ID")`, `ALTER TABLE "Other" ADD CONSTRAINT "PkBase" PRIMARY KEY ("ID")`,
				`ALTER TABLE "Base" ADD PRIMARY KEY ("ID")`, `ALTER TABLE "Base" ADD CONSTRAINT "PkBase" PRIMARY KEY ("ID"), DROP COLUMN "V"`}},
		{name: "foreign key", obj: repair.Object{Kind: "foreign_key", TargetName: "FkBase", Table: "Base", ForeignKey: &source.FKInfo{TableName: "Base", RefTable: "Parent"}},
			good: `ALTER TABLE "Mixed"."Base" ADD CONSTRAINT "FkBase" FOREIGN KEY ("ParentId") REFERENCES "Mixed"."Parent" ("ID") ON DELETE SET NULL ON UPDATE NO ACTION`,
			bad: []string{`ALTER TABLE "Base" ADD CONSTRAINT "FkBase" FOREIGN KEY ("ParentId") REFERENCES "Elsewhere"."Parent" ("ID")`,
				`ALTER TABLE "Base" ADD CONSTRAINT "FkBase" FOREIGN KEY ("ParentId") REFERENCES "Other" ("ID")`,
				`ALTER TABLE "Base" ADD CONSTRAINT "FkBase" FOREIGN KEY ("ParentId") REFERENCES "Parent" ("ID") ON DELETE CASCADE ON DELETE RESTRICT`}},
		{name: "secondary index", obj: repair.Object{Kind: "index", TargetName: "Base_Ix", Table: "Base"},
			good: `CREATE UNIQUE INDEX "Base_Ix" ON "Mixed"."Base" ("Order" DESC, "ID")`,
			bad: []string{`CREATE INDEX "Base_Other" ON "Base" ("ID")`, `CREATE INDEX "Base_Ix" ON "Other" ("ID")`,
				`CREATE INDEX "Elsewhere"."Base_Ix" ON "Mixed"."Base" ("ID")`, `CREATE INDEX "Base_Ix" ON "Base" ("ID"), DROP INDEX "Other"`}},
		{name: "table comment", obj: repair.Object{Kind: "comment", TargetName: "Base", Table: "Base", Comment: &source.CommentInfo{TableName: "Base"}},
			good: `COMMENT ON TABLE "Mixed"."Base" IS q'[updated ; comment\]'`,
			bad:  []string{`COMMENT ON COLUMN "Mixed"."Base"."ID" IS 'other'`, `COMMENT ON TABLE "Base" IS 'a' || 'b'`}},
		{name: "column comment", obj: repair.Object{Kind: "comment", TargetName: "Base.ID", Table: "Base", Comment: &source.CommentInfo{TableName: "Base", ColumnName: "ID"}},
			good: `COMMENT ON COLUMN "Base"."ID" IS NULL`,
			bad:  []string{`COMMENT ON COLUMN "Base"."Name" IS 'other'`, `COMMENT ON COLUMN "Other"."Base"."ID" IS 'other'`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.obj.Schema, tc.obj.Status = "Mixed", "failed"
			require.NoError(t, ValidateXuguManualRepair(tc.obj, []repair.Unit{{SQL: tc.good, Status: "pending"}}))
			for _, sql := range tc.bad {
				require.Error(t, ValidateXuguManualRepair(tc.obj, []repair.Unit{{SQL: sql, Status: "failed", Selected: true}}), sql)
			}
		})
	}
}

func TestXuguManualRepairImmutableHistoryAndStatus(t *testing.T) {
	const dropSQL = `DROP TABLE IF EXISTS "Mixed"."Base" RESTRICT`
	drop := repair.Unit{ID: "drop", SQL: dropSQL, OriginalSQL: dropSQL, Status: "succeeded", Destructive: true}
	create := repair.Unit{ID: "create", SQL: `CREATE TABLE "Base" ("ID" INT)`, Status: "pending", Selected: true}
	obj := repair.Object{Kind: "table", Schema: "Mixed", TargetName: "Base", Status: "failed", Units: []repair.Unit{drop, create}}
	require.NoError(t, ValidateXuguManualRepair(obj, []repair.Unit{drop, create}))
	drop.Selected = true
	require.Error(t, ValidateXuguManualRepair(obj, []repair.Unit{drop, create}))
	drop.Selected = false
	drop.SQL = `DROP TABLE IF EXISTS "Mixed"."Other" RESTRICT`
	drop.OriginalSQL = drop.SQL
	require.Error(t, ValidateXuguManualRepair(obj, []repair.Unit{drop, create}))
	require.Error(t, ValidateXuguManualRepair(obj, []repair.Unit{create, create}))
	for _, status := range []string{"succeeded", "running", "queued", "unknown", "unverified", "needs_verification"} {
		unit := create
		unit.Status = status
		require.Error(t, ValidateXuguManualRepair(obj, []repair.Unit{unit}), status)
		invalid := obj
		invalid.Status = status
		require.Error(t, ValidateXuguManualRepair(invalid, []repair.Unit{create}), status)
	}
	obj.PartitionPlan = &partition.Plan{}
	require.Error(t, ValidateXuguManualRepair(obj, []repair.Unit{create}))
}

func TestXuguManualRepairExecutesViewVerbatim(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		if expected != actual {
			return fmt.Errorf("got %q, want %q", actual, expected)
		}
		return nil
	})))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Mixed"}
	obj := repair.Object{Kind: "view", Schema: "Mixed", TargetName: "View", Status: "draft", ManualSQL: true}
	unit := repair.Unit{ID: "view", SQL: xuguRepairUnionView, Status: "pending", Selected: true}
	mock.ExpectExec(`SET CURRENT SCHEMA "Mixed"`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(xuguRepairUnionView).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectClose()
	var statuses []string
	result, err := ExecuteRepair(t.Context(), w, obj, []repair.Unit{unit}, func(units []repair.Unit) error {
		statuses = append(statuses, units[0].Status)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"running", "succeeded"}, statuses)
	require.Equal(t, xuguRepairUnionView, result[0].SQL)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguManualRepairMatchesCaseOnBoundSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sensitive bool
		queryErr  error
		want      string
	}{
		{name: "case insensitive"},
		{name: "case sensitive", sensitive: true, want: "虚谷目标区分标识符大小写"},
		{name: "setting unavailable", queryErr: errors.New("SHOW unavailable"), want: "无法确认虚谷目标的标识符大小写设置"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			w := &XuguWriter{db: db, schema: "admin"}
			obj := repair.Object{Kind: "view", Schema: "admin", TargetName: "view_frame_user_secondou", Status: "draft", ManualSQL: true}
			unit := repair.Unit{ID: "view", SQL: `CREATE OR REPLACE VIEW admin.view_frame_user_secondou AS SELECT 1 FROM DUAL`, Status: "pending", Selected: true}
			require.NoError(t, ValidateXuguManualRepair(obj, []repair.Unit{unit}))
			mock.ExpectExec(`SET CURRENT SCHEMA "admin"`).WillReturnResult(sqlmock.NewResult(0, 0))
			show := mock.ExpectQuery("SHOW cata_case_sensitive")
			if tc.queryErr != nil {
				show.WillReturnError(tc.queryErr)
			} else {
				show.WillReturnRows(sqlmock.NewRows([]string{"case_sensitive"}).AddRow(tc.sensitive))
			}
			if tc.want == "" {
				mock.ExpectExec(unit.SQL).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			mock.ExpectClose()
			units, err := ExecuteRepair(t.Context(), w, obj, []repair.Unit{unit}, nil)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.ErrorContains(t, err, "双引号")
				require.Equal(t, "pending", units[0].Status)
			} else {
				require.NoError(t, err)
				require.Equal(t, "succeeded", units[0].Status)
			}
			require.Equal(t, unit.SQL, units[0].SQL)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestXuguManualRepairChecksEveryQualifiedSchema(t *testing.T) {
	index := repair.Object{Kind: "index", Schema: "admin", TargetName: "idx", Table: "Base", Status: "draft"}
	fk := repair.Object{Kind: "foreign_key", Schema: "admin", TargetName: "FkBase", Table: "Base", Status: "draft",
		ForeignKey: &source.FKInfo{TableName: "Base", ConstraintName: "FkBase", RefTable: "Parent"}}
	for _, tc := range []struct {
		object repair.Object
		sql    string
	}{
		{index, `CREATE INDEX "admin"."idx" ON admin."Base" ("ID")`},
		{fk, `ALTER TABLE "admin"."Base" ADD CONSTRAINT "FkBase" FOREIGN KEY ("ParentId") REFERENCES admin."Parent" ("ID")`},
	} {
		unit := repair.Unit{SQL: tc.sql, Status: "pending", Selected: true}
		fold, err := validateXuguManualRepair(tc.object, []repair.Unit{unit})
		require.NoError(t, err)
		require.True(t, fold)
		unit.SQL = strings.Replace(tc.sql, `admin."`, `other."`, 1)
		require.ErrorContains(t, ValidateXuguManualRepair(tc.object, []repair.Unit{unit}), `原 Schema "admin"`)
	}
	view := repair.Object{Kind: "view", Schema: "admin", TargetName: "view", Status: "draft"}
	units := []repair.Unit{{SQL: `CREATE TABLE "admin"."view" ("ID" INT)`, Status: "pending", Selected: true}}
	require.ErrorContains(t, ValidateXuguManualRepair(view, units), "当前修复对象是视图")
}

func TestXuguManualRepairRejectsExistingTableAndWrongBinding(t *testing.T) {
	obj := repair.Object{Kind: "table", Schema: "Mixed", TargetName: "Base", Status: "draft", ManualSQL: true}
	unit := repair.Unit{ID: "table", SQL: `CREATE TABLE "Base" ("ID" INT)`, Status: "pending", Selected: true}
	for _, tc := range []struct {
		schema string
		count  int
		want   string
	}{
		{schema: "Other", want: "Schema 与原修复对象不一致"},
		{schema: "Mixed", count: 1, want: "已存在"},
		{schema: "Mixed", count: 0},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.schema, tc.count), func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			w := &XuguWriter{db: db, schema: tc.schema}
			if tc.schema == "Mixed" {
				mock.ExpectExec(`SET CURRENT SCHEMA "Mixed"`).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(xuguTableExists).WithArgs("Mixed", "Base").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(tc.count))
				if tc.count == 0 {
					mock.ExpectExec(unit.SQL).WillReturnResult(sqlmock.NewResult(0, 0))
				}
				mock.ExpectClose()
			}
			units, err := ExecuteRepair(t.Context(), w, obj, []repair.Unit{unit}, nil)
			if tc.want == "" {
				require.NoError(t, err)
				require.Equal(t, "succeeded", units[0].Status)
			} else {
				require.ErrorContains(t, err, tc.want)
				require.Equal(t, "pending", units[0].Status)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestXuguManualRepairDistinguishesFailureFromUncertainExecution(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status string
	}{
		{err: errors.New("虚谷视图引用列不存在"), status: "failed"},
		{err: driver.ErrBadConn, status: "unknown"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			w := &XuguWriter{db: db, schema: "Mixed"}
			obj := repair.Object{Kind: "view", Schema: "Mixed", TargetName: "View", Status: "draft", ManualSQL: true}
			unit := repair.Unit{ID: "view", SQL: strings.TrimSpace(xuguRepairUnionView), Status: "pending", Selected: true}
			mock.ExpectExec(`SET CURRENT SCHEMA "Mixed"`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(unit.SQL).WillReturnError(tc.err)
			mock.ExpectClose()
			units, err := ExecuteRepair(t.Context(), w, obj, []repair.Unit{unit}, nil)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.status, units[0].Status)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
