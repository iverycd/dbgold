package handler

import (
	"fmt"

	"dbgold/store"
)

// Freeze the effective endpoints when creating the job, even if no repair
// manifest is ever written (for example, a failed login or a MongoDB target).
func recordMigrationScope(j *store.DataMigrationJob, src, dst *store.Connection) {
	if src.SavedConnection != nil {
		j.SavedSourceFingerprint = compareFingerprint(src.SavedConnection)
		j.SrcConnDatabase = src.Database
		migrationSourceLocation(j, src, "")
	}
	if dst.SavedConnection != nil {
		j.SavedTargetFingerprint = compareFingerprint(dst.SavedConnection)
		j.DstConnDatabase = dst.Database
		j.DstSchema = dst.SelectedSchema
		if dst.DBType == "mysql" {
			j.DstSchema = dst.Database
		}
	}
}

// The saved endpoint and the effective endpoint have different databases.
// Authenticate the original before restoring the job's private copy. Jobs
// without a scope fingerprint retain the legacy snapshot checks unchanged.
func restoreMigrationConnection(j *store.DataMigrationJob, b *store.MigrationRepairBinding, saved *store.Connection, src bool) (*store.Connection, error) {
	role, fingerprint := "目标", j.SavedTargetFingerprint
	database, schema := j.DstConnDatabase, j.DstSchema
	matches := schema == b.TargetSchema
	if src {
		role, fingerprint = "源", j.SavedSourceFingerprint
		database, schema = j.SrcConnDatabase, j.SourceSchema
		matches = database == b.SourceDatabase && schema == b.SourceSchema
	}
	c := saved
	if fingerprint != "" {
		if !matches {
			return nil, fmt.Errorf("%s端修复绑定与原任务范围不一致", role)
		}
		if !src {
			if err := validateSelectedTargetSchema(j.SrcDBType, j.DstDBType, schema); err != nil {
				return nil, err
			}
		}
		if saved.DBType == "mysql" && !src {
			// MySQL writers persist the database as their target schema.
			if schema != database {
				return nil, fmt.Errorf("原任务的 MySQL 目标数据库与 Schema 不一致")
			}
			schema = ""
		}
		var err error
		c, err = selectedMigrationEndpoint(saved, database, schema, saved.Database, fingerprint)
		if err != nil {
			return nil, fmt.Errorf("%s连接无法恢复原任务范围：%w", role, err)
		}
	}
	if err := checkRepairConnection(j, c, src); err != nil {
		return nil, err
	}
	return c, nil
}
