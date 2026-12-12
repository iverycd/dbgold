package target

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"slices"

	"dbgold/datamigrate/source"
)

// Ownership and DEFAULT dependencies are independent in PostgreSQL. A default
// can point elsewhere even while pg_get_serial_sequence still returns a name.
type pgFamilyBinding struct {
	column, schema, name string
	oid                  int64
	direct, shared       bool
}

type pgFamilyQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (t pgFamilyTarget) bindings(ctx context.Context, q pgFamilyQueryer, table string) ([]pgFamilyBinding, error) {
	identity := t.optional("pg_attribute.attidentity", "a.attidentity IN ('a','d')", "FALSE")
	query := `WITH cols AS (
 SELECT a.attname,a.attrelid,a.attnum,d.oid AS did,pg_get_expr(d.adbin,d.adrelid) AS def,` + identity + ` AS ident
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace
 JOIN @.pg_attribute a ON a.attrelid=c.oid LEFT JOIN @.pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum
 WHERE n.nspname=$1 AND c.relname=$2 AND a.attnum>0 AND NOT a.attisdropped
), links AS (
 SELECT a.attnum,s.oid FROM cols a JOIN @.pg_depend d ON d.refobjid=a.attrelid AND d.refobjsubid=a.attnum
 JOIN @.pg_class s ON s.oid=d.objid AND s.relkind='S'
 WHERE d.refclassid='@.pg_class'::regclass AND d.classid='@.pg_class'::regclass AND d.deptype IN ('a','i')
 UNION
 SELECT a.attnum,s.oid FROM cols a JOIN @.pg_depend d ON d.objid=a.did
 JOIN @.pg_class s ON s.oid=d.refobjid AND s.relkind='S'
 WHERE d.refclassid='@.pg_class'::regclass AND d.classid='@.pg_attrdef'::regclass
)
SELECT a.attname,COALESCE(n.nspname,''),COALESCE(s.relname,''),COALESCE(s.oid,0),
 COALESCE((a.ident AND EXISTS (SELECT 1 FROM @.pg_depend own WHERE own.objid=s.oid AND own.classid='@.pg_class'::regclass
 AND own.refclassid='@.pg_class'::regclass AND own.refobjid=a.attrelid AND own.refobjsubid=a.attnum AND own.deptype='i'))
 OR a.def='nextval('||quote_literal(s.oid::regclass::text)||'::regclass)',FALSE),
 EXISTS(SELECT 1 FROM @.pg_depend d WHERE d.refclassid='@.pg_class'::regclass AND d.refobjid=s.oid
 AND (d.classid<>'@.pg_attrdef'::regclass OR d.objid IS DISTINCT FROM a.did))
 OR EXISTS(SELECT 1 FROM @.pg_depend d WHERE d.classid='@.pg_class'::regclass AND d.objid=s.oid
 AND (d.deptype='e' OR (d.deptype IN ('a','i') AND (d.refobjid<>a.attrelid OR d.refobjsubid<>a.attnum))))
FROM cols a LEFT JOIN links l ON l.attnum=a.attnum LEFT JOIN @.pg_class s ON s.oid=l.oid
LEFT JOIN @.pg_namespace n ON n.oid=s.relnamespace
WHERE s.oid IS NOT NULL OR a.ident OR a.def ILIKE '%nextval(%' ORDER BY a.attnum,s.oid`
	rows, err := q.QueryContext(ctx, t.catalogSQL(query), t.schema, table)
	if err != nil {
		return nil, fmt.Errorf("读取目标表 %s 序列依赖: %w", table, err)
	}
	defer rows.Close()
	var bindings []pgFamilyBinding
	for rows.Next() {
		var b pgFamilyBinding
		if err := rows.Scan(&b.column, &b.schema, &b.name, &b.oid, &b.direct, &b.shared); err != nil {
			return nil, err
		}
		bindings = append(bindings, b)
	}
	return bindings, rows.Err()
}

type pgFamilySequenceState struct {
	last, step, min, max int64
	called, cycle        bool
}

func (t pgFamilyTarget) sequenceState(ctx context.Context, tx *sql.Tx, b pgFamilyBinding) (pgFamilySequenceState, error) {
	var s pgFamilySequenceState
	sequence := qualifiedTriggerIdent(b.schema, b.name)
	q := "SELECT last_value,is_called,increment_by,min_value,max_value,is_cycled FROM " + sequence
	var args []any
	if t.profile.Fields["pg_sequence.seqincrement"] {
		q = "SELECT last_value,is_called,seqincrement,seqmin,seqmax,seqcycle FROM " + sequence + t.catalogSQL(" CROSS JOIN @.pg_sequence WHERE seqrelid=$1")
		args = []any{b.oid}
	}
	err := tx.QueryRowContext(ctx, q, args...).Scan(&s.last, &s.called, &s.step, &s.min, &s.max, &s.cycle)
	return s, err
}

// Work in arbitrary precision even for a BIGINT sequence: adding its step at
// an exhausted endpoint must not wrap around to a value on the other side.
func (s pgFamilySequenceState) advance(extreme *big.Int) (*big.Int, error) {
	if s.step == 0 || s.min >= s.max || s.last < s.min || s.last > s.max || s.cycle {
		return nil, fmt.Errorf("序列状态无效或允许循环，未调整")
	}
	step := big.NewInt(s.step)
	next := big.NewInt(s.last)
	if s.called {
		next.Add(next, step)
	}
	desired := advanceProgression(next, afterExtreme(extreme, step), step)
	if desired.Cmp(big.NewInt(s.min)) < 0 || desired.Cmp(big.NewInt(s.max)) > 0 {
		return nil, fmt.Errorf("序列下一值 %s 超出范围 [%d,%d]，未调整", desired, s.min, s.max)
	}
	if desired.Cmp(next) == 0 {
		return nil, nil
	}
	return desired, nil
}

// AdvancePGFamilySequences only moves a directly bound, exclusive generator
// forward in its own direction. ALTER ... RESTART is transactional. setval
// would survive rollback and could overwrite another session's allocation.
func AdvancePGFamilySequences(ctx context.Context, w Writer, table string) ([]string, error) {
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return nil, err
	}
	bindings, err := t.bindings(ctx, t.db, table)
	if err != nil {
		return nil, err
	}
	var warnings []string
	var safe []pgFamilyBinding
	for _, b := range bindings {
		if !b.direct || b.shared || b.oid == 0 || b.schema != t.schema {
			warnings = append(warnings, fmt.Sprintf("目标列 %s.%s 的序列 %s 共享、跨 Schema 或绑定不明确，未自动调整，请人工核对", table, b.column, b.name))
			continue
		}
		safe = append(safe, b)
	}
	if len(safe) == 0 {
		return warnings, nil
	}

	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return warnings, err
	}
	defer tx.Rollback()
	qualified := qualifiedTriggerIdent(t.schema, table)
	if _, err := executeTargetSQL(ctx, tx, "LOCK TABLE "+qualified+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return warnings, err
	}
	locked, err := t.bindings(ctx, tx, table)
	if err != nil {
		return warnings, err
	}
	if !slices.Equal(locked, bindings) {
		return warnings, fmt.Errorf("目标表 %s 序列绑定已变化，未校准", table)
	}
	for _, b := range safe {
		state, err := t.sequenceState(ctx, tx, b)
		if err != nil {
			return warnings, fmt.Errorf("读取序列 %s 状态: %w", b.name, err)
		}
		if state.cycle {
			warnings = append(warnings, fmt.Sprintf("序列 %s 允许循环，未自动调整，请人工核对", b.name))
			continue
		}
		aggregate := "MAX"
		if state.step < 0 {
			aggregate = "MIN"
		}
		var raw sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT "+aggregate+"("+source.QuotePGIdent(b.column)+") FROM "+qualified).Scan(&raw); err != nil {
			return warnings, err
		}
		if !raw.Valid {
			continue
		}
		extreme, err := repairInteger(raw.String)
		if err != nil {
			return warnings, fmt.Errorf("读取列 %s 的取值边界: %w", b.column, err)
		}
		next, err := state.advance(extreme)
		if err != nil {
			return warnings, fmt.Errorf("序列 %s: %w", b.name, err)
		}
		if next == nil {
			continue
		}
		// Serialize with nextval before reading the final state. NO CYCLE is
		// already true; the command takes a sequence lock without consuming IDs.
		alter := "ALTER SEQUENCE " + qualifiedTriggerIdent(b.schema, b.name)
		if _, err := executeTargetSQL(ctx, tx, alter+" NO CYCLE"); err != nil {
			return warnings, err
		}
		current, err := t.sequenceState(ctx, tx, b)
		if err != nil {
			return warnings, err
		}
		if current.step != state.step || current.min != state.min || current.max != state.max {
			return warnings, fmt.Errorf("序列 %s 参数已变化，未校准", b.name)
		}
		next, err = current.advance(extreme)
		if err != nil {
			return warnings, fmt.Errorf("序列 %s: %w", b.name, err)
		}
		if next != nil {
			if _, err := executeTargetSQL(ctx, tx, alter+" RESTART WITH "+next.String()); err != nil {
				return warnings, err
			}
		}
	}
	return warnings, commitTargetWrite(tx)
}

// PGFamilyReuseSequence never consumes or changes a sequence. A matching
// last_value alone is insufficient: is_called and the complete generator
// definition jointly determine the next value and all later allocations.
func PGFamilyReuseSequence(ctx context.Context, w Writer, s source.PGSequence, name string) (bool, error) {
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return false, err
	}
	tx, err := t.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	q := `SELECT c.relkind,c.oid,
 EXISTS (SELECT 1 FROM @.pg_depend d WHERE d.classid='@.pg_class'::regclass AND d.objid=c.oid AND d.deptype IN ('i','a','e'))
 OR EXISTS (SELECT 1 FROM @.pg_depend d WHERE d.refclassid='@.pg_class'::regclass AND d.refobjid=c.oid AND d.classid<>'@.pg_attrdef'::regclass)
 FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2`
	var kind string
	var oid int64
	var protected bool
	err = tx.QueryRowContext(ctx, t.catalogSQL(q), t.schema, name).Scan(&kind, &oid, &protected)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if kind != "S" || protected {
		return false, fmt.Errorf("目标同名对象 %s 不是可独立复用的序列，未覆盖", name)
	}
	sequence := qualifiedTriggerIdent(t.schema, name)
	var args []any
	q = "SELECT start_value,'bigint',increment_by,min_value,max_value,is_cycled,cache_value,last_value,is_called FROM " + sequence
	if t.profile.Fields["pg_sequence.seqincrement"] {
		typ := t.optional("pg_sequence.seqtypid", "format_type(seqtypid,NULL)", "'bigint'")
		q = "SELECT seqstart," + typ + ",seqincrement,seqmin,seqmax,seqcycle,seqcache,last_value,is_called FROM " + sequence + t.catalogSQL(" CROSS JOIN @.pg_sequence WHERE seqrelid=$1")
		args = []any{oid}
	}
	var got source.PGSequence
	err = tx.QueryRowContext(ctx, q, args...).Scan(&got.OriginalStart, &got.DataType, &got.Increment, &got.Min, &got.Max, &got.Cycle, &got.Cache, &got.LastValue, &got.IsCalled)
	if err != nil {
		return false, fmt.Errorf("核验目标序列 %s: %w", name, err)
	}
	if got.OriginalStart != s.OriginalStart || got.DataType != s.DataType || got.Increment != s.Increment || got.Min != s.Min || got.Max != s.Max || got.Cycle != s.Cycle || got.Cache != s.Cache || got.LastValue != s.LastValue || got.IsCalled != s.IsCalled {
		return false, fmt.Errorf("目标序列 %s 定义或状态不一致，保留原序列和进度", name)
	}
	q = `SELECT n.nspname,c.relname,a.attname FROM @.pg_depend d
 JOIN @.pg_attrdef ad ON ad.oid=d.objid JOIN @.pg_class c ON c.oid=ad.adrelid
 JOIN @.pg_namespace n ON n.oid=c.relnamespace JOIN @.pg_attribute a ON a.attrelid=c.oid AND a.attnum=ad.adnum
 WHERE d.classid='@.pg_attrdef'::regclass AND d.refclassid='@.pg_class'::regclass AND d.refobjid=$1`
	rows, err := tx.QueryContext(ctx, t.catalogSQL(q), oid)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, table, column string
		if err := rows.Scan(&schema, &table, &column); err != nil {
			return false, err
		}
		if schema != t.schema || !slices.ContainsFunc(s.Bindings, func(b source.PGSequenceBinding) bool {
			return (b.Schema == s.Schema || b.Schema == t.schema) && b.TableName == table && b.ColumnName == column
		}) {
			return false, fmt.Errorf("目标序列 %s 正被其他列 %s.%s.%s 使用，未覆盖", name, schema, table, column)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return true, nil
}
