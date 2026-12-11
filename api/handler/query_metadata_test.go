package handler

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"dbgold/store"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestQueryMetadataProducts(t *testing.T) {
	products := strings.Fields("mysql postgres gaussdb highgo seabox vastbase gbase kingbase sqlserver oracle dameng oscar xugu")
	for _, product := range products {
		t.Run(product, func(t *testing.T) {
			conn := &store.Connection{DBType: product, Database: "db1", Host: "localhost", Port: 1, Username: "tester"}
			c, ok := queryEngineCapabilities(product)
			if !ok || !slices.Contains(c.ObjectTypes, "constraint") || !slices.Contains(c.ObjectTypes, "trigger") {
				t.Fatal(c)
			}
			selected, err := queryCatalogConnection(conn, "db2")
			if c.CatalogMode == "fixed" {
				if err == nil {
					t.Fatal("fixed catalog changed")
				}
			} else if err != nil || selected.Database != "db2" || conn.Database != "db1" {
				t.Fatal(selected, err)
			}
			if product != "oscar" {
				db, e := openQueryDB(conn)
				if e != nil {
					t.Fatal(e)
				}
				db.Close()
			}
			q, args := bindMetadata(product, "SELECT :namespace,:name,:namespace", metadataParams{namespace: "Mixed'Schema", name: "T"})
			if len(args) != 3 || args[0] != "Mixed'Schema" || args[2] != args[0] || strings.Contains(q, "Mixed") {
				t.Fatalf("%s %v", q, args)
			}
			switch product {
			case "oracle":
				if q != "SELECT :1,:2,:3" {
					t.Fatal(q)
				}
			case "sqlserver":
				if q != "SELECT @p1,@p2,@p3" {
					t.Fatal(q)
				}
			}
		})
	}
	if _, ok := queryEngineCapabilities("unregistered"); ok {
		t.Fatal("unregistered driver accepted")
	}
	for _, item := range []struct{ product, catalog string }{{"oscar", "bad/name"}, {"oscar", "db?arg"}, {"xugu", "db;option=1"}, {"mysql", "db\n"}} {
		if _, err := queryCatalogConnection(&store.Connection{DBType: item.product}, item.catalog); err == nil {
			t.Fatalf("invalid catalog accepted for %s", item.product)
		}
	}
}

func TestQueryMetadataSearchAndObjectIdentity(t *testing.T) {
	db, m, e := sqlmock.New()
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	r := metadataReader{db: db, product: "mysql"}
	m.ExpectQuery("SELECT TABLE_NAME,CASE TABLE_TYPE").WithArgs("mixed", "mixed", "mixed", "mixed", "mixed").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "parent", "sig"}).AddRow("a", "table", "", "").AddRow("b", "view", "", "").AddRow("same", "index", "a", ""))
	m.ExpectQuery("SELECT m_table,m_column FROM").WithArgs("mixed", "%!_!%%").WillReturnRows(sqlmock.NewRows([]string{"name", "column"}).AddRow("b", "field_%"))
	objects, e := r.objects(context.Background(), metadataParams{namespace: "mixed"}, "_%")
	if e != nil || len(objects) != 1 || objects[0].Name != "b" || !slices.Equal(objects[0].MatchedColumns, []string{"field_%"}) {
		t.Fatal(objects, e)
	}
	m.ExpectQuery("SELECT index_type,non_unique").WithArgs("mixed", "a", "same").WillReturnRows(sqlmock.NewRows([]string{"type", "nu", "ord", "col", "dir", "prefix"}).AddRow("BTREE", 0, 1, "mixed", "A", nil))
	result, e := r.definition(context.Background(), metadataParams{namespace: "mixed", name: "same", parent: "a", kind: "index"})
	if e != nil || result.Format != "catalog" || !strings.Contains(result.Definition, "BTREE") {
		t.Fatal(result, e)
	}
	// An identifier containing a named bind marker is still literal in SHOW CREATE.
	m.ExpectQuery("SHOW CREATE TABLE").WithArgs().WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("a:name", "CREATE TABLE ..."))
	result, e = r.definition(context.Background(), metadataParams{namespace: "mixed", name: "a:name", kind: "table"})
	if e != nil || result.Format != "source" || result.Definition != "CREATE TABLE ..." {
		t.Fatal(result, e)
	}
	if e = m.ExpectationsWereMet(); e != nil {
		t.Fatal(e)
	}
}

func TestQueryMetadataNamespaceOnPinnedConnection(t *testing.T) {
	for _, tc := range []struct{ product, command string }{{"oracle", `ALTER SESSION SET CURRENT_SCHEMA = "a""b"`}, {"dameng", `SET SCHEMA "a""b"`}, {"xugu", `SET CURRENT SCHEMA "a""b"`}, {"mysql", "USE `a\"b`"}, {"postgres", "SELECT set_config('search_path', $1, false)"}, {"sqlserver", ""}} {
		t.Run(tc.product, func(t *testing.T) {
			db, m, e := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if e != nil {
				t.Fatal(e)
			}
			defer db.Close()
			cn, e := db.Conn(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			defer cn.Close()
			if tc.command != "" {
				call := m.ExpectExec(tc.command)
				if tc.product == "postgres" {
					call.WithArgs(`"a""b"`)
				}
				call.WillReturnResult(sqlmock.NewResult(0, 0))
			}
			if e = setQueryNamespace(context.Background(), cn, tc.product, `a"b`); e != nil {
				t.Fatal(e)
			}
			if e = m.ExpectationsWereMet(); e != nil {
				t.Fatal(e)
			}
		})
	}
}

// These two DSNs must point to dedicated fixture instances on which the account
// may create a schema. Each run owns its schema and removes it on completion.
func TestQueryMetadataIntegration(t *testing.T) {
	for _, tc := range []struct{ product, key string }{{"postgres", "DBGOLD_QUERY_METADATA_PG_DSN"}, {"mysql", "DBGOLD_QUERY_METADATA_MYSQL_DSN"}} {
		t.Run(tc.product, func(t *testing.T) {
			dsn := os.Getenv(tc.key)
			if dsn == "" {
				t.Skip("dedicated query metadata fixture DSN is not set")
			}
			db, err := sql.Open(tc.product, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ns := fmt.Sprintf("qmeta_%d", time.Now().UnixNano())
			exec := func(s string) {
				t.Helper()
				if _, e := db.ExecContext(ctx, s); e != nil {
					t.Fatal(s, e)
				}
			}
			exec("CREATE SCHEMA " + ns)
			drop := "DROP SCHEMA " + ns
			if tc.product == "postgres" {
				drop += " CASCADE"
			}
			defer func() {
				if _, e := db.Exec(drop); e != nil {
					t.Error(e)
				}
			}()
			tab := ns + ".console_check"
			exec("CREATE TABLE " + tab + " (id INTEGER PRIMARY KEY, needle_field INTEGER DEFAULT 1)")
			exec("CREATE INDEX idx_qmeta ON " + tab + " (needle_field)")
			if tc.product == "mysql" {
				var version string
				if e := db.QueryRow("SELECT VERSION()").Scan(&version); e != nil {
					t.Fatal(e)
				}
				if strings.HasPrefix(version, "8.") {
					exec("ALTER TABLE " + tab + " ADD CONSTRAINT positive_val CHECK (needle_field>0)")
				}
			}
			exec("CREATE VIEW " + ns + ".v_check AS SELECT needle_field FROM " + tab)
			if tc.product == "postgres" {
				exec("CREATE MATERIALIZED VIEW " + ns + ".mv_check AS SELECT needle_field FROM " + tab)
				exec("CREATE SEQUENCE " + ns + ".seq_check")
				exec("CREATE FUNCTION " + ns + ".f_check(i integer) RETURNS integer LANGUAGE SQL AS 'SELECT $1'")
				exec("CREATE FUNCTION " + ns + ".f_check(i text) RETURNS text LANGUAGE SQL AS 'SELECT $1'")
				exec("CREATE PROCEDURE " + ns + ".p_check() LANGUAGE SQL AS 'SELECT 1'")
				exec("CREATE FUNCTION " + ns + ".tr_func() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'")
				exec("CREATE TRIGGER tr_check BEFORE INSERT ON " + tab + " FOR EACH ROW EXECUTE FUNCTION " + ns + ".tr_func()")
			} else {
				exec("CREATE PROCEDURE " + ns + ".p_check() SELECT 1")
				exec("CREATE FUNCTION " + ns + ".f_check() RETURNS INT DETERMINISTIC RETURN 1")
				exec("CREATE TRIGGER " + ns + ".tr_check BEFORE INSERT ON " + tab + " FOR EACH ROW SET NEW.needle_field=1")
			}
			r := metadataReader{product: tc.product, db: db}
			p := metadataParams{namespace: ns}
			list, err := r.objects(ctx, p, "")
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]int{}
			for _, obj := range list {
				found[obj.Type]++
				q := p
				q.name, q.kind, q.parent, q.signature = obj.Name, obj.Type, obj.Parent, obj.Signature
				d, e := r.definition(ctx, q)
				if obj.Name == "positive_val" && !strings.Contains(d.Definition, "needle_field") {
					t.Errorf("missing check expression: %s", d.Definition)
				}
				if e != nil || strings.TrimSpace(d.Definition) == "" {
					t.Errorf("definition %s %s: %s %v", obj.Type, obj.Name, d.Definition, e)
				}
			}
			for _, k := range []string{"table", "view", "function", "procedure", "trigger", "constraint", "index"} {
				if found[k] == 0 {
					t.Error("missing", k, list)
				}
			}
			if tc.product == "postgres" && (found["sequence"] != 1 || found["materialized_view"] != 1 || found["function"] != 3) {
				t.Fatal(found)
			}
			list, err = r.objects(ctx, p, "needle_f")
			if err != nil || len(list) < 2 {
				t.Fatal(list, err)
			}
			for _, o := range list {
				if !slices.Equal(o.MatchedColumns, []string{"needle_field"}) {
					t.Fatal(o)
				}
			}
			spec, e := r.catalog(ctx, p)
			if e != nil {
				t.Fatal(e)
			}
			p.name = "console_check"
			cols, err := r.columns(ctx, spec, p)
			if err != nil || len(cols) != 2 || !cols[0].PrimaryKey || cols[0].Nullable || !cols[1].Nullable {
				t.Fatal(cols, err)
			}
		})
	}
}

type oscarMetadataFixture struct {
	t                           *testing.T
	args                        []string
	pages                       [][][]any
	closedCursor, closedSession bool
}

func (f *oscarMetadataFixture) ListSchemas(context.Context, uint64) ([]string, error) {
	return []string{"APP"}, nil
}
func (f *oscarMetadataFixture) OpenBoundCursor(_ context.Context, session uint64, query string, args ...string) (uint64, error) {
	f.t.Helper()
	if session != 7 || !strings.Contains(query, "FROM V_SYS_TABLES") || strings.Count(query, "?") != len(args) {
		f.t.Fatal("unexpected Oscar object catalog request", query)
	}
	f.args = args
	return 11, nil
}
func (f *oscarMetadataFixture) FetchMigrationCursor(_ context.Context, cursor uint64, maxRows, maxBytes int) ([][]any, bool, error) {
	f.t.Helper()
	if cursor != 11 || maxRows < 1 || maxBytes < 1 || len(f.pages) == 0 {
		f.t.Fatal("unexpected Oscar catalog fetch")
	}
	rows := f.pages[0]
	f.pages = f.pages[1:]
	return rows, len(f.pages) == 0, nil
}
func (f *oscarMetadataFixture) CloseCursor(_ context.Context, id uint64) error {
	f.closedCursor = id == 11
	return nil
}
func (f *oscarMetadataFixture) CloseSession(_ context.Context, id uint64) error {
	f.closedSession = id == 7
	return nil
}

func TestQueryMetadataOscarUsesBoundCursorAndClosesIt(t *testing.T) {
	f := &oscarMetadataFixture{t: t, pages: [][][]any{{{"TABLE1", "table", nil, nil}}, {{[]byte("INDEX1"), []byte("index"), "TABLE1", nil}}}}
	r := metadataReader{product: "oscar", bridge: f, session: 7}
	list, err := r.objects(context.Background(), metadataParams{namespace: "App's"}, "")
	if err != nil || len(list) != 2 || list[0].Parent != "TABLE1" || !f.closedCursor || len(f.args) == 0 {
		t.Fatal(list, err)
	}
	for _, arg := range f.args {
		if arg != "App's" {
			t.Fatal("catalog binding changed")
		}
	}
	r.close()
	if !f.closedSession {
		t.Fatal("session not released")
	}
}

func TestQueryMetadataObjectCatalogMatrix(t *testing.T) {
	for _, product := range strings.Fields("mysql postgres gaussdb highgo seabox vastbase gbase kingbase sqlserver oracle dameng oscar xugu") {
		t.Run(product, func(t *testing.T) {
			db, mock, e := sqlmock.New()
			if e != nil {
				t.Fatal(e)
			}
			defer db.Close()
			cap, _ := queryEngineCapabilities(product)
			if cap.Dialect == "postgres" {
				mock.ExpectQuery("SELECT attname FROM pg_attribute").WillReturnRows(sqlmock.NewRows([]string{"attname"}).AddRow("prokind"))
			}
			r := metadataReader{product: product, db: db}
			spec, e := r.catalog(context.Background(), metadataParams{})
			if e != nil {
				t.Fatal(e)
			}
			selected := metadataParams{namespace: "Mixed", name: "child", kind: "table", parent: "parent", signature: "foo"}
			for _, statement := range []string{spec.objects, spec.columns} {
				q, bindings := bindMetadata(product, statement, selected)
				if strings.Contains(q, ":namespace") || len(bindings) == 0 || strings.Contains(q, "Mixed") {
					t.Fatal("missing catalog bind in", q)
				}
				for _, arg := range bindings {
					if arg != "Mixed" {
						t.Fatal("wrong object namespace bind")
					}
				}
			}
			if e = mock.ExpectationsWereMet(); e != nil {
				t.Fatal(e)
			}
		})
	}
}

// Exercise the definition dispatch for every advertised object kind. This
// checks the actual read path and column contract even without a vendor
// server. Dedicated integration tests separately verify catalog SQL semantics.
func TestQueryMetadataDefinitionsAcrossDialects(t *testing.T) {
	catalogWidths := map[string]map[string]int{
		"mysql":    {"index": 6, "constraint": 5},
		"postgres": {"table": 5, "sequence": 6},
		"oracle":   {"constraint": 8}, "dameng": {"constraint": 8},
		"sqlserver": {"table": 8, "index": 7, "constraint": 6, "sequence": 6},
		"oscar":     {"index": 6, "constraint": 5},
		"xugu":      {"table": 6, "index": 3, "constraint": 5, "sequence": 5},
	}
	for product, widths := range catalogWidths {
		caps, _ := queryEngineCapabilities(product)
		for _, kind := range caps.ObjectTypes {
			t.Run(product+"/"+kind, func(t *testing.T) {
				db, m, e := sqlmock.New()
				if e != nil {
					t.Fatal(e)
				}
				defer db.Close()
				r := metadataReader{db: db, product: product}
				wantFormat := "source"
				width := widths[kind]
				if width > 0 {
					wantFormat = "catalog"
				} else {
					width = 1
					if product == "mysql" {
						width = 3
					} // SHOW CREATE includes the object name and source text.
				}
				if product == "xugu" && (kind == "table" || kind == "index") {
					m.ExpectQuery("DBMS_METADATA.GET_DDL").WithArgs(kind, "Obj", "S").WillReturnError(fmt.Errorf("this fixture has the older catalog"))
				}
				headings := make([]string, width)
				values := make([]driver.Value, width)
				for i := range headings {
					headings[i] = fmt.Sprintf("c%d", i)
					values[i] = "catalog value"
				}
				m.ExpectQuery("SELECT|SHOW CREATE").WillReturnRows(sqlmock.NewRows(headings).AddRow(values...))
				out, e := r.definition(context.Background(), metadataParams{namespace: "S", name: "Obj", kind: kind, parent: "Parent", signature: "integer"})
				if e != nil || out.Format != wantFormat || !strings.Contains(out.Definition, "catalog value") {
					t.Fatal(out, e)
				}
				if e = m.ExpectationsWereMet(); e != nil {
					t.Fatal(e)
				}
			})
		}
	}
}

func TestQueryMetadataXuGuCompositeKeyUsesWholeIdentifiers(t *testing.T) {
	db, m, e := sqlmock.New()
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	r := metadataReader{db: db, product: "xugu"}
	p := metadataParams{namespace: "S", name: "T"}
	spec, e := r.catalog(context.Background(), p)
	if e != nil {
		t.Fatal(e)
	}
	m.ExpectQuery("SELECT m_column,m_dtype").WithArgs("S", "S", "T").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "nullable", "primary"}).
		AddRow(`prefix"x`, "INTEGER", false, 0).AddRow("x", "INTEGER", true, 0).AddRow("with,comma", "INTEGER", false, 0))
	m.ExpectQuery("SELECT k.DEFINE").WithArgs("S", "T").WillReturnRows(sqlmock.NewRows([]string{"DEFINE"}).AddRow(`"prefix""x","with,comma"`))
	cols, e := r.columns(context.Background(), spec, p)
	if e != nil || len(cols) != 3 || !cols[0].PrimaryKey || cols[1].PrimaryKey || !cols[2].PrimaryKey {
		t.Fatal(cols, e)
	}
	if e = m.ExpectationsWereMet(); e != nil {
		t.Fatal(e)
	}
}
