package handler

import (
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/store"
)

func isPGMySQLRepairJob(job *store.DataMigrationJob) bool {
	return source.IsPGFamily(job.SrcDBType) && job.DstDBType == "mysql" && job.Status != "running"
}

func legacyPGMySQLSequencePlaceholder(o repair.Object, version int) bool {
	if version != 1 || o.Kind != "sequence" || o.Status != "pending" || o.OriginalStatus != "pending" || !o.RequiresReview ||
		o.ManualSQL || o.Legacy || o.SourceName != "" || o.Sequence == nil || o.Error != "" || o.OriginalError != "" ||
		o.Schema == "" || o.SourceTable == "" || o.Table == "" || o.Sequence.TableName != o.Table ||
		o.Sequence.ColumnName == "" || o.Sequence.Unsupported != "" || !singleOriginalRepairUnit(o, "pending") {
		return false
	}
	mysql := dialect.NewMySQL()
	return o.Name == o.TargetName && o.Name == dialect.SequenceName(mysql, *o.Sequence) &&
		o.DDL == dialect.JoinSQL(mysql.SequenceStatements(o.Schema, *o.Sequence, ""))
}

func singleOriginalRepairUnit(o repair.Object, status string) bool {
	if o.DDL == "" || len(o.Units) != 1 {
		return false
	}
	u := o.Units[0]
	return u.Status == status && !u.Destructive && u.Error == "" && u.SQL == o.DDL && u.OriginalSQL == o.DDL
}

// Older PG-to-MySQL tasks registered the auto-increment statement before reading
// the source sequence name. Hide an untouched placeholder only when one named,
// originally successful record proves the exact operation already ran.
func duplicatePGMySQLSequenceRepairs(job *store.DataMigrationJob, objects []repair.Object, rows []store.MigrationRepairObject) (map[string]struct{}, error) {
	if !isPGMySQLRepairJob(job) {
		return nil, nil
	}
	type operation struct{ schema, sourceTable, targetTable, ddl string }
	operationOf := func(o repair.Object) operation {
		return operation{o.Schema, o.SourceTable, o.Table, o.DDL}
	}
	successes := make(map[operation]int)
	referenced := make(map[string]bool)
	for _, o := range objects {
		for _, dep := range o.Dependencies {
			referenced[dep] = true
		}
		if o.Kind == "sequence" && o.SourceName != "" && o.Status == "succeeded" && o.OriginalStatus == "succeeded" &&
			!o.ManualSQL && o.Error == "" && o.OriginalError == "" && singleOriginalRepairUnit(o, "succeeded") {
			successes[operationOf(o)]++
		}
	}
	duplicates := make(map[string]struct{})
	for i, o := range objects {
		if !referenced[o.ID] && legacyPGMySQLSequencePlaceholder(o, rows[i].Version) && successes[operationOf(o)] == 1 {
			duplicates[o.ID] = struct{}{}
		}
	}
	if len(duplicates) == 0 {
		return nil, nil
	}
	var attempted []string
	err := store.DB.Model(&store.MigrationRepairAttempt{}).Where("job_id = ?", job.JobID).Distinct().Pluck("object_id", &attempted).Error
	if err != nil {
		return nil, err
	}
	for _, id := range attempted {
		delete(duplicates, id)
	}
	return duplicates, nil
}
