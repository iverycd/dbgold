package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"

	"dbgold/datamigrate/source"
)

const uuidFallbackGenerator = "免扩展 UUID 表达式"

type uuidGenerator struct {
	name        string // qualified function name or display label for the inline fallback
	typ         string
	byteaLength int
	fallback    bool
}

func (g uuidGenerator) functionDDL(schema, name, catalog string) string {
	if g.fallback {
		return uuidFallbackFunctionDDL(schema, name, catalog)
	}
	return uuidFunctionDDL(schema, name, g.name, g.typ)
}

func (g uuidGenerator) procedureExpression(catalog string) string {
	if g.fallback {
		return uuidFallbackExpression(catalog)
	}
	// In an INSERT ... SELECT the expression must stay in the row projection.
	// A scalar subquery could reuse one value for all rows. Use the sampled
	// bytea representation so a CASE need not call a volatile generator twice.
	value, typ := g.name+"()", g.typ
	switch g.byteaLength {
	case 16:
		value, typ = "encode("+value+",'hex')", "text"
	case 32:
		value, typ = "convert_from("+value+",'UTF8')", "text"
	}
	return "CAST(coalesce(" + uuidNormalizer(typ, value) + ",'invalid UUID') AS " + source.QuotePGIdent(catalog) + ".uuid)"
}

func uuidCandidateUnavailable(err error) bool {
	switch compatibilitySQLState(err) {
	case "42501", "42883", "3F000", "0A000", "22021", "22P02":
		// Inaccessible, missing, unsupported, or an invalid sample.
		return true
	}
	return false
}

// Business identifiers only. Mix independent random draws with the actual
// clock and backend identity, including on repeated calls in one transaction.
// The uuid cast formats the single 128-bit result without re-evaluating it.
func uuidFallbackExpression(catalog string) string {
	return fmt.Sprintf(`CAST(%[1]s.md5(%[1]s.random()::text || ':' || %[1]s.random()::text || ':' || %[1]s.random()::text || ':' || %[1]s.clock_timestamp()::text || ':' || %[1]s.pg_backend_pid()::text) AS %[1]s.uuid)`, source.QuotePGIdent(catalog))
}

func uuidFallbackFunctionDDL(schema, name, catalog string) string {
	body := "BEGIN\n RETURN " + uuidFallbackExpression(catalog) + "::varchar;\nEND;"
	return "CREATE FUNCTION " + qualifiedFunction(schema, name) + "() RETURNS varchar LANGUAGE plpgsql VOLATILE AS " + sqlFunctionBody(body)
}

var uuidCanonical = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func probeUUIDFallback(ctx context.Context, tx *sql.Tx, catalog string) error {
	return compatibilityProbe(ctx, tx, func() error {
		// Validate the exact expression emitted in both functions and procedures
		// on two rows of a single statement, without creating any helper objects.
		query := "SELECT " + uuidFallbackExpression(catalog) + "::varchar FROM (SELECT 1 AS n UNION ALL SELECT 2) AS uuid_samples"
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		count := 0
		var previous string
		for rows.Next() {
			var sample sql.NullString
			if err := rows.Scan(&sample); err != nil {
				return err
			}
			if !sample.Valid || !uuidCanonical.MatchString(sample.String) {
				return errors.New("免扩展 UUID 返回值不是 36 位小写带连字符的标识符")
			}
			if sample.String == previous {
				return errors.New("免扩展 UUID 逐行生成的标识符重复")
			}
			previous = sample.String
			count++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if count != 2 {
			return fmt.Errorf("免扩展 UUID 探测预期 2 行，实际 %d 行", count)
		}
		return nil
	})
}
