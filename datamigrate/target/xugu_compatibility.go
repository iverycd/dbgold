package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/sqlsyntax"
	xg "gitee.com/XuguDB/go-xugu-driver"
)

type xuguRoutineSpec struct {
	name, sourceName, kind, signature, ddl string
}

var xuguRoutineBodyStart = regexp.MustCompile(`(?i)\b(?:AS|IS)\b`)

type xuguRoutineSignature struct {
	kind, returnType string
	parameters       []string
}

func xuguRoutineSignaturesMatch(expected, existing string) bool {
	a, aOK := xuguReadRoutineSignature(expected)
	b, bOK := xuguReadRoutineSignature(existing)
	return aOK && bOK && a.kind == b.kind && a.returnType == b.returnType && slices.Equal(a.parameters, b.parameters)
}

func xuguReadRoutineSignature(ddl string) (xuguRoutineSignature, bool) {
	// The body can contain native quoting, procedural tokens, and large
	// literals. Only the declaration ahead of AS/IS belongs to the signature.
	limit := min(len(ddl), 16384)
	for _, start := range xuguRoutineBodyStart.FindAllStringIndex(ddl[:limit], -1) {
		tokens, err := sqlsyntax.Lex(ddl[:start[0]])
		if err == nil {
			if signature, ok := xuguParseRoutineHeader(tokens); ok {
				return signature, true
			}
		}
	}
	return xuguRoutineSignature{}, false
}

func xuguParseRoutineHeader(tokens []sqlsyntax.Token) (xuguRoutineSignature, bool) {
	var signature xuguRoutineSignature
	if !xuguSignatureStarts(tokens, "CREATE") {
		return signature, false
	}
	tokens = tokens[1:]
	if xuguSignatureStarts(tokens, "OR", "REPLACE") {
		tokens = tokens[2:]
	}
	if xuguSignatureStarts(tokens, "FORCE") {
		tokens = tokens[1:]
	}
	switch {
	case xuguSignatureStarts(tokens, "FUNCTION"):
		signature.kind = "function"
	case xuguSignatureStarts(tokens, "PROCEDURE"):
		signature.kind = "procedure"
	default:
		return signature, false
	}
	tokens = tokens[1:]
	if xuguSignatureStarts(tokens, "IF", "NOT", "EXISTS") {
		tokens = tokens[3:]
	}
	ident := func(t sqlsyntax.Token) bool { return t.Kind == 'i' || t.Kind == 'q' }
	if len(tokens) == 0 || !ident(tokens[0]) {
		return signature, false
	}
	tokens = tokens[1:]
	if xuguSignatureStarts(tokens, ".") {
		if len(tokens) < 2 || !ident(tokens[1]) {
			return signature, false
		}
		tokens = tokens[2:]
	}
	if xuguSignatureStarts(tokens, "(") {
		tokens = tokens[1:]
		start, depth := 0, 0
		for i, token := range tokens {
			if depth == 0 && (token.Is(",") || token.Is(")")) {
				if i > start {
					p, ok := xuguParseRoutineParameter(tokens[start:i])
					if !ok {
						return signature, false
					}
					signature.parameters = append(signature.parameters, p)
				} else if i != 0 || token.Is(",") {
					return signature, false
				}
				start = i + 1
				if token.Is(")") {
					tokens = tokens[start:]
					depth = -1
					break
				}
				continue
			}
			if token.Is("(") {
				depth++
			}
			if token.Is(")") {
				depth--
			}
		}
		if depth != -1 {
			return signature, false
		}
	}
	if signature.kind == "function" {
		if !xuguSignatureStarts(tokens, "RETURN") {
			return signature, false
		}
		tokens = tokens[1:]
		end := slices.IndexFunc(tokens, func(t sqlsyntax.Token) bool {
			return t.Is("AUTHID") || t.Is("COMMENT") || t.Is("PIPELINED")
		})
		if end < 0 {
			end = len(tokens)
		}
		signature.returnType = xuguRoutineType(tokens[:end])
		if signature.returnType == "" {
			return signature, false
		}
		tokens = tokens[end:]
	}
	if xuguSignatureStarts(tokens, "AUTHID") && len(tokens) >= 2 {
		if tokens[1].Is("CURRENT_USER") || tokens[1].Is("USER") || tokens[1].Is("DEFINER") || tokens[1].Is("DEFAULT") {
			tokens = tokens[2:]
		}
	}
	if xuguSignatureStarts(tokens, "COMMENT") && len(tokens) == 2 && tokens[1].Kind == 's' {
		tokens = tokens[2:]
	}
	return signature, len(tokens) == 0
}

func xuguParseRoutineParameter(tokens []sqlsyntax.Token) (string, bool) {
	mode, rest := xuguParseRoutineMode(tokens)
	if len(rest) == 0 || rest[0].Kind != 'i' && rest[0].Kind != 'q' {
		return "", false
	}
	name := strings.ToLower(rest[0].Value)
	rest = rest[1:]
	if mode == "" {
		mode, rest = xuguParseRoutineMode(rest)
	}
	if mode == "" {
		mode = "in"
	}
	def := slices.IndexFunc(rest, func(t sqlsyntax.Token) bool { return t.Is("DEFAULT") || t.Is(":") })
	var defaultExpr string
	if def >= 0 {
		expr := rest[def+1:]
		if rest[def].Is(":") && xuguSignatureStarts(expr, "=") {
			expr = expr[1:]
		}
		if !xuguSignatureStarts(expr, "NULL") || len(expr) != 1 {
			return "", false
		}
		defaultExpr = " default null"
		rest = rest[:def]
	}
	typ := xuguRoutineType(rest)
	return mode + " " + name + " " + typ + defaultExpr, typ != ""
}

func xuguParseRoutineMode(tokens []sqlsyntax.Token) (string, []sqlsyntax.Token) {
	switch {
	case xuguSignatureStarts(tokens, "IN", "OUT"):
		return "inout", tokens[2:]
	case xuguSignatureStarts(tokens, "INOUT"), xuguSignatureStarts(tokens, "OUT"), xuguSignatureStarts(tokens, "IN"):
		return tokens[0].Value, tokens[1:]
	}
	return "", tokens
}

func xuguRoutineType(tokens []sqlsyntax.Token) string {
	var parts []string
	for _, token := range tokens {
		if token.Kind != 'i' && token.Kind != 'n' && !token.Is("(") && !token.Is(")") && !token.Is(",") {
			return ""
		}
		part := token.Value
		switch part {
		case "int":
			part = "integer"
		case "varchar2":
			part = "varchar"
		case "decimal":
			part = "numeric"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

// XuguCompatibilityFunctionName maps a known source function to its target name.
func XuguCompatibilityFunctionName(sourceName string) (string, bool) {
	if strings.EqualFold(sourceName, "get_uuid") {
		return "get_uuid", true
	}
	for _, spec := range builtinCompatibilitySpecs {
		if strings.EqualFold(sourceName, spec.name) {
			return spec.name, true
		}
	}
	return "", false
}

func newXuguFunction(schema, name, parameters, returnType, body string) xuguRoutineSpec {
	return xuguRoutineSpec{name: name, sourceName: name, kind: "function",
		signature: name + "(" + parameters + ")",
		ddl:       xuguRoutineDDL(schema, name, parameters, returnType, body)}
}

func newXuguProcedure(schema, name, sourceName, parameters, body string) xuguRoutineSpec {
	if sourceName == "" {
		sourceName = name
	}
	return xuguRoutineSpec{name: name, sourceName: sourceName, kind: "procedure",
		signature: name + "(" + parameters + ")",
		ddl:       xuguRoutineDDL(schema, name, parameters, "", body)}
}

func xuguRoutineDDL(schema, name, parameters, returnType, body string) string {
	full := dialect.NewXugu().QualifyTable(schema, name) + "(" + parameters + ")"
	header := "CREATE PROCEDURE " + full
	if returnType != "" {
		header = "CREATE FUNCTION " + full + " RETURN " + returnType
	}
	return header + " AUTHID CURRENT_USER AS\n" + body
}

// SQL literals in these templates contain fixed SQL or vetted identifiers.
func xuguRoutineSQLLiteral(value string) string {
	if quoted, err := sqlsyntax.QuoteXuguString(value); err == nil {
		return quoted
	}
	// Keep Unicode text intact and avoid delimiter collisions without varying
	// byte escapes with the server's backslash setting.
	fragments := strings.Split(value, "\\")
	for i, fragment := range fragments {
		fragments[i] = sqlsyntax.QuoteString(fragment)
	}
	return "(" + strings.Join(fragments, "||CHR(92)||") + ")"
}

func (w *XuguWriter) EnsureCompatibilityFunctions(ctx context.Context, names CompatibilityRoutineNames) (*CompatibilityFunctionsReport, error) {
	report := &CompatibilityFunctionsReport{}
	defer report.finish(nil)
	if err := ctx.Err(); err != nil {
		return report, err
	}

	var matched []xuguRoutineSpec
	add := func(inventory []string, specs []xuguRoutineSpec) {
		for _, spec := range specs {
			if hasCompatibilityName(inventory, spec.sourceName) {
				matched = append(matched, spec)
			}
		}
	}
	if slices.ContainsFunc(names.Functions, func(n string) bool {
		_, ok := XuguCompatibilityFunctionName(n)
		return ok
	}) {
		add(names.Functions, xuguCompatibilityFunctions(w.schema))
	}
	if slices.ContainsFunc(compatibilityProcedureSpecs, func(s compatibilityProcedureSpec) bool {
		return hasCompatibilityName(names.Procedures, s.sourceCatalogName())
	}) {
		add(names.Procedures, xuguBaseProcedures(w.schema))
		add(names.Procedures, xuguDemoProcedures(w.schema))
		add(names.Procedures, xuguDemo2Procedures(w.schema))
	}
	if len(matched) == 0 {
		return report, nil
	}
	var sensitive bool
	caseErr := w.db.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&sensitive)
	var errs []error
	for _, spec := range matched {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		item := CompatibilityFunctionResult{Name: spec.name, Kind: spec.kind, Schema: w.schema, Signature: spec.signature, DDL: spec.ddl}
		err := caseErr
		if err == nil {
			err = w.ensureXuguRoutine(ctx, &item, spec, sensitive, names.ReservedRelations)
		}
		if err != nil {
			err = fmt.Errorf("虚谷兼容例程 %s.%s: %w", w.schema, spec.name, err)
			item.Status, item.Error = "failed", err.Error()
			item.DriverError = failure.DriverDiagnostic(err)
			errs = append(errs, err)
		}
		report.Items = append(report.Items, item)
	}
	return report, errors.Join(errs...)
}

const xuguRoutineCatalogSQL = `SELECT s.SCHEMA_NAME,p.PROC_NAME,p.RET_TYPE,p.VALID,p.IS_SYS,p.PIPELINED,TO_CHAR(p.DEFINE)
 FROM ALL_PROCEDURES p JOIN ALL_SCHEMAS s ON s.DB_ID=p.DB_ID AND s.SCHEMA_ID=p.SCHEMA_ID
 WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND LOWER(p.PROC_NAME)=?`

type xuguInvalidRoutineError struct{ error }

func (w *XuguWriter) inspectXuguRoutine(ctx context.Context, spec xuguRoutineSpec, sensitive bool) (string, error) {
	rows, err := w.db.QueryContext(ctx, xuguRoutineCatalogSQL, w.schema, strings.ToLower(spec.name))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var existing string
	for rows.Next() {
		var schema, name string
		var ret, ddl sql.NullString
		var valid, system, pipelined sql.NullBool
		if err := rows.Scan(&schema, &name, &ret, &valid, &system, &pipelined, &ddl); err != nil {
			return "", err
		}
		if schema != w.schema || name != spec.name && (sensitive || !strings.EqualFold(name, spec.name)) {
			continue
		}
		if existing != "" {
			return "", fmt.Errorf("目录中存在多个同名例程，无法确认调用签名")
		}
		matches := !system.Bool && !pipelined.Bool &&
			(ret.Valid && strings.TrimSpace(ret.String) != "") == (spec.kind == "function") &&
			ddl.Valid && xuguRoutineSignaturesMatch(spec.ddl, ddl.String)
		if !valid.Valid || !valid.Bool || !matches {
			err := fmt.Errorf("已有同名例程 %q 的类型、签名或有效状态不兼容或无法核验", name)
			if matches && valid.Valid && !valid.Bool {
				return "", xuguInvalidRoutineError{err}
			}
			return "", err
		}
		existing = ddl.String
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if existing == "" {
		return "", sql.ErrNoRows
	}
	return existing, nil
}

func (w *XuguWriter) ensureXuguRoutine(ctx context.Context, item *CompatibilityFunctionResult, spec xuguRoutineSpec, sensitive bool, reservedRelations []string) error {
	current, err := w.inspectXuguRoutine(ctx, spec, sensitive)
	if err == nil {
		item.Status, item.DDL = "reused", current
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, relation := range reservedRelations {
		if relation == spec.name || !sensitive && strings.EqualFold(relation, spec.name) {
			return fmt.Errorf("目标名称与本次选择的表或视图 %q 冲突", relation)
		}
	}

	// Xugu commits CREATE PROCEDURE/FUNCTION independently of the surrounding
	// transaction. Check the physical catalog after the write.
	if _, err = executeTargetSQL(ctx, w.db, spec.ddl); err != nil {
		var serverErr *xg.ServerError
		if ctx.Err() == nil && errors.As(err, &serverErr) && serverErr.Code == "E9016" {
			if existing, lookupErr := w.inspectXuguRoutine(ctx, spec, sensitive); lookupErr == nil {
				item.Status, item.DDL = "reused", existing
				return nil
			} else if !errors.Is(lookupErr, sql.ErrNoRows) {
				return err
			}
		}
		item.markCreateFailure(ctx, err)
		return err
	}
	if _, err = w.inspectXuguRoutine(ctx, spec, sensitive); err != nil {
		var invalid xuguInvalidRoutineError
		if ctx.Err() == nil && errors.As(err, &invalid) {
			item.Stage = "compile"
		}
		return fmt.Errorf("核验创建后的目标例程失败: %w", err)
	}
	item.Status = "created"
	return nil
}

func xuguSignatureStarts(tokens []sqlsyntax.Token, prefix ...string) bool {
	if len(tokens) < len(prefix) {
		return false
	}
	for i, word := range prefix {
		if !tokens[i].Is(word) {
			return false
		}
	}
	return true
}
