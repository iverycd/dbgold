package source

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type kingbaseMySQLDomain struct {
	schema string
	name   string
	base   string
	typmod int64
}

func knownKingbaseMySQLDomain(schema, name string) (kingbaseMySQLDomain, bool) {
	for _, d := range [...]kingbaseMySQLDomain{
		{schema: "pg_catalog", name: "blob", base: "bytea", typmod: -1},
		{schema: "pg_catalog", name: "clob", base: "text", typmod: -1},
		{schema: "pg_catalog", name: "datetime", base: "timestamp", typmod: 0},
		{schema: "sys", name: "date", base: "timestamp", typmod: 0},
	} {
		if d.schema == schema && d.name == name {
			return d, true
		}
	}
	return kingbaseMySQLDomain{}, false
}

// Only documented system domains with catalog-proven base types and no
// domain-specific rules can share the ordinary PG/MySQL conversion.
func (r *PostgresReader) normalizeKingbaseMySQLDomains(ctx context.Context, snap *PGSnapshot) error {
	columns := make([]*ColumnInfo, 0)
	collect := func(cols []ColumnInfo) {
		for i := range cols {
			_, known := knownKingbaseMySQLDomain(cols[i].TypeSchema, cols[i].DataType)
			if known && cols[i].TypeKind == "d" {
				columns = append(columns, &cols[i])
			}
		}
	}
	for i := range snap.Tables {
		collect(snap.Tables[i].Info.Columns)
	}
	for i := range snap.Views {
		collect(snap.Views[i].Columns)
	}
	if len(columns) == 0 {
		return nil
	}

	query := `SELECT n.nspname,t.typname,bn.nspname,b.typname,t.typtypmod
 FROM ` + r.qcat("pg_type") + ` t JOIN ` + r.qcat("pg_namespace") + ` n ON n.oid=t.typnamespace
 JOIN ` + r.qcat("pg_type") + ` b ON b.oid=t.typbasetype
 JOIN ` + r.qcat("pg_namespace") + ` bn ON bn.oid=b.typnamespace
 WHERE t.typtype='d' AND b.typtype='b'
 AND ((n.nspname='pg_catalog' AND t.typname IN ('blob','clob','datetime')) OR (n.nspname='sys' AND t.typname='date'))
 AND NOT t.typnotnull AND t.typdefaultbin IS NULL AND t.typdefault IS NULL
 AND NOT EXISTS (SELECT 1 FROM ` + r.qcat("pg_constraint") + ` con WHERE con.contypid=t.oid)`
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("核验金仓内置域定义: %w", err)
	}
	defer rows.Close()
	verified := map[kingbaseMySQLDomain]bool{}
	for rows.Next() {
		var d kingbaseMySQLDomain
		var baseSchema string
		if err := rows.Scan(&d.schema, &d.name, &baseSchema, &d.base, &d.typmod); err != nil {
			return fmt.Errorf("核验金仓内置域定义: %w", err)
		}
		expected, ok := knownKingbaseMySQLDomain(d.schema, d.name)
		if ok && d == expected && baseSchema == "pg_catalog" {
			verified[d] = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("核验金仓内置域定义: %w", err)
	}
	for _, c := range columns {
		d, _ := knownKingbaseMySQLDomain(c.TypeSchema, c.DataType)
		if !verified[d] {
			continue
		}
		c.DataType, c.TypeSchema, c.TypeKind, c.PGMySQLDomainCast = d.base, "pg_catalog", "b", d.base
		// The accepted timestamp domains both declare second precision.
		if d.base == "timestamp" {
			c.DateTimePrecision = d.typmod
		}
	}
	return nil
}

// PGMySQLRecoveryColumns verifies a fresh copy of the source column metadata,
// leaving the catalog shape used to check the historical recovery binding intact.
func (r *PostgresReader) PGMySQLRecoveryColumns(ctx context.Context, columns []ColumnInfo) ([]ColumnInfo, error) {
	cols := slices.Clone(columns)
	if r.profile.Product != "kingbase" {
		return cols, nil
	}
	snapshot := &PGSnapshot{Tables: []PGTable{{Info: TableDDLInfo{Columns: cols}}}}
	if err := r.normalizeKingbaseMySQLDomains(ctx, snapshot); err != nil {
		return nil, err
	}
	return cols, nil
}

func pgMySQLCopyProjection(columns []ColumnInfo, projected bool) string {
	projections := make([]string, 0, len(columns))
	hasDomain := false
	for _, col := range columns {
		expr := QuotePGIdent(col.Name)
		switch col.PGMySQLDomainCast {
		case "bytea", "text", "timestamp":
			expr += "::pg_catalog." + col.PGMySQLDomainCast + " AS " + QuotePGIdent(col.Name)
			hasDomain = true
		}
		projections = append(projections, expr)
	}
	if !hasDomain && !projected {
		return "*"
	}
	return strings.Join(projections, ", ")
}

func (r *PostgresReader) ReadPGMySQLPage(ctx context.Context, table string, pkCols []string, offset, limit int64, columns []ColumnInfo) ([]string, []string, [][]any, error) {
	return r.readPageWithProjection(ctx, table, pkCols, offset, limit, pgMySQLCopyProjection(columns, false))
}

func (r *PostgresReader) StreamPGMySQLPartitionRows(ctx context.Context, table string, batchSize int, columns []ColumnInfo, consume func([]string, []string, [][]any) error) error {
	return r.streamPGPartitionWithProjection(ctx, table, batchSize, pgMySQLCopyProjection(columns, false), consume)
}

// StreamPGMySQLUniqueKeys reads the projected keys covered by the supported
// partial unique predicate without loading any unrelated source columns.
func (r *PostgresReader) StreamPGMySQLUniqueKeys(ctx context.Context, table string, columns []ColumnInfo, batchSize int, consume func([]string, []string, [][]any) error) error {
	if len(columns) == 0 {
		return fmt.Errorf("唯一键校验需要至少一列")
	}
	query := "SELECT " + pgMySQLCopyProjection(columns, true) + " FROM " + QuotePGIdent(r.schema) + "." + QuotePGIdent(table) +
		" WHERE " + QuotePGIdent(columns[0].Name) + " IS NOT NULL"
	return streamPartitionQuery(ctx, r.db, query, batchSize, nil, nil, consume)
}
