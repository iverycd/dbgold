package handler

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/store"
	"github.com/stretchr/testify/require"
)

// These ports refer only to the repository's disposable pgmysql fixtures.
func TestWorksheetDatabaseSessions(t *testing.T) {
	for _, engine := range []string{"postgres", "mysql"} {
		t.Run(engine, func(t *testing.T) {
			key := "DBGOLD_WORKSHEET_PG_PORT"
			user := "postgres"
			if engine == "mysql" {
				key = "DBGOLD_WORKSHEET_MYSQL_PORT"
				user = "root"
			}
			value := os.Getenv(key)
			if value == "" {
				t.Skip("disposable database fixture port not set")
			}
			port, err := strconv.Atoi(value)
			require.NoError(t, err)
			f := newWorksheetFixture(t, &store.Connection{Name: "fixture", OwnerID: 1, DBType: engine, Host: "127.0.0.1", Port: port, Database: "fixture", Username: user, Password: "dbgold_fixture"}, nil)
			a, b := f.session(), f.session()
			f.run(a, "CREATE TEMPORARY TABLE worksheet_tx(id int PRIMARY KEY);")
			_, open := f.run(a, "BEGIN; INSERT INTO worksheet_tx VALUES(1); SAVEPOINT a; INSERT INTO worksheet_tx VALUES(2); ROLLBACK TO SAVEPOINT a;")
			require.Equal(t, "active", open.Transaction)
			p, r := f.run(a, "SELECT COUNT(*) FROM worksheet_tx")
			require.EqualValues(t, 1, f.first(p, r, 0))
			f.run(a, "ROLLBACK;")
			p, r = f.run(a, "SELECT COUNT(*) FROM worksheet_tx")
			require.EqualValues(t, 0, f.first(p, r, 0))
			require.Equal(t, "failed", f.wait(f.start(b, "SELECT * FROM worksheet_tx")).Status)
			f.run(a, "BEGIN; INSERT INTO worksheet_tx VALUES(3); COMMIT;")
			require.Equal(t, "failed", f.wait(f.start(a, "SELECT 1; SELECT * FROM worksheet_missing_relation; DELETE FROM worksheet_tx;")).Status)
			p, r = f.run(a, "SELECT COUNT(*) FROM worksheet_tx")
			require.EqualValues(t, 1, f.first(p, r, 0))
			series := "SELECT i FROM generate_series(1,1602) s(i)"
			if engine == "mysql" {
				digits := "(SELECT 0 d UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9)"
				series = "SELECT a.d + b.d*10 + c.d*100 + d.d*1000 + 1 i FROM " + digits + " a CROSS JOIN " + digits + " b CROSS JOIN " + digits + " c CROSS JOIN " + digits + " d HAVING i<=1602 ORDER BY i"
				proc := "worksheet_proc_" + strings.ReplaceAll(uuid.NewString(), "-", "")
				f.run(a, "DELIMITER $$\nCREATE PROCEDURE "+proc+"() BEGIN SELECT 7 AS n; SELECT 8 AS n; END$$\nDELIMITER ;")
				t.Cleanup(func() { f.run(b, "DROP PROCEDURE IF EXISTS "+proc) })
				_, multi := f.run(a, "CALL "+proc+"()")
				require.Len(t, multi.Steps[0].Results, 2)
				for _, set := range multi.Steps[0].Results {
					require.True(t, set.Complete)
					require.Equal(t, 1, set.RowCount)
				}
			}
			p, r = f.run(a, series)
			require.Equal(t, 1602, r.Steps[0].Results[0].RowCount)
			require.EqualValues(t, 1591, f.first(p, r, 1590))
			var legacy struct {
				Truncated bool
				Rows      [][]any
				Kind      string
			}
			require.NoError(t, json.Unmarshal(f.req("POST", "/legacy", gin.H{"connection_id": f.id, "sql": series}, 1, 200), &legacy))
			require.True(t, legacy.Truncated)
			require.Len(t, legacy.Rows, queryMaxRows)
			sleep := "SELECT pg_sleep(60)"
			if engine == "mysql" {
				sleep = "SELECT SLEEP(60)"
			}
			p = f.start(a, sleep)
			time.Sleep(120 * time.Millisecond)
			f.run(b, "SELECT 2")
			f.req("POST", p+"/cancel", nil, 1, 202)
			require.Equal(t, "cancelled", f.wait(p).Status)
			f.req("DELETE", a, nil, 1, 204)
			if engine == "postgres" && os.Getenv("DBGOLD_WORKSHEET_TEST_LONG") == "1" {
				p, r = f.run(b, "SELECT 42 FROM pg_sleep(36)")
				require.EqualValues(t, 42, f.first(p, r, 0))
			}
		})
	}
}
