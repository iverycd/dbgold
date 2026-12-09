package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLRunLogsPlanOutcomeAndBlockers(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, detail string
		writes                int
	}{
		{name: "ready", outcome: "迁移计划已生成，开始执行", writes: 1},
		{name: "partial", outcome: "迁移计划部分可执行", detail: "跳过 [Blocked.audit_trigger] 源触发器需要人工适配", writes: 1},
		{name: "blocked", outcome: "迁移计划无法执行，未写入目标库", detail: "source catalog inaccessible"},
		{name: "recheck fails", outcome: "执行前复核失败，未写入目标库", detail: "target character set inaccessible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			snapshot := &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{pgPartialTable("Good", "int4")}}
			r := &pgPlanReader{snapshot: snapshot}
			if tc.name == "partial" {
				snapshot.Tables = append(snapshot.Tables, pgPartialTable("Blocked", "int4"))
				snapshot.Objects = []source.PGObject{{Kind: "trigger", Table: "Blocked", Name: "audit_trigger", Reason: "源触发器需要人工适配"}}
			}
			if tc.name == "blocked" {
				r.err = errors.New(tc.detail)
			} else {
				expectPGEmptyTarget(mock, "GRANT SELECT, CREATE ON *.* TO 'test'@'localhost'")
				if tc.name == "recheck fails" {
					mock.ExpectQuery(`SELECT DEFAULT_CHARACTER_SET_NAME,DEFAULT_COLLATION_NAME`).WillReturnError(errors.New(tc.detail))
				} else {
					expectPGTextRecheck(mock)
				}
			}
			w := &pgPlanWriter{db: db}
			job := &Job{LogCh: make(chan string, 128)}
			report := NewMigrator(r, w, job, Config{Mode: "all", Content: "schema_only"}).Run(context.Background())
			close(job.LogCh)
			var lines []string
			for line := range job.LogCh {
				lines = append(lines, line)
			}
			logs := strings.Join(lines, "\n")
			require.Equal(t, 1, strings.Count(logs, "正在生成迁移计划"), logs)
			require.Contains(t, logs, tc.outcome)
			if tc.detail != "" {
				require.Contains(t, logs, tc.detail)
				require.NotContains(t, logs, "迁移计划已生成，开始执行")
				require.NotEmpty(t, report.Preflight.Issues)
			}
			if tc.writes > 0 {
				require.Greater(t, strings.Index(logs, PrefixDDL), strings.Index(logs, tc.outcome))
			} else {
				require.NotContains(t, logs, PrefixDDL)
			}
			require.Equal(t, tc.writes, w.mutations)
			require.Equal(t, tc.writes > 0, report.Preflight.CanStart)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
