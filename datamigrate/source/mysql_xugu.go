package source

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
)

// NewMySQLForXugu retains byte values and exact temporal text, including invalid
// MySQL dates that a target column cannot store.
func NewMySQLForXugu(dsn, database string, pool ConnPoolConfig) (*MySQLReader, error) {
	r, err := newMySQLRawReader(dsn, database, pool, true)
	if err == nil {
		r.xuguTarget = true
	}
	return r, err
}

func (r *MySQLReader) rawMySQLValues() bool { return r.oracleTarget || r.xuguTarget }

// MySQLXuguEnumOrdinal keeps the invalid ENUM ordinal 0 distinct from a
// declared empty label until the writer can check it against the declaration.
type MySQLXuguEnumOrdinal int64

type mysqlXuguReadPlan struct {
	projection  string
	enumIndexes []int
	columnCount int
}

func newMySQLXuguReadPlan(info *TableDDLInfo) mysqlXuguReadPlan {
	plan := mysqlXuguReadPlan{projection: "*", columnCount: len(info.Columns)}
	columns := make([]string, len(info.Columns))
	for i, c := range info.Columns {
		ident := mysqlOracleIdent(c.Name)
		columns[i] = ident
		if strings.EqualFold(c.DataType, "enum") {
			columns[i] = "(" + ident + " + 0) AS " + ident
			plan.enumIndexes = append(plan.enumIndexes, i)
		}
	}
	if len(plan.enumIndexes) > 0 {
		plan.projection = strings.Join(columns, ", ")
	}
	return plan
}

// PrepareMySQLXuguRead reuses the inspected table definition for every page
// and stream belonging to the current migration.
func (r *MySQLReader) PrepareMySQLXuguRead(info *TableDDLInfo) {
	if r.xuguTarget && info != nil {
		r.xuguReadPlans.Store(info.TableName, newMySQLXuguReadPlan(info))
	}
}

func (r *MySQLReader) mysqlCopyReadPlan(ctx context.Context, table string) (mysqlXuguReadPlan, error) {
	if !r.xuguTarget {
		return mysqlXuguReadPlan{projection: "*"}, nil
	}
	if plan, ok := r.xuguReadPlans.Load(table); ok {
		return plan.(mysqlXuguReadPlan), nil
	}
	info, err := r.oracleTableInfo(ctx, table)
	if err != nil {
		return mysqlXuguReadPlan{}, err
	}
	plan, _ := r.xuguReadPlans.LoadOrStore(table, newMySQLXuguReadPlan(info))
	return plan.(mysqlXuguReadPlan), nil
}

func (p mysqlXuguReadPlan) decodeEnums(columns []string, rows [][]interface{}) error {
	if len(p.enumIndexes) == 0 {
		return nil
	}
	if len(columns) != p.columnCount {
		return fmt.Errorf("MySQL 表的读取列数与虚谷迁移计划不一致")
	}
	for _, index := range p.enumIndexes {
		for _, row := range rows {
			var ordinal sql.NullInt64
			if err := ordinal.Scan(row[index]); err != nil {
				return fmt.Errorf("读取 MySQL 列 %s 的 ENUM 序号: %w", columns[index], err)
			}
			if ordinal.Valid {
				row[index] = MySQLXuguEnumOrdinal(ordinal.Int64)
			}
		}
	}
	return nil
}

func (p mysqlXuguReadPlan) setEnumTypes(types []string) {
	for _, index := range p.enumIndexes {
		types[index] = "ENUM"
	}
}

func (p mysqlXuguReadPlan) decodeStream(consume func([]string, []string, [][]interface{}) error) func([]string, []string, [][]interface{}) error {
	if len(p.enumIndexes) == 0 || consume == nil {
		return consume
	}
	var enumTypes []string
	return func(columns, types []string, rows [][]interface{}) error {
		if err := p.decodeEnums(columns, rows); err != nil {
			return err
		}
		if enumTypes == nil {
			enumTypes = slices.Clone(types)
			p.setEnumTypes(enumTypes)
		}
		return consume(columns, enumTypes, rows)
	}
}

func (r *MySQLReader) xuguTableInfo(ctx context.Context, table string) (*TableDDLInfo, error) {
	info, err := r.oracleTableInfo(ctx, table)
	if err != nil {
		return nil, err
	}
	for i := range info.Columns {
		c := &info.Columns[i]
		if !strings.Contains(strings.ToLower(c.Extra), "auto_increment") {
			continue
		}
		identity, err := r.xuguIdentityMetadata(ctx, table, c.Name)
		if err != nil {
			return nil, fmt.Errorf("检查 %s.%s 的 AUTO_INCREMENT 定义: %w", table, c.Name, err)
		}
		c.XuguIdentityNext = identity.next
		c.XuguIdentityUnique = identity.unique
		c.XuguIdentityPrimaryKey = identity.primaryKey
	}
	return info, nil
}

type mysqlXuguIdentity struct {
	next       string
	unique     bool
	primaryKey bool
}

// MySQL 8 may serve information_schema.TABLES.AUTO_INCREMENT from its
// statistics cache. SHOW CREATE TABLE carries the live allocator option.
func (r *MySQLReader) xuguIdentityMetadata(ctx context.Context, table, column string) (mysqlXuguIdentity, error) {
	return r.mysqlIdentityMetadata(ctx, table, column, "")
}

func (r *MySQLReader) mysqlIdentityMetadata(ctx context.Context, table, column, ddl string) (mysqlXuguIdentity, error) {
	var step, offset uint64
	if err := r.queryRowContext(ctx, "SELECT @@SESSION.auto_increment_increment, @@SESSION.auto_increment_offset").Scan(&step, &offset); err != nil {
		return mysqlXuguIdentity{}, err
	}
	if step != 1 || offset != 1 {
		return mysqlXuguIdentity{}, fmt.Errorf("源自增步长 %d、偏移 %d 无法按目标默认步长续号", step, offset)
	}
	if ddl == "" {
		var err error
		ddl, err = r.GetTableSourceDDL(ctx, table)
		if err != nil {
			return mysqlXuguIdentity{}, err
		}
	}
	stmt, err := parser.New().ParseOneStmt(ddl, "utf8mb4", "utf8mb4_bin")
	if err != nil {
		return mysqlXuguIdentity{}, fmt.Errorf("解析 SHOW CREATE TABLE: %w", err)
	}
	create, ok := stmt.(*ast.CreateTableStmt)
	if !ok {
		return mysqlXuguIdentity{}, fmt.Errorf("SHOW CREATE TABLE 未返回建表定义")
	}
	seed, engine := "1", ""
	for _, opt := range create.Options {
		switch opt.Tp {
		case ast.TableOptionAutoIncrement:
			seed = strconv.FormatUint(opt.UintValue, 10)
		case ast.TableOptionEngine:
			engine = opt.StrValue
		}
	}
	leading, unique, primaryKey := xuguIdentityKeys(create, column)
	if strings.EqualFold(engine, "MyISAM") && !leading {
		return mysqlXuguIdentity{}, fmt.Errorf("MyISAM 复合索引按键前缀分别自增，无法映射为表级自增列")
	}
	return mysqlXuguIdentity{next: seed, unique: unique, primaryKey: primaryKey}, nil
}

func xuguIdentityKeys(create *ast.CreateTableStmt, column string) (leading, unique, primaryKey bool) {
	for _, col := range create.Cols {
		if !strings.EqualFold(col.Name.Name.O, column) {
			continue
		}
		for _, option := range col.Options {
			switch option.Tp {
			case ast.ColumnOptionPrimaryKey:
				return true, true, true
			case ast.ColumnOptionUniqKey:
				leading, unique = true, true
			}
		}
	}
	for _, key := range create.Constraints {
		if len(key.Keys) == 0 || key.Keys[0].Column == nil || !strings.EqualFold(key.Keys[0].Column.Name.O, column) {
			continue
		}
		switch key.Tp {
		case ast.ConstraintPrimaryKey:
			if len(key.Keys) == 1 {
				return true, true, true
			}
			leading = true
		case ast.ConstraintUniq, ast.ConstraintUniqKey, ast.ConstraintUniqIndex:
			if len(key.Keys) == 1 {
				unique = true
			}
			leading = true
		case ast.ConstraintIndex, ast.ConstraintKey:
			leading = true
		}
	}
	return leading, unique, false
}

// MySQLXuguNumericLimit describes the mapped range to check on the original MySQL column.
type MySQLXuguNumericLimit struct {
	Column         string
	SourceType     string
	TargetType     string
	IntegerDigits  int64
	UnsignedBigInt bool
}

func (l MySQLXuguNumericLimit) String() string {
	if l.UnsignedBigInt {
		return fmt.Sprintf("%s → %s，最大值 %d", l.SourceType, l.TargetType, int64(math.MaxInt64))
	}
	return fmt.Sprintf("%s → %s，整数部分最多 %d 位", l.SourceType, l.TargetType, l.IntegerDigits)
}

// ValidateMySQLXuguNumericData detects overflow in one scan without reading row values into Go.
func (r *MySQLReader) ValidateMySQLXuguNumericData(ctx context.Context, table string, limits []MySQLXuguNumericLimit) error {
	if len(limits) == 0 {
		return nil
	}
	checks := make([]string, len(limits))
	overflow := make([]bool, len(limits))
	results := make([]any, len(limits))
	var args []any
	for i, limit := range limits {
		column := mysqlOracleIdent(limit.Column)
		var condition string
		if limit.UnsignedBigInt {
			condition = column + " > CAST(? AS UNSIGNED)"
			args = append(args, int64(math.MaxInt64))
		} else {
			// A non-exponent numeric literal keeps both sides of the comparison exact.
			boundary := "1" + strings.Repeat("0", int(limit.IntegerDigits))
			condition = column + " <= -" + boundary + " OR " + column + " >= " + boundary
		}
		checks[i] = "COALESCE(MAX(" + condition + "),0)"
		results[i] = &overflow[i]
	}
	qualified := mysqlOracleIdent(r.dbName) + "." + mysqlOracleIdent(table)
	query := "SELECT " + strings.Join(checks, ", ") + " FROM " + qualified
	if err := r.queryRowContext(ctx, query, args...).Scan(results...); err != nil {
		return fmt.Errorf("检查表 %s 的数字列范围: %w", table, err)
	}
	var violations []string
	for i, limit := range limits {
		if overflow[i] {
			violations = append(violations, fmt.Sprintf("列 %s（%s）", limit.Column, limit))
		}
	}
	if len(violations) > 0 {
		return fmt.Errorf("表 %s 存在超出虚谷目标范围的源数据：%s", table, strings.Join(violations, "、"))
	}
	return nil
}

// NeedsMySQLXuguIdentityProbe reports whether the source keys allow duplicates
// in a column that would acquire a unique constraint from XuGu IDENTITY.
func (c ColumnInfo) NeedsMySQLXuguIdentityProbe() bool {
	return c.XuguIdentityNext != "" && !c.XuguIdentityUnique && !c.XuguIdentityPrimaryKey
}

// MySQLXuguDuplicateIdentityColumns finds AUTO_INCREMENT columns whose historical
// values cannot satisfy the unique constraint that XuGu adds to IDENTITY.
func (r *MySQLReader) MySQLXuguDuplicateIdentityColumns(ctx context.Context, info *TableDDLInfo) ([]string, error) {
	table := mysqlOracleIdent(r.dbName) + "." + mysqlOracleIdent(info.TableName)
	var columns []string
	for _, c := range info.Columns {
		if !c.NeedsMySQLXuguIdentityProbe() {
			continue
		}
		column := mysqlOracleIdent(c.Name)
		var duplicates bool
		query := "SELECT EXISTS(SELECT 1 FROM " + table + " GROUP BY " + column + " HAVING COUNT(*) > 1)"
		if err := r.queryRowContext(ctx, query).Scan(&duplicates); err != nil {
			return nil, fmt.Errorf("检查 %s.%s 自增列的历史重复值: %w", info.TableName, c.Name, err)
		}
		if duplicates {
			columns = append(columns, c.Name)
		}
	}
	return columns, nil
}
