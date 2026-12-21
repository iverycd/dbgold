package source

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/failure"
)

type oracleGaussColumn struct{ table, column string }
type oracleGaussRef struct{ owner, name string }

// GetOracleGaussSequences discovers only the selected tables' INSERT triggers.
// Read the sequence positions after closing the LONG cursors, even with a
// one-connection pool. A shared source sequence still maps to one per column.
func (r *OracleReader) GetOracleGaussSequences(ctx context.Context, tables []string) ([]SequenceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names := slices.Clone(tables)
	slices.Sort(names)
	bindings := make(map[oracleGaussColumn]oracleGaussRef)
	for batch := range slices.Chunk(slices.Compact(names), 500) {
		if err := r.oracleGaussTriggerBatch(ctx, batch, bindings); err != nil {
			return nil, fmt.Errorf("读取 Oracle 自增触发器: %w", err)
		}
	}
	keys := slices.SortedFunc(maps.Keys(bindings), func(a, b oracleGaussColumn) int {
		return cmp.Or(cmp.Compare(a.table, b.table), cmp.Compare(a.column, b.column))
	})
	states := make(map[oracleGaussRef]oracleGaussPosition)
	out := make([]SequenceInfo, 0, len(keys))
	for _, key := range keys {
		ref := bindings[key]
		seq := SequenceInfo{TableName: key.table, ColumnName: key.column, OracleGauss: &OracleGaussSequence{}}
		if ref.name == "" {
			seq.Unsupported = fmt.Sprintf("Oracle 列 %s.%s 对应多个源序列，无法确认自增绑定", key.table, key.column)
		} else {
			seq.OracleGauss.Name = ref.owner + "." + ref.name
			state, ok := states[ref]
			if !ok {
				var err error
				state, err = r.readOracleGaussPosition(ctx, ref)
				if err != nil {
					return nil, fmt.Errorf("读取 Oracle 序列 %s: %w", seq.OracleGauss.Name, err)
				}
				states[ref] = state
			}
			seq.StartValue, seq.OracleGauss.ReadError = state.start, state.readError
			if state.unsupported != "" {
				seq.Unsupported = "Oracle 序列 " + seq.OracleGauss.Name + " " + state.unsupported
			}
		}
		if seq.Unsupported != "" {
			seq.FailureStage = "metadata"
		}
		out = append(out, seq)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *OracleReader) oracleGaussTriggerBatch(ctx context.Context, tables []string, bindings map[oracleGaussColumn]oracleGaussRef) error {
	args := make([]any, len(tables)+1)
	args[0] = r.owner
	binds := make([]string, len(tables))
	for i, name := range tables {
		binds[i] = ":" + strconv.Itoa(i+2)
		args[i+1] = name
	}
	rows, err := r.db.QueryContext(ctx, `SELECT TABLE_NAME, TRIGGER_BODY FROM ALL_TRIGGERS
 WHERE OWNER = :1 AND TABLE_OWNER = OWNER AND STATUS = 'ENABLED'
 AND TRIGGER_TYPE = 'BEFORE EACH ROW' AND TRIGGERING_EVENT LIKE '%INSERT%'
 AND TABLE_NAME IN (`+strings.Join(binds, ",")+")", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		var body sql.NullString
		if err := rows.Scan(&table, &body); err != nil {
			return err
		}
		if _, ok := slices.BinarySearch(tables, table); !ok {
			continue
		}
		oracleGaussSelectBindings(body.String, r.owner, table, bindings)
	}
	return rows.Err()
}

// Skip comments, strings and quoted identifiers outside a SELECT. Capture
// the INTO column together with its sequence, never an earlier :NEW guard.
var oracleGaussSelect = regexp.MustCompile(`(?is)--[^\r\n]*|/\*.*?\*/|'(?:[^']|'')*'|"(?:[^"]|"")*"|\bN?Q'(.)|` +
	`\bSELECT\s+(?:(` + oracleDMIdent + `)\s*\.\s*)?(` + oracleDMIdent + `)\s*\.\s*NEXTVAL\s+INTO\s*:\s*NEW\s*\.\s*(` + oracleDMIdent + `)`)

func oracleGaussSelectBindings(body, owner, table string, bindings map[oracleGaussColumn]oracleGaussRef) {
	for {
		m := oracleGaussSelect.FindStringSubmatchIndex(body)
		if m == nil {
			return
		}
		match := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return body[m[2*i]:m[2*i+1]]
		}
		// Oracle Q'[...]' and equivalent delimiters can contain unescaped quotes.
		if delimiter := match(1); delimiter != "" {
			end := map[string]string{"[": "]", "(": ")", "<": ">", "{": "}"}
			_, body, _ = strings.Cut(body[m[1]:], cmp.Or(end[delimiter], delimiter)+"'")
			continue
		}
		schema, sequence, column := match(2), match(3), match(4)
		body = body[m[1]:]
		if sequence == "" {
			continue
		}
		ref := oracleGaussRef{cmp.Or(oracleDMIdentifier(schema), owner), oracleDMIdentifier(sequence)}
		key := oracleGaussColumn{table, oracleDMIdentifier(column)}
		if old, found := bindings[key]; found && old != ref {
			ref = oracleGaussRef{} // Keep one failed item for conflicting assignments.
		}
		bindings[key] = ref
	}
}

type oracleGaussPosition struct {
	start                  int64
	readError, unsupported string
}

func (r *OracleReader) readOracleGaussPosition(ctx context.Context, ref oracleGaussRef) (oracleGaussPosition, error) {
	// Read text so an out-of-range NUMBER cannot turn into a recoverable
	// driver conversion error. The target retains its existing unit increment.
	var last, step, cycle sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT TO_CHAR(LAST_NUMBER,'TM9'), TO_CHAR(INCREMENT_BY,'TM9'), CYCLE_FLAG
 FROM ALL_SEQUENCES WHERE SEQUENCE_OWNER = :1 AND SEQUENCE_NAME = :2`, ref.owner, ref.name).Scan(&last, &step, &cycle)
	if failure.IsTaskError(err) {
		return oracleGaussPosition{}, err
	}
	if err != nil {
		return oracleGaussPosition{start: 1, readError: err.Error()}, nil
	}
	if increment, ok := new(big.Int).SetString(step.String, 10); !ok || increment.Sign() <= 0 || cycle.String != "N" {
		return oracleGaussPosition{unsupported: "不满足非循环递增条件"}, nil
	}
	if strings.TrimSpace(last.String) == "" {
		return oracleGaussPosition{start: 1, readError: "LAST_NUMBER 为空"}, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(last.String), 10, 64)
	if err != nil {
		return oracleGaussPosition{unsupported: fmt.Sprintf("LAST_NUMBER %q 不是有效的 BIGINT 整数或超出范围", last.String)}, nil
	}
	return oracleGaussPosition{start: max(1, n)}, nil
}
