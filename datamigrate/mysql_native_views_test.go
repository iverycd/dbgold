package datamigrate

import (
	"testing"

	"dbgold/datamigrate/target"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLViewScopeAndDependencies(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	_, _, m := repairFixture("mysql")
	m.writer = &target.MySQLWriter{}
	m.dmSourceSchema = "Src"
	m.cfg = Config{TargetSchema: "Dst", TargetDBType: "mysql", ViewNames: []string{"A", "B", "Occupied", "FromB", "External", "Separate", "Case", "CASE"}, LowerCaseNames: true, OverwriteExisting: true}
	n := &nativeMySQLRun{src: db, dst: db, from: nativeMySQLProfile{schema: "Src"}, to: nativeMySQLProfile{schema: "Dst"}}
	m.mysqlNative = n
	targetName := func(name string, exists bool) {
		rows := sqlmock.NewRows([]string{"TABLE_TYPE", "ENGINE", "TABLE_COLLATION"})
		if exists {
			rows.AddRow("BASE TABLE", "InnoDB", "")
		}
		mock.ExpectQuery("FROM information_schema.TABLES WHERE TABLE_SCHEMA=.+ AND TABLE_NAME=").WithArgs("Dst", name).WillReturnRows(rows)
	}
	view := func(name, ddl string) {
		mock.ExpectQuery("FROM information_schema.VIEWS WHERE TABLE_SCHEMA=.+ AND TABLE_NAME=").WithArgs("Src", name).WillReturnRows(sqlmock.NewRows([]string{"VIEW_DEFINITION", "CHECK_OPTION", "SECURITY_TYPE"}).AddRow(ddl, "NONE", "INVOKER"))
	}
	targetName("a", false)
	view("A", "SELECT * FROM Src.B")
	targetName("b", false)
	view("B", "SELECT * FROM Src.A")
	targetName("occupied", true)
	targetName("fromb", false)
	view("FromB", "SELECT * FROM Src.B")
	targetName("external", false)
	view("External", "SELECT * FROM ThirdDb.Sales")
	targetName("separate", false)
	view("Separate", "SELECT OrderID FROM Src.Sales")
	targetName("sales", true)
	p := m.planNativeViews(t.Context(), &PartitionPreflight{Ready: true})
	require.NoError(t, mock.ExpectationsWereMet())
	require.False(t, p.Ready)
	require.True(t, p.CanStart)
	require.Empty(t, p.Tables)
	require.Empty(t, n.order)
	require.Len(t, p.Issues, 7)
	require.Len(t, n.objects, 1)
	require.Equal(t, "Separate", n.objects[0].SourceName)
	require.Contains(t, n.objects[0].DDL, "CREATE SQL SECURITY INVOKER VIEW `Dst`.`separate` AS SELECT")
	require.Contains(t, n.objects[0].DDL, "`Dst`.`sales`")
}

func TestNativeMySQLSelectedViewsIntegration(t *testing.T) {
	f := nativeTestFixture(t)
	nativeExec(t, f.src, "CREATE TABLE Orders(ID int primary key)", "INSERT INTO Orders VALUES (1)",
		"CREATE SQL SECURITY INVOKER VIEW Filtered AS SELECT ID FROM Orders WHERE ID > 0 WITH LOCAL CHECK OPTION",
		"CREATE VIEW Totals AS SELECT SUM(ID) AS total FROM Filtered",
		"CREATE VIEW Occupied AS SELECT 100 AS ID",
		"CREATE VIEW Unselected AS SELECT 1 AS ID",
		"CREATE VIEW MissingBase AS SELECT ID FROM Unselected")
	nativeExec(t, f.dst, "CREATE TABLE orders(id int primary key)", "INSERT INTO orders VALUES (2)", "CREATE VIEW occupied AS SELECT 7 AS ID")
	cfg := Config{ViewNames: []string{"Totals", "Filtered", "Occupied", "MissingBase"}, Content: "schema_only", LowerCaseNames: true, OverwriteExisting: true}
	m := f.migrator(cfg)
	p := m.PreflightPartitions(t.Context())
	require.False(t, p.Ready)
	require.True(t, p.CanStart, "%+v", p)
	require.Empty(t, p.Tables)
	require.Len(t, p.Issues, 2)
	require.Equal(t, "1", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA=DATABASE()"))
	report, results := m.RunSelectedViews(t.Context())
	require.Equal(t, 2, report.Views.Success, "%+v", report.Views)
	require.Equal(t, 2, report.Views.Failed)
	require.Len(t, results, 4)
	require.Equal(t, "2", nativeScalar(t, f.dst, "SELECT total FROM totals"))
	require.Equal(t, "7", nativeScalar(t, f.dst, "SELECT ID FROM occupied"))
	require.Equal(t, "INVOKER/LOCAL", nativeScalar(t, f.dst, "SELECT CONCAT(SECURITY_TYPE,'/',CHECK_OPTION) FROM information_schema.VIEWS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='filtered'"))
	require.Equal(t, "3", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA=DATABASE()"))
	var planned []string
	for _, o := range report.RepairManifest.Objects {
		if o.Status != "succeeded" {
			continue
		}
		require.True(t, o.TrustedNativeMySQL())
		if o.SourceName == "Totals" {
			require.Equal(t, []string{repairID("view", "", "filtered")}, o.Dependencies)
		}
		planned = append(planned, o.SourceName)
	}
	require.Equal(t, []string{"Filtered", "Totals"}, planned)
	p = m.PreflightPartitions(t.Context())
	require.False(t, p.CanStart)
	require.Len(t, p.Issues, 4)
	nativeExec(t, f.dst, "DROP VIEW totals")
	m = f.migrator(Config{ViewNames: []string{"Totals"}, LowerCaseNames: true})
	m.cfg.CaptureRepair = false
	report, results = m.RunSelectedViews(t.Context())
	requireNativeReport(t, report)
	require.Len(t, results, 1)
	require.Contains(t, results[0].DDL, "CREATE SQL SECURITY")
}
