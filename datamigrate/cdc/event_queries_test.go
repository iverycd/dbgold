package cdc

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/stretchr/testify/require"
)

func captureEvent(kind replication.EventType, end uint32, event replication.Event) *replication.BinlogEvent {
	return &replication.BinlogEvent{Header: &replication.EventHeader{EventType: kind, LogPos: end, EventSize: 20, Timestamp: 3}, Event: event}
}
func captureQuery(sql string, end uint32) *replication.BinlogEvent {
	return captureEvent(replication.QUERY_EVENT, end, &replication.QueryEvent{Schema: []byte("app"), Query: []byte(sql)})
}
func captureRow(kind replication.EventType, table sourceTable, end uint32) *replication.BinlogEvent {
	return captureEvent(kind, end, &replication.RowsEvent{Table: &replication.TableMapEvent{Schema: []byte(table.Schema), Table: []byte(table.Name)}})
}

func TestStatementDMLIsNeverAnEmptyCommit(t *testing.T) {
	for _, query := range []string{
		"INSERT INTO t VALUES ('private-value')",
		"/* comment */ UPDATE other.t SET col='private-value'",
		"/*!80000 DELETE FROM t */", "WITH t1 AS (SELECT 1) UPDATE t SET i=1",
		"CALL do_write('private-value')", "REPLACE INTO t VALUES (1)",
		"LOAD DATA INFILE 'private-value' INTO TABLE t",
		"BEGIN; UPDATE t SET n=1", "COMMIT AND SOMETHING",
		"ROLLBACK TO bad; DELETE FROM t", "/* incomplete",
	} {
		t.Run(query, func(t *testing.T) {
			start := Position{File: "log.000001", Pos: 10}
			runtime := newTransactionState(Config{SourceDatabase: "app"}, []TableInfo{{Name: "t"}}, start)
			for _, hasChanges := range []bool{false, true} {
				if hasChanges {
					runtime.Changes = []Change{{Action: "insert"}}
				}
				event := captureQuery(query, 30)
				out, err := runtime.Consume(event)
				require.ErrorContains(t, err, "原检查点保留")
				require.NotContains(t, err.Error(), "private-value")
				require.False(t, out.Commit)
				require.Empty(t, runtime.Changes)
				require.Equal(t, start, runtime.Position)
				for _, cutover := range []bool{false, true} {
					scan := intervalTransactionState{scope: runtime.scope, cutover: cutover}
					require.ErrorContains(t, scan.consume(event), "QueryEvent")
				}
			}
		})
	}
}

func TestClassifyDDLByEffectiveTablesAndDependencies(t *testing.T) {
	scope := sourceDependencyScope("app", []string{"items"}, []sourceDependency{
		{Child: sourceTable{"app", "items"}, Parent: sourceTable{"geo", "parent"}, OnDelete: "SET NULL"},
	})
	scope.watchInboundDDL([]TableInfo{{InboundForeignKeys: []foreignKey{{Schema: "x", Table: "other_child"}}}})
	for _, tc := range []struct {
		sql, schema string
		kind        queryKind
	}{
		{"/*x*/ ALTER TABLE other ADD n INT", "app", queryOtherDDL},
		{"ALTER TABLE items ADD col INT", "other", queryOtherDDL},
		{"DROP TABLE other.items,other.other", "app", queryOtherDDL},
		{"ALTER TABLE items ADD col INT", "", queryDDL},
		{"RENAME TABLE x.tmp TO app.items", "other", queryDDL},
		{"ALTER TABLE x.tmp RENAME TO app.items", "other", queryDDL},
		{"ALTER TABLE x.tmp EXCHANGE PARTITION p0 WITH TABLE app.items", "other", queryDDL},
		{"DROP TABLE other.items, app.items", "other", queryDDL},
		{"TRUNCATE TABLE geo.parent", "other", queryDDL},
		{"ALTER TABLE x.other_child DROP FOREIGN KEY fk", "other", queryDDL},
		{"DROP DATABASE geo", "other", queryDDL},
		{"DROP DATABASE unrelated", "app", queryOtherDDL},
		{"ALTER TABLE app.extra ADD CONSTRAINT fk FOREIGN KEY (col) REFERENCES app.items(id)", "other", queryDDL},
		{"ALTER TABLE x.whatever unsupported syntax", "other", queryDDL},
		{"CREATE PROCEDURE unexplained() SELECT 1", "other", queryDDL},
		{"/*!80000 ALTER TABLE app.items ADD c INT */", "other", queryDDL},
		{"START TRANSACTION", "app", queryBegin}, {"COMMIT WORK", "app", queryCommit},
		{"ROLLBACK/*a*/ TO SAVEPOINT s", "app", queryRollbackTo}, {"ROLLBACK WORK", "app", queryRollback},
	} {
		t.Run(tc.sql+" "+tc.schema, func(t *testing.T) {
			q, err := classifyBinlogQuery(tc.sql, tc.schema, scope)
			require.NoError(t, err)
			require.Equal(t, tc.kind, q.kind)
		})
	}
}

func TestDDLRequiresDataReview(t *testing.T) {
	for _, sql := range []string{
		"TRUNCATE TABLE t", "TRUNCATE t", "DROP TABLE db.t", "DROP DATABASE db",
		"RENAME TABLE t TO old_t, tmp TO t", "ALTER TABLE t RENAME TO other",
		"ALTER TABLE t DROP PARTITION p0", "ALTER TABLE t TRUNCATE PARTITION p1",
		"ALTER TABLE t EXCHANGE PARTITION p0 WITH TABLE archive",
		"ALTER TABLE t DISCARD TABLESPACE", "CREATE TABLE t AS SELECT * FROM other",
		"/*!80000 TRUNCATE TABLE t */", "ALTER unparsed",
	} {
		require.True(t, DDLRequiresDataReview(sql), sql)
	}
	for _, sql := range []string{"ALTER TABLE t ADD x INT", "ALTER TABLE t ADD INDEX i (x)", "CREATE INDEX i ON t(x)", "DROP INDEX i ON t"} {
		require.False(t, DDLRequiresDataReview(sql), sql)
	}
}

func TestExternalCascadeCannotCommitOrAdvanceCheckpoint(t *testing.T) {
	cfg := Config{SourceDatabase: "app", SourceSchema: SourceSchemaSnapshot{Dependencies: []sourceDependency{
		{Child: sourceTable{"app", "items"}, Parent: sourceTable{"geo", "parent"}, OnDelete: "CASCADE", OnUpdate: "RESTRICT"},
	}}}
	for _, end := range []string{"COMMIT", "XID", "ROLLBACK", "ROLLBACK TO"} {
		t.Run(end, func(t *testing.T) {
			runtime := newTransactionState(cfg, []TableInfo{{Name: "items"}}, Position{File: "bin.1", Pos: 4})
			scan := intervalTransactionState{scope: runtime.scope}
			for _, event := range []*replication.BinlogEvent{
				captureQuery("BEGIN", 24), captureQuery("SAVEPOINT before_delete", 44),
				captureRow(replication.DELETE_ROWS_EVENTv2, sourceTable{"geo", "parent"}, 64),
			} {
				out, err := runtime.Consume(event)
				require.NoError(t, err)
				require.False(t, out.Commit)
				require.NoError(t, scan.consume(event))
			}
			runtime.Changes = []Change{{Action: "insert"}}
			event := captureQuery(end, 104)
			switch end {
			case "XID":
				event = captureEvent(replication.XID_EVENT, 104, &replication.XIDEvent{})
			case "ROLLBACK TO":
				rollback := captureQuery("ROLLBACK TO SAVEPOINT before_delete", 84)
				out, err := runtime.Consume(rollback)
				require.NoError(t, err)
				require.False(t, out.Commit)
				require.Empty(t, runtime.Changes)
				require.NoError(t, scan.consume(rollback))
				event = captureQuery("COMMIT", 104)
			}
			out, err := runtime.Consume(event)
			if end == "COMMIT" || end == "XID" {
				require.ErrorContains(t, err, "范围外外键级联")
				require.False(t, out.Commit)
				require.ErrorContains(t, scan.consume(event), "范围外外键级联")
			} else {
				require.NoError(t, err)
				require.True(t, out.Commit)
				require.NoError(t, scan.consume(event))
			}
			require.Empty(t, runtime.Changes)
		})
	}
}

func TestEventDiscontinuityRejectsHiddenTransactions(t *testing.T) {
	for _, kind := range []replication.EventType{replication.INCIDENT_EVENT, replication.UNKNOWN_EVENT, replication.EXECUTE_LOAD_QUERY_EVENT, replication.EventType(250)} {
		event := captureEvent(kind, 24, &replication.GenericEvent{})
		state := newTransactionState(Config{}, nil, Position{File: "bin.1", Pos: 4})
		out, err := state.Consume(event)
		require.ErrorContains(t, err, "原检查点保留")
		require.False(t, out.Commit)
		scan := intervalTransactionState{}
		require.Error(t, scan.consume(event))
	}
	state := newTransactionState(Config{}, nil, Position{File: "bin.1", Pos: 4})
	_, err := state.Consume(captureQuery("BEGIN", 24))
	require.NoError(t, err)
	_, err = state.Consume(captureQuery("BEGIN", 44))
	require.ErrorContains(t, err, "尚未结束")
}
