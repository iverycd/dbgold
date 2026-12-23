package target

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// Exercise the generated SQL directly even if the test server provides its
// own UUID functions. Never hide native functions or change their privileges.
func TestUUIDFallbackSQLIntegration(t *testing.T) {
	testPGCompatibilityProducts(t, func(t *testing.T, ctx context.Context, db *sql.DB, product string) {
		if product != "postgres" && !isGaussFamilyProduct(product) {
			t.Skip("UUID fallback does not apply to " + product)
		}

		t.Run("matched_routines", func(t *testing.T) {
			schema := newBusinessIntegrationSchema(t, ctx, db)
			w := builtinIntegrationWriter(db, schema, product)
			names := CompatibilityRoutineNames{
				Functions:  []string{"get_uuid", "newid"},
				Procedures: []string{"createpvi", "copyprocessversion"},
			}
			report, err := EnsureCompatibilityFunctions(ctx, w, names)
			require.NoError(t, err)
			require.Empty(t, report.Extensions)
			require.Equal(t, 4, report.Created)
			for _, item := range report.Items {
				if item.Name != "get_uuid" {
					require.Contains(t, item.DDL, qualifiedFunction(schema, "get_uuid")+"()", item.Name)
				} else {
					t.Logf("get_uuid generator: %s", item.Generator)
				}
			}
			var id, other string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT "+qualifiedFunction(schema, "get_uuid")+"(), "+
				qualifiedFunction(schema, "newid")+"()").Scan(&id, &other))
			require.Regexp(t, uuidCanonical, id)
			require.Regexp(t, uuidCanonical, other)
			require.NotEqual(t, id, other)
			report, err = EnsureCompatibilityFunctions(ctx, w, names)
			require.NoError(t, err)
			require.Equal(t, 4, report.Reused)
		})

		t.Run("standalone_functions", func(t *testing.T) {
			// Separate schemas ensure neither function depends on the other.
			getSchema := newBusinessIntegrationSchema(t, ctx, db)
			newSchema := newBusinessIntegrationSchema(t, ctx, db)
			businessExec(t, ctx, db, uuidFallbackFunctionDDL(getSchema, "get_uuid", "pg_catalog"))
			businessExec(t, ctx, db, uuidFallbackFunctionDDL(newSchema, "newid", "pg_catalog"))
			ids := qualifiedFunction(getSchema, "ids")
			businessExec(t, ctx, db, "CREATE TABLE "+ids+
				` (id varchar PRIMARY KEY CHECK (id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'))`)
			query := "INSERT INTO " + ids + " SELECT " + qualifiedFunction(getSchema, "get_uuid") +
				"() FROM generate_series(1,128) UNION ALL SELECT " + qualifiedFunction(newSchema, "newid") +
				"() FROM generate_series(1,128)"
			var conns [2]*sql.Conn
			for i := range conns {
				conn, err := db.Conn(ctx)
				require.NoError(t, err)
				defer conn.Close()
				conns[i] = conn
			}
			done := make(chan error, len(conns))
			for _, conn := range conns {
				go func() {
					_, err := conn.ExecContext(ctx, query)
					done <- err
				}()
			}
			var err error
			for range conns {
				err = errors.Join(err, <-done)
			}
			require.NoError(t, err)
			require.Equal(t, len(conns)*2*128, demoCount(t, ctx, db, "SELECT count(*) FROM "+ids))
		})

		t.Run("createpvi_without_helpers", func(t *testing.T) {
			schema := newBusinessIntegrationSchema(t, ctx, db)
			businessExec(t, ctx, db, createPVIDDLWithUUID(schema, "pg_catalog", isGaussFamilyProduct(product), uuidFallbackExpression("pg_catalog")))
			f := newCreatePVIFixture(t, ctx, db, schema)
			businessExec(t, ctx, db, "DROP FUNCTION "+qualifiedFunction(schema, "get_uuid")+"()")
			checkCreatePVIFields(t, ctx, f)
		})
	})
}
