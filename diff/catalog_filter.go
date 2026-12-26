package diff

import (
	"context"
	"database/sql"
	"iter"
	"slices"
	"strings"
)

// Bound both the IN lists in DM/MySQL and the arrays sent to PG drivers.
// A nil filter reads the namespace once. An empty non-nil filter reads nothing.
const catalogBatchSize = 500

type catalogFilter []string

func catalogTableFilter(c *Catalog, filtered bool) catalogFilter {
	if !filtered {
		return nil
	}
	return sortedNames(c.Tables)
}

func (f catalogFilter) batches() iter.Seq[[]string] {
	if f == nil {
		return func(yield func([]string) bool) { yield(nil) }
	}
	return slices.Chunk([]string(f), catalogBatchSize)
}

func catalogPlaceholders(n int) string {
	return "(" + strings.Repeat("?,", n-1) + "?)"
}

// rows adds an exact-name predicate before the optional ORDER BY. The field
// and SQL fragments come only from the catalog reader, never from user input.
func (f catalogFilter) rows(ctx context.Context, q Queryer, stage, query, field, order string, scan func(*sql.Rows) error, params ...any) error {
	for batch := range f.batches() {
		if err := ctx.Err(); err != nil {
			return &CatalogStageError{stage, err}
		}
		stmt := query
		args := params
		if len(batch) > 0 {
			stmt += " AND " + field + " IN " + catalogPlaceholders(len(batch))
			for _, name := range batch {
				args = append(args, name)
			}
		}
		if order != "" {
			stmt += " ORDER BY " + order
		}
		if err := catalogRows(ctx, q, stage, stmt, scan, args...); err != nil {
			return err
		}
	}
	return nil
}
