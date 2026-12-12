package datamigrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The fixture requires opt-in disposable MySQL DSNs and creates both databases.
// Exercise the whole-database path, including a second, append-only job with
// an existing FK and nonzero baselines on both ordinary and partitioned tables.
func TestNativeMySQLFullBatchIntegration(t *testing.T) {
	f := nativeTestFixture(t)
	ctx := t.Context()
	nativeExec(t, f.src,
		"CREATE TABLE customers (id int NOT NULL PRIMARY KEY, label varchar(40) COMMENT '姓名', KEY label_idx(label(6))) ENGINE=InnoDB COMMENT='客户'",
		"CREATE TABLE purchases (id int NOT NULL PRIMARY KEY, customer_id int NOT NULL, KEY customer_idx(customer_id), CONSTRAINT purchase_fk FOREIGN KEY (customer_id) REFERENCES customers(id)) ENGINE=InnoDB COMMENT='订单'",
		"CREATE TABLE audit_rows (id int NOT NULL PRIMARY KEY, note varchar(20)) ENGINE=InnoDB PARTITION BY RANGE(id) (PARTITION p0 VALUES LESS THAN (10), PARTITION p1 VALUES LESS THAN MAXVALUE)",
		"INSERT INTO customers VALUES (1, 'first')",
		"INSERT INTO purchases VALUES (1, 1)",
		"INSERT INTO audit_rows VALUES (1,'old-low'), (11,'old-high')")
	cfg := Config{Mode: "all", Content: "both", ValidateData: true}
	m := f.migrator(cfg)
	require.True(t, m.isMySQLFullLoad())
	preflight := m.PreflightPartitions(ctx)
	require.True(t, preflight.Ready, "%+v", preflight)
	require.Equal(t, "0", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()"))
	report := m.Run(ctx)
	requireNativeReport(t, report)
	require.Equal(t, 3, report.Data.Success)
	require.Equal(t, 3, report.Comments.Success)
	require.Equal(t, 1, report.Constraints.Success)
	require.Len(t, report.RowCounts, 3)
	require.Equal(t, "客户", nativeScalar(t, f.dst, "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='customers'"))
	require.Equal(t, "姓名", nativeScalar(t, f.dst, "SELECT COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='customers' AND COLUMN_NAME='label'"))
	require.Equal(t, "6", nativeScalar(t, f.dst, "SELECT SUB_PART FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='customers' AND INDEX_NAME='label_idx'"))
	require.Equal(t, "customers", nativeScalar(t, f.dst, "SELECT REFERENCED_TABLE_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='purchases' AND CONSTRAINT_NAME='purchase_fk'"))

	// A read-only overwrite preflight must accept a constraint already owned
	// by its child and leave the saved data in place for the append.
	cfg.OverwriteExisting = true
	preflight = f.migrator(cfg).PreflightPartitions(ctx)
	require.True(t, preflight.Ready, "%+v", preflight)
	nativeExec(t, f.src,
		"DELETE FROM purchases", "DELETE FROM customers", "DELETE FROM audit_rows",
		"INSERT INTO customers VALUES (2,'second')",
		"INSERT INTO purchases VALUES (2,2)",
		"INSERT INTO audit_rows VALUES (2,'new-low'), (12,'new-high'), (13,'more-high')")
	cfg.OverwriteExisting = false
	cfg.Content = "data_only"
	report = f.migrator(cfg).Run(ctx)
	requireNativeReport(t, report)
	require.Equal(t, 3, report.Data.Success)
	require.Len(t, report.RowCounts, 3)
	require.NotNil(t, report.DataValidation)
	require.EqualValues(t, "passed", report.DataValidation.Status)
	baselines := map[string]int64{"customers": 1, "purchases": 1, "audit_rows": 2}
	added := map[string]int64{"customers": 1, "purchases": 1, "audit_rows": 3}
	for _, table := range report.PartitionMigration.Tables {
		require.Equal(t, baselines[table.SourceTable], table.AppendBaseline, table.SourceTable)
		require.Equal(t, added[table.SourceTable], table.CommittedRows, table.SourceTable)
		if table.SourceTable == "audit_rows" {
			require.Len(t, table.Baseline, 2)
			for leaf, baseline := range table.Baseline {
				require.EqualValues(t, 1, baseline, leaf)
			}
		}
	}
	for _, count := range report.RowCounts {
		require.Contains(t, added, count.Table)
		require.True(t, count.Match, count.Table)
		require.Equal(t, added[count.Table], count.Src)
		require.Equal(t, added[count.Table], count.Dst)
		delete(added, count.Table)
	}
	require.Empty(t, added)
	require.Equal(t, "1,2", nativeScalar(t, f.dst, "SELECT GROUP_CONCAT(customer_id ORDER BY id) FROM purchases"))
	require.Equal(t, "1,2", nativeScalar(t, f.dst, "SELECT GROUP_CONCAT(id ORDER BY id) FROM audit_rows PARTITION (p0)"))
	require.Equal(t, "11,12,13", nativeScalar(t, f.dst, "SELECT GROUP_CONCAT(id ORDER BY id) FROM audit_rows PARTITION (p1)"))
}

func TestMySQLFullLoadAppendTableScopeIntegration(t *testing.T) {
	f := nativeTestFixture(t)
	nativeExec(t, f.dst,
		"CREATE TABLE plain (id int) ENGINE=InnoDB",
		"CREATE TABLE observed (id int) ENGINE=InnoDB",
		"CREATE TRIGGER bump BEFORE INSERT ON observed FOR EACH ROW SET NEW.id=NEW.id+1",
		"CREATE TABLE heap_rows (id int) ENGINE=MEMORY")
	p := nativeMySQLProfile{user: nativeScalar(t, f.dst, "SELECT CURRENT_USER()")}
	grantee, err := p.triggerGrantee()
	require.NoError(t, err)
	names := []string{"plain", "observed", "heap_rows"}
	safe, err := mysqlAppendBatchTargets(t.Context(), f.dst, f.d, grantee, names)
	require.NoError(t, err)
	require.Equal(t, []string{"plain"}, safe)
	safe, err = mysqlAppendBatchTargets(t.Context(), f.dst, f.d, "'no_such_grantee'@'localhost'", names)
	require.NoError(t, err)
	require.Empty(t, safe)
}

// A duplicate in the last INSERT of a page rolls back the other INSERTs in
// that page. The preceding transaction and the existing target row survive.
func TestMySQLFullLoadAppendRollbackIntegration(t *testing.T) {
	f := nativeTestFixture(t)
	nativeExec(t, f.dst, "CREATE TABLE T (ID int PRIMARY KEY) ENGINE=InnoDB", "INSERT INTO T VALUES (0)")
	_, fixture, _ := oracleMySQLFixture(t, "T")
	reader := &mysqlFullLoadReader{oracleMySQLTestReader: fixture}
	for i := 1; i < 2000; i++ {
		reader.rows["T"] = append(reader.rows["T"], []any{int64(i)})
	}
	reader.rows["T"] = append(reader.rows["T"], []any{int64(1)})
	m := NewMigrator(reader, f.writer, &Job{LogCh: make(chan string, 32)}, Config{
		Mode: "all", Content: "data_only", TargetSchema: f.d, TargetDBType: "mysql", PageSize: 1000, MaxParallel: 2, IntraTableParallel: 2,
	})
	ctx := m.prepareMySQLFullCopies(t.Context(), []string{"T"}, nil)
	err := m.migrateTableData(ctx, "T")
	require.ErrorContains(t, err, "1062")
	require.ErrorContains(t, err, "501–1000")
	state := m.mysqlFullCopies["T"]
	require.EqualValues(t, 1, state.baseline)
	require.EqualValues(t, 1000, state.committed)
	require.Equal(t, 2, state.failedBatch)
	require.Equal(t, "1001", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM T"))
	require.Equal(t, "1000", nativeScalar(t, f.dst, "SELECT MAX(ID) FROM T"))
}
