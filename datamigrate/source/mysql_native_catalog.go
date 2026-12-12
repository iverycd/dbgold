package source

import (
	"context"
	"database/sql"
)

// NativeMySQLCatalog is the read-only metadata connection pool for native transfers.
func (r *MySQLReader) NativeMySQLCatalog() *sql.DB { return r.db }

// NativeTriggerDDL retrieves only the selected trigger for the repair ledger.
func (r *MySQLReader) NativeTriggerDDL(ctx context.Context, name string) (string, error) {
	return r.readTriggerDDL(ctx, r.MigrationSchema(), name)
}
