package source

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
)

const sqlServerBatchSize = 200

// Each query uses one result set and releases it before the next batch. Reuse
// the same bound parameter list for the two endpoints of a foreign key.
func querySQLServerBatches[T string | int64](ctx context.Context, db *sql.DB, query string, keys []T, visit func(*sql.Rows) error, named ...any) error {
	for batch := range slices.Chunk(keys, sqlServerBatchSize) {
		args := make([]any, len(batch), len(batch)+len(named))
		params := make([]string, len(batch))
		for i, key := range batch {
			args[i] = key
			params[i] = "@p" + strconv.Itoa(i+1)
		}
		rows, err := db.QueryContext(ctx, strings.ReplaceAll(query, "@scope", strings.Join(params, ",")), append(args, named...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			if err = visit(rows); err != nil {
				break
			}
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func distinctSQLServerNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}
