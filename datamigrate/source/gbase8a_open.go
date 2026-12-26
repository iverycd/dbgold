package source

import "context"

// NewOracleForGBase8aContext keeps the selected catalog spelling, including
// quoted owners. The service name is never used as the table owner.
func NewOracleForGBase8aContext(ctx context.Context, dsn, owner string, pool ConnPoolConfig) (*OracleReader, error) {
	r, err := newOracleReaderContext(ctx, dsn, owner, pool)
	if err != nil {
		return nil, err
	}
	if owner == "" {
		if err := r.db.QueryRowContext(ctx, "SELECT USER FROM DUAL").Scan(&r.owner); err != nil {
			r.Close()
			return nil, err
		}
	}
	if err := r.probeIdentityCatalog(ctx); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// NewPostgresForGBase8aContext leaves view and trigger metadata permissions
// to the selected objects. Ordinary table jobs do not need pg_get_viewdef.
func NewPostgresForGBase8aContext(ctx context.Context, dsn, schema string, pool ConnPoolConfig) (*PostgresReader, error) {
	return newPostgresScopedReader(ctx, "postgres", "postgres", dsn, schema, pool, pgMetadataOptionalObjects)
}

// ListViewNames avoids reading or transforming unselected Oracle views.
func (r *OracleGBase8aReader) ListViewNames(ctx context.Context) ([]string, error) {
	return scanRoutineNames(r.db.QueryContext(ctx,
		"SELECT VIEW_NAME FROM ALL_VIEWS WHERE OWNER = :1 ORDER BY VIEW_NAME", r.owner))
}
