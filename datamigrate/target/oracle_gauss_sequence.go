package target

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
)

// The sequence may be absent, partially installed, or already bound. Check
// ownership independently from the column default. Reject dependencies on
// other columns, including references from defaults without OWNED BY. The
// sequence's own internal row type on older kernels is not a second consumer.
// Compare complete text names and reject a generated identifier that would
// be silently shortened when converted to the target's catalog name type.
const oracleGaussColumnSQL = `SELECT pg_catalog.format_type(a.atttypid,a.atttypmod), s.relkind,
 pg_catalog.pg_get_serial_sequence($5::text,$3::text)::regclass::oid=COALESCE(s.oid,0::oid),
 pg_catalog.pg_get_expr(ad.adbin,ad.adrelid),
 'nextval('||pg_catalog.quote_literal(s.oid::regclass::text)||'::regclass)',
 NOT EXISTS (
   SELECT 1 FROM pg_catalog.pg_depend d
   WHERE d.classid='pg_catalog.pg_class'::regclass AND d.objid=s.oid
   AND (d.deptype IN ('e','i') OR d.deptype='a' AND
     (d.refclassid<>'pg_catalog.pg_class'::regclass OR d.refobjid<>t.oid OR d.refobjsubid<>a.attnum))
 ) AND NOT EXISTS (
   SELECT 1 FROM pg_catalog.pg_depend d
   WHERE d.refclassid='pg_catalog.pg_class'::regclass AND d.refobjid=s.oid
   AND NOT (d.classid='pg_catalog.pg_type'::regclass AND d.objid=s.reltype AND d.deptype='i')
   AND (d.classid<>'pg_catalog.pg_attrdef'::regclass OR d.objid IS DISTINCT FROM ad.oid)
 )
 FROM pg_catalog.pg_namespace n
 JOIN pg_catalog.pg_class t ON t.relnamespace=n.oid AND t.relname=$2::text
 JOIN pg_catalog.pg_attribute a ON a.attrelid=t.oid AND a.attname=$3::text AND a.attnum>0 AND NOT a.attisdropped
 LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid=t.oid AND ad.adnum=a.attnum
 LEFT JOIN pg_catalog.pg_class s ON s.relnamespace=n.oid AND s.relname=$4::text
 WHERE n.nspname=$1::text AND t.relkind IN ('r','p') AND $4::text::name::text=$4::text`

type oracleGaussColumn struct {
	schema        string
	exists, bound bool
	limit         int64
}

func (w *GaussDBWriter) oracleGaussColumn(ctx context.Context, seq source.SequenceInfo) (oracleGaussColumn, error) {
	var col oracleGaussColumn
	if seq.OracleGauss == nil || seq.TableName == "" || seq.ColumnName == "" {
		return col, fmt.Errorf("缺少 Oracle 自增列的目标映射")
	}
	if seq.Unsupported != "" {
		return col, fmt.Errorf("%s", seq.Unsupported)
	}
	// ResolveRepairSchema caches its result. Keep a search_path lookup
	// private to this operation and leave the writer configuration unchanged.
	schema, err := ResolveRepairSchema(ctx, &GaussDBWriter{db: w.db, schema: w.schema})
	if err != nil {
		return col, err
	}
	name := dialect.SequenceName(w.dia, seq)
	table := w.dia.QualifyTable(schema, seq.TableName)
	var typ string
	var kind, actual, expected sql.NullString
	var owned sql.NullBool
	var reusable bool
	if err := w.db.QueryRowContext(ctx, oracleGaussColumnSQL, schema, seq.TableName, seq.ColumnName, name, table).
		Scan(&typ, &kind, &owned, &actual, &expected, &reusable); err != nil {
		if err == sql.ErrNoRows {
			return col, fmt.Errorf("目标列 %s.%s 不存在或序列名 %s 超出标识符长度限制: %w", table, seq.ColumnName, name, err)
		}
		return col, fmt.Errorf("核验目标列 %s.%s 与序列 %s: %w", table, seq.ColumnName, name, err)
	}
	if kind.Valid && kind.String != "S" {
		return col, fmt.Errorf("同名对象 %s.%s 不是序列，拒绝复用", schema, name)
	}
	if !reusable {
		return col, fmt.Errorf("序列 %s.%s 已归属其他对象或被共享，拒绝复用", schema, name)
	}
	direct := expected.Valid && actual.Valid && actual.String == expected.String
	if owned.Valid && !owned.Bool || !direct && actual.Valid && (owned.Bool || strings.Contains(strings.ToLower(actual.String), "nextval")) {
		return col, fmt.Errorf("目标列 %s.%s 的所属序列或 DEFAULT 与 %s 不一致", table, seq.ColumnName, name)
	}
	col.schema = schema
	col.exists = kind.Valid
	col.bound = col.exists && owned.Bool && direct
	col.limit, err = oracleGaussColumnLimit(typ)
	return col, err
}

var oracleGaussNumeric = regexp.MustCompile(`^(?:numeric|decimal|number)\(([0-9]+)(?:,\s*([0-9]+))?\)$`)

func oracleGaussColumnLimit(typ string) (int64, error) {
	typ = strings.ToLower(strings.TrimSpace(typ))
	switch typ {
	case "smallint", "int2":
		return math.MaxInt16, nil
	case "integer", "int", "int4":
		return math.MaxInt32, nil
	case "bigint", "int8", "decimal", "numeric", "number":
		return math.MaxInt64, nil
	}
	if m := oracleGaussNumeric.FindStringSubmatch(typ); m != nil {
		precision, err := strconv.Atoi(m[1])
		scale := 0
		if err == nil && m[2] != "" {
			scale, err = strconv.Atoi(m[2])
		}
		if err == nil && precision > scale {
			digits := precision - scale
			if digits >= 19 {
				return math.MaxInt64, nil
			}
			return strconv.ParseInt(strings.Repeat("9", digits), 10, 64)
		}
	}
	return 0, fmt.Errorf("无法确认目标列类型 %s 的自增整数范围", typ)
}

func (w *GaussDBWriter) oracleGaussStart(ctx context.Context, seq source.SequenceInfo, col oracleGaussColumn) (int64, error) {
	q := "SELECT MAX(" + w.dia.QuoteIdent(seq.ColumnName) + ") FROM " + w.dia.QualifyTable(col.schema, seq.TableName)
	var value sql.NullString
	if err := w.db.QueryRowContext(ctx, q).Scan(&value); err != nil {
		return 0, fmt.Errorf("读取 GaussDB 目标列 %s.%s 最大值: %w", seq.TableName, seq.ColumnName, err)
	}
	limit, start := col.limit, max(1, seq.StartValue)
	if value.Valid {
		// NUMERIC can return trailing fractional zeros. Do not round IDs
		// through float64 or overflow before comparing MAX+1 to the limit.
		whole, fraction, _ := strings.Cut(strings.TrimSpace(value.String), ".")
		n, err := repairInteger(whole)
		if err != nil || strings.Trim(fraction, "0") != "" {
			return 0, fmt.Errorf("目标列最大值 %q 不是有效整数", value.String)
		}
		if n.Cmp(big.NewInt(limit)) >= 0 {
			return 0, fmt.Errorf("目标列最大值 %s 加一超出自增上限 %d", n, limit)
		}
		if n.Sign() > 0 {
			start = max(start, n.Int64()+1)
		}
	}
	if start > limit {
		return 0, fmt.Errorf("序列下一值 %d 超出目标列上限 %d", start, limit)
	}
	return start, nil
}

const oracleGaussGlobalSQL = `SELECT last_value,is_called FROM pg_catalog.get_global_last_value_from_gtm($1::regclass)`

func (w *GaussDBWriter) oracleGaussState(ctx context.Context, schema string, seq source.SequenceInfo) (pgFamilySequenceState, error) {
	var s pgFamilySequenceState
	qualified := w.dia.QualifyTable(schema, dialect.SequenceName(w.dia, seq))
	// A coordinator's local last_value can lag behind the GTM. Use the
	// local relation only for the definition in a distributed deployment.
	if seq.OracleGauss.Distributed {
		if err := w.db.QueryRowContext(ctx, "SELECT increment_by,min_value,max_value,is_cycled FROM "+qualified).
			Scan(&s.step, &s.min, &s.max, &s.cycle); err != nil {
			return s, fmt.Errorf("读取目标序列 %s 定义: %w", qualified, err)
		}
		if err := w.db.QueryRowContext(ctx, oracleGaussGlobalSQL, qualified).Scan(&s.last, &s.called); err != nil {
			return s, fmt.Errorf("无法核实分布式序列 %s 的 GTM 全局进度: %w", qualified, err)
		}
	} else if err := w.db.QueryRowContext(ctx, "SELECT last_value,is_called,increment_by,min_value,max_value,is_cycled FROM "+qualified).
		Scan(&s.last, &s.called, &s.step, &s.min, &s.max, &s.cycle); err != nil {
		return s, fmt.Errorf("读取目标序列 %s 状态: %w", qualified, err)
	}
	if s.step <= 0 || s.cycle || s.min >= s.max || s.last < s.min || s.last > s.max {
		return s, fmt.Errorf("目标序列 %s 不是有效的非循环递增序列", qualified)
	}
	return s, nil
}

func oracleGaussSetval(schema, seqName string, next int64) string {
	qualified := dialect.NewPostgres("gaussdb").QualifyTable(schema, seqName)
	return fmt.Sprintf("SELECT setval(%s::regclass, %d, false)", repairLiteral(qualified), next)
}

// PrepareOracleGaussSequence reads the copied table and never consumes a
// sequence value. Keep the original source floor in seq for later retries.
func (w *GaussDBWriter) PrepareOracleGaussSequence(ctx context.Context, seq source.SequenceInfo, owner string) ([]dialect.Statement, int64, error) {
	col, err := w.oracleGaussColumn(ctx, seq)
	if err != nil {
		return nil, 0, err
	}
	return w.prepareOracleGaussSequence(ctx, seq, owner, col)
}

func (w *GaussDBWriter) prepareOracleGaussSequence(ctx context.Context, seq source.SequenceInfo, owner string, col oracleGaussColumn) ([]dialect.Statement, int64, error) {
	start, err := w.oracleGaussStart(ctx, seq, col)
	if err != nil {
		return nil, 0, err
	}
	seq.StartValue = start
	ss := w.dia.SequenceStatements(col.schema, seq, owner)
	if !col.exists {
		return ss, start, nil
	}
	s, err := w.oracleGaussState(ctx, col.schema, seq)
	if err != nil {
		return nil, 0, err
	}
	ss = ss[1:] // Reuse without CREATE, DROP, or a reset to the source position.
	next := big.NewInt(s.last)
	step := big.NewInt(s.step)
	if s.called {
		next.Add(next, step)
	}
	desired := advanceProgression(next, big.NewInt(start), step)
	if desired.Cmp(big.NewInt(min(s.max, col.limit))) > 0 {
		return nil, 0, fmt.Errorf("序列下一值 %s 超出目标序列或列上限 %d", desired, min(s.max, col.limit))
	}
	if desired.Cmp(next) > 0 {
		ss = append(ss, dialect.Statement{SQL: oracleGaussSetval(col.schema, dialect.SequenceName(w.dia, seq), desired.Int64())})
	}
	return ss, desired.Int64(), nil
}

// ExecuteOracleGaussSequence accepts the prepared statements or the remaining
// steps of an interrupted installation. The target must be quiescent, including
// sessions that may have cached sequence values before migration.
func (w *GaussDBWriter) ExecuteOracleGaussSequence(ctx context.Context, seq source.SequenceInfo, ss []dialect.Statement) error {
	var advance string
	if n := len(ss); n > 0 && strings.HasPrefix(ss[n-1].SQL, "SELECT setval(") {
		advance, ss = ss[n-1].SQL, ss[:n-1]
	}
	for _, statement := range ss {
		if _, err := execObserved(ctx, w.db, statement.SQL); err != nil {
			return fmt.Errorf("安装 GaussDB 自增序列失败: %w", err)
		}
	}
	col, err := w.oracleGaussColumn(ctx, seq)
	if err != nil {
		return fmt.Errorf("核验 GaussDB 自增绑定失败: %w", err)
	}
	if !col.bound {
		return fmt.Errorf("核验 GaussDB 自增绑定失败：%s.%s 缺少预期的列默认值或 OWNED BY", seq.TableName, seq.ColumnName)
	}
	if advance == "" {
		return nil
	}
	// setval survives a rollback. Recheck the live floor and progression just
	// before it, so a stale repair step cannot reset an already advanced sequence.
	fresh, next, err := w.prepareOracleGaussSequence(ctx, seq, "", col)
	if err != nil {
		return fmt.Errorf("推进 GaussDB 序列前核验失败: %w", err)
	}
	if fresh[len(fresh)-1].SQL != advance {
		return fmt.Errorf("目标序列或数据已变化，拒绝执行过期的自增校准步骤")
	}
	if _, err := execObserved(ctx, w.db, advance); err != nil {
		return fmt.Errorf("推进 GaussDB 序列失败: %w", err)
	}
	state, err := w.oracleGaussState(ctx, col.schema, seq)
	if err != nil {
		return fmt.Errorf("推进 GaussDB 序列后核验失败: %w", err)
	}
	if state.last != next || state.called {
		return fmt.Errorf("推进 GaussDB 序列后核验失败：预期下一值 %d，实际 last_value=%d, is_called=%t", next, state.last, state.called)
	}
	return nil
}
