package target

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func newXuguRebuildMock(t *testing.T) (*XuguWriter, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		db.Close()
	})
	return &XuguWriter{db: db, schema: "Mixed"}, mock
}

func TestXuguRebuildCatalogPreservesPhysicalScope(t *testing.T) {
	w, mock := newXuguRebuildMock(t)
	mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(false))
	mock.ExpectQuery(xuguRebuildObjectsSQL).WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"db", "schemaID", "id", "type", "schema", "name"}).
			AddRow(3, 10, 25, 5, "Mixed", "Parent").
			AddRow(3, 10, 26, 5, "Mixed", "Child").
			AddRow(3, 10, 27, 9, "Mixed", "View"))
	pairColumns := []string{"db", "sid", "id", "type", "schema", "name", "db", "sid", "id", "type", "schema", "name"}
	fkColumns := append(append([]string(nil), pairColumns...), "name", "definition")
	mock.ExpectQuery(xuguRebuildForeignKeysSQL).WithArgs("Mixed", "Mixed").
		WillReturnRows(sqlmock.NewRows(fkColumns).
			AddRow(3, 10, 26, 5, "Mixed", "Child", 3, 10, 25, 5, "Mixed", "Parent", "fkLocal", `("Id","X")("Key","Y")`).
			AddRow(3, 11, 29, 5, "Other", "External", 3, 10, 25, 5, "Mixed", "Parent", "fkIn", `("Id")("Key")`).
			AddRow(3, 10, 26, 5, "Mixed", "Child", 3, 11, 28, 5, "Other", "External", "fkOut", `("X")("Z")`))
	mock.ExpectQuery(xuguRebuildDependenciesSQL).WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows(pairColumns).
			AddRow(3, 10, 25, 5, "Mixed", "Parent", 3, 10, 26, 5, "Mixed", "Child").
			AddRow(3, 10, 25, 5, "Mixed", "Parent", 3, 10, 27, 9, "Mixed", "View").
			AddRow(3, 10, 27, 9, "Mixed", "View", 3, 11, 57, 7, "Other", "Routine"))
	catalog, err := w.InspectXuguRebuild(t.Context())
	require.NoError(t, err)
	require.True(t, catalog.Complete)
	require.True(t, catalog.FoldNames)
	require.Equal(t, "Mixed", catalog.Schema)
	require.Len(t, catalog.Objects, 3)
	require.Len(t, catalog.Dependencies, 5)
	require.Equal(t, []string{"Id", "X"}, catalog.Dependencies[0].Columns)
	require.Equal(t, []string{"Key", "Y"}, catalog.Dependencies[0].RefColumns)
	require.Equal(t, "Other", catalog.Dependencies[1].Dependent.Schema)
	require.Equal(t, "Other", catalog.Dependencies[2].Referenced.Schema)
	require.Equal(t, "view", catalog.Dependencies[3].Dependent.Kind)
	require.Equal(t, "routine", catalog.Dependencies[4].Dependent.Kind)
}

func TestXuguRebuildCatalogFallsBackToDiagnostics(t *testing.T) {
	w, mock := newXuguRebuildMock(t)
	mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(true))
	mock.ExpectQuery(xuguRebuildObjectsSQL).WithArgs("Mixed").WillReturnError(errors.New("no DBA catalog permission"))
	allCatalog := func(query string) string { return strings.ReplaceAll(query, "DBA_", "ALL_") }
	mock.ExpectQuery(allCatalog(xuguRebuildObjectsSQL)).WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	mock.ExpectQuery(allCatalog(xuguRebuildForeignKeysSQL)).WithArgs("Mixed", "Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"db", "sid", "id", "type", "schema", "name",
			"db", "sid", "id", "type", "schema", "name", "constraint", "definition"}).
			AddRow(3, 10, 26, 5, "Mixed", "Child", 3, 0, 44, 5, nil, nil, "fkHidden", `("X")("Z")`))
	mock.ExpectQuery(allCatalog(xuguRebuildDependenciesSQL)).WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	catalog, err := w.InspectXuguRebuild(t.Context())
	require.NoError(t, err)
	require.False(t, catalog.Complete)
	require.False(t, catalog.FoldNames)
	require.Len(t, catalog.Dependencies, 1)
	require.Equal(t, "Child", catalog.Dependencies[0].Dependent.Name)
	require.EqualValues(t, 44, catalog.Dependencies[0].Referenced.ID)
	require.Empty(t, catalog.Dependencies[0].Referenced.Name)
}

var xuguViewFixture = XuguRebuildObject{Schema: "Mixed", Name: "View", Kind: "view", DBID: 3, SchemaID: 10, ID: 27}

const xuguRebuildFixtureDDL = `CREATE VIEW "Mixed"."View" AS SELECT id FROM "Mixed"."Parent"`

func expectXuguRebuildView(mock sqlmock.Sqlmock, id int64, definition string, owner, principal, grants int, comment any) {
	expectXuguRebuildViewHeader(mock, id, definition, owner, principal, true, 0, comment)
	if owner == principal {
		expectXuguRebuildViewDetails(mock, id, grants)
	}
}

func expectXuguRebuildViewHeader(mock sqlmock.Sqlmock, id int64, definition string, owner, principal int, valid, option, comment any) {
	mock.ExpectQuery(xuguRebuildViewDefinitionSQL).WithArgs("Mixed", "View").
		WillReturnRows(sqlmock.NewRows([]string{"db", "sid", "id", "schema", "name", "owner", "principal", "valid", "option", "comments", "define", "bytes"}).
			AddRow(3, 10, id, "Mixed", "View", owner, principal, valid, option, comment, definition, len(definition)))
}

func expectXuguRebuildViewDetails(mock sqlmock.Sqlmock, id int64, grants int) {
	first, last := xuguRebuildColumnACLRange(id)
	mock.ExpectQuery(xuguRebuildViewACLSQL).WithArgs(id, first, last).
		WillReturnRows(sqlmock.NewRows([]string{"grants"}).AddRow(grants))
	if grants != 0 {
		return
	}
	mock.ExpectQuery(xuguRebuildViewColumnCommentsSQL).WithArgs(id).
		WillReturnRows(sqlmock.NewRows([]string{"column", "comments"}).AddRow("ID", nil))
}

func TestXuguRebuildViewCreationBindsSingleStatement(t *testing.T) {
	base := XuguRebuildView{Object: xuguViewFixture}
	statement, err := base.RebuildStatement(dialect.Statement{SQL: `CREATE OR REPLACE VIEW "Mixed"."View" ("Q") AS SELECT q'[A; B]' FROM "Mixed"."Parent";`})
	require.NoError(t, err)
	require.Equal(t, `CREATE VIEW "Mixed"."View" ("Q") AS SELECT q'[A; B]' FROM "Mixed"."Parent"`, statement.SQL)
	for _, definition := range []string{
		`CREATE OR REPLACE VIEW "Other"."View" AS SELECT 1 FROM DUAL`,
		`CREATE OR REPLACE VIEW "Mixed"."View" AS SELECT 1 FROM DUAL; DROP TABLE keep`,
		`CREATE OR REPLACE VIEW "Mixed"."View" AS SELECT 'a\b' FROM DUAL`,
		`CREATE OR REPLACE VIEW "Mixed"."View" AS DELETE FROM keep`,
		"SELECT 1 FROM DUAL",
	} {
		_, err := base.RebuildStatement(dialect.Statement{SQL: definition})
		require.Error(t, err, definition)
	}
	base.FoldNames = true
	statement, err = base.RebuildStatement(dialect.Statement{SQL: `CREATE VIEW "mixed"."view" AS SELECT 1 FROM DUAL`})
	require.NoError(t, err)
	require.Equal(t, `CREATE VIEW "Mixed"."View" AS SELECT 1 FROM DUAL`, statement.SQL)
}

func TestXuguRebuildViewSnapshotProtectsOwnerAndACL(t *testing.T) {
	t.Run("ACL", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildView(mock, 27, xuguRebuildFixtureDDL, 1, 1, 1, nil)
		_, err := w.SnapshotXuguRebuildView(t.Context(), xuguViewFixture)
		require.ErrorContains(t, err, "显式授权")
	})
	t.Run("owner", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildView(mock, 27, xuguRebuildFixtureDDL, 2, 1, 0, nil)
		expectXuguRebuildLogin(mock, 1, 1, "Ordinary", 1)
		_, err := w.SnapshotXuguRebuildView(t.Context(), xuguViewFixture)
		require.ErrorContains(t, err, "属主")
	})
	t.Run("preserved comments", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildView(mock, 27, xuguRebuildFixtureDDL, 1, 1, 0, "O'Reilly")
		mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(false))
		mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"current"}).AddRow("Mixed"))
		snapshot, err := w.SnapshotXuguRebuildView(t.Context(), xuguViewFixture)
		require.NoError(t, err)
		require.True(t, snapshot.FoldNames)
		ddl, err := snapshot.RestoreStatements()
		require.NoError(t, err)
		require.Equal(t, []dialect.Statement{{SQL: xuguRebuildFixtureDDL},
			{SQL: `COMMENT ON VIEW "Mixed"."View" IS 'O''Reilly'`}}, ddl)
	})
}

func expectXuguRebuildLogin(mock sqlmock.Sqlmock, sessions, loginID int, loginName string, currentID int) {
	mock.ExpectQuery(xuguRebuildLoginSQL).WithoutArgs().
		WillReturnRows(sqlmock.NewRows([]string{"sessions", "login_id", "login", "effective_user"}).
			AddRow(sessions, loginID, loginName, currentID))
}

func expectXuguRebuildSchemaOwner(mock sqlmock.Sqlmock, ownerID int, ownerName string, available bool) {
	mock.ExpectQuery(xuguRebuildSchemaOwnerSQL).WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"db", "schema_id", "schema", "owner_id", "owner", "available"}).
			AddRow(3, 10, "Mixed", ownerID, ownerName, available))
}

func expectXuguRebuildViewWithSchemaOwner(mock sqlmock.Sqlmock, id int64, comment any) {
	expectXuguRebuildViewHeader(mock, id, xuguRebuildFixtureDDL, 2, 1, true, 0, comment)
	expectXuguRebuildLogin(mock, 1, 1, "SYSDBA", 1)
	expectXuguRebuildSchemaOwner(mock, 2, "SchemaOwner", true)
	expectXuguRebuildViewDetails(mock, id, 0)
}

func expectXuguRebuildCreateAsSchemaOwner(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(xuguRebuildViewScopeSQL).WithArgs("Mixed").
		WillReturnRows(sqlmock.NewRows([]string{"db", "sid", "schema", "user"}).AddRow(3, 10, "Mixed", 1))
	expectXuguRebuildLogin(mock, 1, 1, "SYSDBA", 1)
	expectXuguRebuildSchemaOwner(mock, 2, "SchemaOwner", true)
	mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"current"}).AddRow("Mixed"))
	mock.ExpectExec(xuguRebuildFixtureDDL).WillReturnResult(sqlmock.NewResult(0, 0))
}

func TestXuguRebuildAllowsOriginalSchemaOwnerThroughSYSDBA(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildViewWithSchemaOwner(mock, 27, nil)
		mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(false))
		mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"current"}).AddRow("Mixed"))
		view, err := w.SnapshotXuguRebuildView(t.Context(), xuguViewFixture)
		require.NoError(t, err)
		require.EqualValues(t, 2, view.OwnerID)
		require.Equal(t, "SchemaOwner", view.OwnerName)
		require.EqualValues(t, 1, view.LoginID)
		require.Equal(t, "SYSDBA", view.LoginName)
	})
	view := XuguRebuildView{Object: xuguViewFixture, OwnerID: 2, OwnerName: "SchemaOwner", LoginID: 1, LoginName: "SYSDBA", CreateSQL: xuguRebuildFixtureDDL, Columns: []string{"ID"}}
	t.Run("restrict drop", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildViewWithSchemaOwner(mock, 27, nil)
		mock.ExpectExec(`DROP VIEW "Mixed"."View" RESTRICT`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		require.NoError(t, w.DropXuguRebuildView(t.Context(), view))
	})
	t.Run("create keeps owner", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		comment := "original metadata"
		withComment := view
		withComment.Comment = &comment
		expectXuguRebuildCreateAsSchemaOwner(mock)
		expectXuguRebuildViewWithSchemaOwner(mock, 33, nil)
		mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(33))
		mock.ExpectExec(`COMMENT ON VIEW "Mixed"."View" IS 'original metadata'`).WillReturnResult(sqlmock.NewResult(0, 0))
		expectXuguRebuildViewWithSchemaOwner(mock, 33, comment)
		require.NoError(t, w.CreateXuguRebuildView(t.Context(), withComment, dialect.Statement{SQL: xuguRebuildFixtureDDL}))
	})
	t.Run("mismatched created owner is not modified", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		comment := "original metadata"
		withComment := view
		withComment.Comment = &comment
		expectXuguRebuildCreateAsSchemaOwner(mock)
		expectXuguRebuildView(mock, 33, xuguRebuildFixtureDDL, 1, 1, 0, nil)
		require.ErrorContains(t, w.CreateXuguRebuildView(t.Context(), withComment, dialect.Statement{SQL: xuguRebuildFixtureDDL}), "属主")
	})
}

func TestXuguRebuildRejectsUnprovedSchemaOwnerBeforeDrop(t *testing.T) {
	for _, tc := range []struct {
		name             string
		login            string
		loginID, current int
		schemaOwner      int
		available        bool
	}{
		{name: "ordinary login", login: "OtherDBA", loginID: 1, current: 1},
		{name: "effective user is not authenticated login", login: "SYSDBA", loginID: 3, current: 1},
		{name: "view owner differs from schema", login: "SYSDBA", loginID: 1, current: 1, schemaOwner: 5, available: true},
		{name: "owner unavailable", login: "SYSDBA", loginID: 1, current: 1, schemaOwner: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, mock := newXuguRebuildMock(t)
			view := XuguRebuildView{Object: xuguViewFixture, OwnerID: 2, OwnerName: "SchemaOwner", LoginID: 1, LoginName: "SYSDBA", CreateSQL: xuguRebuildFixtureDDL, Columns: []string{"ID"}}
			expectXuguRebuildViewHeader(mock, 27, xuguRebuildFixtureDDL, 2, 1, true, 0, nil)
			expectXuguRebuildLogin(mock, 1, tc.loginID, tc.login, tc.current)
			if tc.schemaOwner != 0 {
				expectXuguRebuildSchemaOwner(mock, tc.schemaOwner, "SchemaOwner", tc.available)
			}
			require.ErrorContains(t, w.DropXuguRebuildView(t.Context(), view), "属主")
		})
	}
}

func TestXuguRebuildSchemaOwnerPathRetainsViewWithExplicitGrants(t *testing.T) {
	w, mock := newXuguRebuildMock(t)
	expectXuguRebuildViewHeader(mock, 27, xuguRebuildFixtureDDL, 2, 1, true, 0, nil)
	expectXuguRebuildLogin(mock, 1, 1, "SYSDBA", 1)
	expectXuguRebuildSchemaOwner(mock, 2, "SchemaOwner", true)
	expectXuguRebuildViewDetails(mock, 27, 1)
	_, err := w.SnapshotXuguRebuildView(t.Context(), xuguViewFixture)
	require.ErrorContains(t, err, "显式授权")
}

func TestXuguRebuildViewSnapshotRetainsInvalidAndNonDefaultOptions(t *testing.T) {
	for _, tc := range []struct {
		name, reason  string
		valid, option any
	}{
		{name: "invalid", valid: false, option: 0, reason: "有效状态为无效"},
		{name: "validity unknown", option: 0, reason: "有效状态为未知"},
		{name: "read only", valid: true, option: 1, reason: "目录选项为 1"},
		{name: "check option", valid: true, option: 2, reason: "目录选项为 2"},
		{name: "option unknown", valid: true, reason: "目录选项为 未知"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, mock := newXuguRebuildMock(t)
			expectXuguRebuildViewHeader(mock, 27, xuguRebuildFixtureDDL, 2, 1, tc.valid, tc.option, nil)
			_, err := w.SnapshotXuguRebuildView(t.Context(), xuguViewFixture)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

func TestXuguRebuildDiscardsConnectionWhenSchemaStateCannotBeVerified(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failReset bool
	}{
		{name: "change fails"},
		{name: "reset fails", failReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, mock := newXuguRebuildMock(t)
			conn, err := w.db.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"current"}).AddRow("Other"))
			fail := errors.New("schema state unavailable")
			change := mock.ExpectExec(`SET CURRENT SCHEMA "Mixed"`)
			if tc.failReset {
				change.WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec(`SET CURRENT SCHEMA "Other"`).WillReturnError(fail)
			} else {
				change.WillReturnError(fail)
			}
			mock.ExpectClose()
			performed := false
			_ = withXuguRebuildCurrentSchema(t.Context(), conn, "Mixed", func() error {
				performed = true
				return nil
			})
			require.Equal(t, tc.failReset, performed)
			require.Zero(t, w.db.Stats().OpenConnections)
		})
	}
}

func TestXuguRebuildViewReadbackAndNoOverwrite(t *testing.T) {
	view := XuguRebuildView{Object: xuguViewFixture, OwnerID: 1, CreateSQL: xuguRebuildFixtureDDL, Columns: []string{"ID"}}
	t.Run("drop readback", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildView(mock, 27, xuguRebuildFixtureDDL, 1, 1, 0, nil)
		mock.ExpectExec(`DROP VIEW "Mixed"."View" RESTRICT`).WillReturnResult(sqlmock.NewResult(0, 0))
		readErr := errors.New("catalog temporarily unavailable")
		mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").WillReturnError(readErr)
		err := w.DropXuguRebuildView(t.Context(), view)
		var dropErr *XuguRebuildDropError
		require.ErrorAs(t, err, &dropErr)
		require.True(t, dropErr.OutcomeUnknown)
		require.ErrorIs(t, err, readErr)
	})
	t.Run("drop rejects replaced identity", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildView(mock, 33, xuguRebuildFixtureDDL, 1, 1, 0, nil)
		require.ErrorContains(t, w.DropXuguRebuildView(t.Context(), view), "快照已过期")
	})
	t.Run("restore refuses different existing view", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		expectXuguRebuildView(mock, 33, `CREATE VIEW "Mixed"."View" AS SELECT 1 FROM DUAL`, 1, 1, 0, nil)
		require.ErrorContains(t, w.RestoreXuguRebuildView(t.Context(), view), "拒绝覆盖")
	})
	t.Run("source CREATE is not replacing", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		mock.ExpectQuery(xuguRebuildViewScopeSQL).WithArgs("Mixed").
			WillReturnRows(sqlmock.NewRows([]string{"db", "sid", "schema", "owner"}).AddRow(3, 10, "Mixed", 1))
		mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"current"}).AddRow("Other"))
		mock.ExpectExec(`SET CURRENT SCHEMA "Mixed"`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(xuguRebuildFixtureDDL).WillReturnResult(sqlmock.NewResult(0, 0))
		expectXuguRebuildView(mock, 33, xuguRebuildFixtureDDL, 1, 1, 0, nil)
		mock.ExpectExec(`SET CURRENT SCHEMA "Other"`).WillReturnResult(sqlmock.NewResult(0, 0))
		sourceDDL := dialect.Statement{SQL: strings.Replace(xuguRebuildFixtureDDL, "CREATE", "CREATE OR REPLACE", 1)}
		require.NoError(t, w.CreateXuguRebuildView(t.Context(), view, sourceDDL))
	})
	t.Run("comment does not follow a replaced identity", func(t *testing.T) {
		w, mock := newXuguRebuildMock(t)
		comment := "keep"
		view.Comment = &comment
		mock.ExpectQuery(xuguRebuildViewScopeSQL).WithArgs("Mixed").
			WillReturnRows(sqlmock.NewRows([]string{"db", "sid", "schema", "owner"}).AddRow(3, 10, "Mixed", 1))
		mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"current"}).AddRow("Mixed"))
		mock.ExpectExec(xuguRebuildFixtureDDL).WillReturnResult(sqlmock.NewResult(0, 0))
		expectXuguRebuildView(mock, 33, xuguRebuildFixtureDDL, 1, 1, 0, nil)
		mock.ExpectQuery(xuguRebuildViewPresenceSQL).WithArgs(3, 10, "Mixed", "View").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(34))
		require.ErrorContains(t, w.CreateXuguRebuildView(t.Context(), view, dialect.Statement{SQL: xuguRebuildFixtureDDL}), "新对象身份已变化")
	})
}

func TestXuguRebuildCatalogIntegration(t *testing.T) {
	dsn, schema := os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN"), os.Getenv("MYSQL_XUGU_TEST_SCHEMA")
	if dsn == "" || schema == "" {
		t.Skip("requires isolated MYSQL_XUGU_TEST_TARGET_DSN and MYSQL_XUGU_TEST_SCHEMA")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	db, err := sql.Open("xugu", dsn+";COMPATIBLE_MODE=NONE")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	w, err := NewXuguWriter(dsn, schema, ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	schema = w.EffectiveSchema()
	d := w.Dialect()
	prefix := "XuRebuild" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	base, child, view := prefix+"Base", prefix+"Child", prefix+"View"
	qBase, qChild, qView := d.QualifyTable(schema, base), d.QualifyTable(schema, child), d.QualifyTable(schema, view)
	exec := func(statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	cleanup := func(kind, name string) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := db.ExecContext(ctx, "DROP "+kind+" IF EXISTS "+name)
			require.NoError(t, err)
		})
	}
	exec("CREATE TABLE " + qBase + ` ("Id" INT PRIMARY KEY)`)
	cleanup("TABLE", qBase)
	exec("CREATE TABLE " + qChild + ` ("ChildId" INT, CONSTRAINT ` + d.QuoteIdent(prefix+"Fk") +
		` FOREIGN KEY ("ChildId") REFERENCES ` + qBase + ` ("Id"))`)
	cleanup("TABLE", qChild)
	exec("CREATE VIEW " + qView + ` ("OutId") AS SELECT "Id" FROM ` + qBase)
	cleanup("VIEW", qView)
	exec("COMMENT ON VIEW " + qView + " IS 'preserved view comment'")

	catalog, err := w.InspectXuguRebuild(ctx)
	require.NoError(t, err)
	require.True(t, catalog.Complete)
	var viewObject XuguRebuildObject
	for _, object := range catalog.Objects {
		if object.Name == view {
			viewObject = object
		}
	}
	require.Equal(t, "view", viewObject.Kind)
	var foreignKey, viewDependency *XuguRebuildDependency
	for i, dependency := range catalog.Dependencies {
		if dependency.Dependent.Name == child && dependency.Referenced.Name == base {
			foreignKey = &catalog.Dependencies[i]
		}
		if dependency.Dependent.Name == view && dependency.Referenced.Name == base {
			viewDependency = &catalog.Dependencies[i]
		}
	}
	require.NotNil(t, foreignKey, "%+v", catalog.Dependencies)
	require.Equal(t, []string{"ChildId"}, foreignKey.Columns)
	require.Equal(t, []string{"Id"}, foreignKey.RefColumns)
	require.NotNil(t, viewDependency)
	snapshot, err := w.SnapshotXuguRebuildView(ctx, viewObject)
	require.NoError(t, err)
	require.Equal(t, []string{"OutId"}, snapshot.Columns)
	require.NotNil(t, snapshot.Comment)
	require.Equal(t, "preserved view comment", *snapshot.Comment)
	require.NoError(t, w.DropXuguRebuildView(ctx, snapshot))
	require.NoError(t, w.RestoreXuguRebuildView(ctx, snapshot))
	require.NoError(t, w.RestoreXuguRebuildView(ctx, snapshot))
	require.NoError(t, w.VerifyXuguRebuildView(ctx, snapshot))
}
