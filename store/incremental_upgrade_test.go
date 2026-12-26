package store

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestIncrementalLegacyUpgradeAndHistoryRestart(t *testing.T) {
	setupTestDB(t)
	require.NoError(t, CreateIncrementalJob(&IncrementalMigrationJob{JobID: "before", OwnerID: 1, LocatorStrategyVersion: 1, Status: "paused_manual", BootstrapReport: "old report", CheckpointFile: "bin.1", CheckpointPos: 99}))
	m := DB.Migrator()
	for _, field := range []string{"CutoverRound", "CutoverScope", "SourceUUID", "VerifiedAt", "LastProbeAt", "ReconnectCount"} {
		require.NoError(t, m.DropColumn(&IncrementalMigrationJob{}, field))
	}
	require.NoError(t, DB.AutoMigrate(&IncrementalMigrationJob{}))
	j, err := GetIncrementalJob("before")
	require.NoError(t, err)
	require.Equal(t, "old report", j.BootstrapReport)
	require.Equal(t, "instance", j.CutoverScope)
	require.Empty(t, j.CutoverRound)
	require.EqualValues(t, 99, j.CheckpointPos)
	require.Empty(t, j.SourceUUID)
	require.NoError(t, CreateIncrementalJob(&IncrementalMigrationJob{JobID: "pending", DstConnID: 23, TargetSchema: "s", Status: "initializing", Phase: "checking_history", LocatorStrategyVersion: 1}))
	require.NoError(t, PauseInterruptedIncrementalJobs())
	pending, err := GetIncrementalJob("pending")
	require.NoError(t, err)
	require.Equal(t, "history_failed", pending.BootstrapState)
	taken, err := HasOpenIncrementalTarget(23, "s")
	require.NoError(t, err)
	require.False(t, taken)
	require.NoError(t, CreateIncrementalJob(&IncrementalMigrationJob{JobID: "probe", Status: "paused_bootstrap_review", PendingFile: "a", PendingPos: 4, SourceUUID: "source-id"}))
	jobs, err := IncrementalLogProbes()
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "source-id", jobs[0].SourceUUID)
	require.EqualValues(t, 4, jobs[0].PendingPos)
}
