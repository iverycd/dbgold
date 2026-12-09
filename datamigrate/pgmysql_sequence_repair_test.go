package datamigrate

import (
	"context"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type pgMySQLSequenceRepairWriter struct{ pgPartialWriter }

func (*pgMySQLSequenceRepairWriter) Dialect() dialect.Dialect { return dialect.NewMySQL() }
func (*pgMySQLSequenceRepairWriter) CountRows(context.Context, string) (int64, error) {
	return 1, nil
}

func TestPGMySQLRepairUsesPlannedSequenceIdentity(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
	expectPGTextRecheck(mock)
	info := source.TableDDLInfo{TableName: "Example", Columns: []source.ColumnInfo{{Name: "id", DataType: "int4", Extra: "auto_increment"}}}
	seq := source.SequenceInfo{TableName: info.TableName, ColumnName: "id", StartValue: 3}
	table := source.PGTable{Info: info, Sequences: []source.PGSequence{{
		Name: "Example_id_seq", SequenceInfo: seq, Increment: 1, Min: 1, Max: 2147483647,
	}}}
	reader := &pgPlanReader{
		Reader:   &mockReader{tables: []string{info.TableName}, ddl: map[string]*source.TableDDLInfo{info.TableName: &info}, sequences: []source.SequenceInfo{seq}},
		snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{table}},
		rows:     [][]any{{int64(10)}},
	}
	writer := &pgMySQLSequenceRepairWriter{pgPartialWriter: pgPartialWriter{pgPlanWriter: pgPlanWriter{db: db}}}
	m := NewMigrator(reader, writer, &Job{LogCh: make(chan string, 128)}, Config{
		Mode: "all", Content: "both", TargetSchema: "target", LowerCaseNames: true, CaptureRepair: true,
	})
	report := m.Run(context.Background())
	require.False(t, report.HasFailures(), "%+v", report)
	require.Equal(t, 1, report.Sequences.Success)
	require.NotNil(t, report.RepairManifest)
	count := 0
	for _, o := range report.RepairManifest.Objects {
		if o.Kind != "sequence" {
			continue
		}
		count++
		require.Equal(t, repairID("sequence", "example", "example_id_seq"), o.ID)
		require.Equal(t, "Example_id_seq", o.SourceName)
		require.Equal(t, "succeeded", o.Status)
		require.Equal(t, []string{repairID("table", "example", "example")}, o.Dependencies)
		require.NotNil(t, o.Sequence)
		require.Equal(t, int64(11), o.Sequence.StartValue)
		require.Equal(t, "ALTER TABLE `target`.`example` AUTO_INCREMENT = 11", o.DDL)
	}
	require.Equal(t, 1, count)
	require.NoError(t, mock.ExpectationsWereMet())
}
