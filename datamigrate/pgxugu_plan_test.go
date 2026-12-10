package datamigrate

import (
	"context"
	"math"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type pgXuguSourceProbe struct {
	source.Reader
	rows                       [][]any
	duplicate, hasNull         bool
	checkedUnique, checkedNull bool
	max                        *int64
}

func (r *pgXuguSourceProbe) StreamPGMySQLNumericRows(_ context.Context, _ string, columns []string, _ int, f func([]string, []string, [][]any) error) error {
	return f(columns, nil, r.rows)
}
func (r *pgXuguSourceProbe) PGXuguIdentityData(_ context.Context, _, _ string, unique, nullable bool) (*int64, bool, bool, error) {
	r.checkedUnique, r.checkedNull = unique, nullable
	return r.max, unique && r.duplicate, nullable && r.hasNull, nil
}
func (r *pgXuguSourceProbe) DBType() string { return "postgres" }

func TestPGXuguPartialUniqueIndex(t *testing.T) {
	index := func(predicate string) source.IndexInfo {
		return source.IndexInfo{TableName: "Orders", IndexName: "UK", Method: "btree", IsUnique: true, Columns: []string{"BatchGuid", "ProvinceCode"},
			Definition: `CREATE UNIQUE INDEX "UK" ON "Orders" USING btree ("BatchGuid", "ProvinceCode") WHERE ` + predicate,
			PG:         &source.PGIndexMetadata{KeyCount: 2, Options: []int{0, 0}, Immediate: true, Valid: true, Predicate: predicate}}
	}
	m := &Migrator{cfg: Config{TargetDBType: "xugu", LowerCaseNames: true}, reader: &pgXuguSourceProbe{}, writer: &partialMigrationWriter{kind: "xugu"}}
	for _, tc := range []struct {
		predicate string
		kingbase  bool
		accepted  bool
	}{
		{`(("BatchGuid" IS NOT NULL))`, false, true},
		{"(BatchGuid IS NOT NULL)", true, true},
		{"(BatchGuid IS NOT NULL)", false, false},
		{`"ProvinceCode" IS NOT NULL`, false, false},
		{`"BatchGuid" IS NULL`, false, false},
		{`"BatchGuid" IS NOT NULL AND "ProvinceCode" <> 'X'`, false, false},
		{`lower("BatchGuid") IS NOT NULL`, false, false},
	} {
		src := index(tc.predicate)
		preparePGXuguIndex(&src, tc.kingbase)
		require.Equal(t, tc.accepted, src.PGXuguNullFilteredUnique, tc.predicate)
		dst := m.targetPostIndex(t.Context(), src)
		stmts := dialect.NewXugu().IndexStatements("Dst", dst)
		if tc.accepted {
			require.Empty(t, src.Unsupported)
			require.Len(t, stmts, 1)
			require.Equal(t, `CREATE UNIQUE INDEX "orders_uk" ON "Dst"."orders" ("batchguid", "provincecode")`, stmts[0].SQL)
			require.Equal(t, tc.predicate, src.PG.Predicate)
			require.Equal(t, "BatchGuid", src.Columns[0])
		} else {
			require.NotEmpty(t, src.Unsupported)
			require.Empty(t, stmts)
		}
	}
	for desc, change := range map[string]func(*source.IndexInfo){
		"ordinary":           func(i *source.IndexInfo) { i.IsUnique = false },
		"primary":            func(i *source.IndexInfo) { i.IsPrimary = true },
		"nulls not distinct": func(i *source.IndexInfo) { i.PG.NullsNotDistinct = true },
		"expression":         func(i *source.IndexInfo) { i.PG.Expressions = "lower(name)" },
		"include":            func(i *source.IndexInfo) { i.PG.KeyCount = 1 },
		"collation":          func(i *source.IndexInfo) { i.PG.NonDefaultCollation = true },
		"operator class":     func(i *source.IndexInfo) { i.PG.NonDefaultOpClass = true },
		"deferred":           func(i *source.IndexInfo) { i.PG.Deferrable = true },
		"invalid":            func(i *source.IndexInfo) { i.PG.Valid = false },
		"non-btree":          func(i *source.IndexInfo) { i.Method = "hash" },
		"null ordering":      func(i *source.IndexInfo) { i.PG.Options[0] = 2 },
		"catalog error":      func(i *source.IndexInfo) { i.Unsupported = "catalog failure" },
	} {
		src := index(`"BatchGuid" IS NOT NULL`)
		change(&src)
		preparePGXuguIndex(&src, false)
		require.False(t, src.PGXuguNullFilteredUnique, desc)
		require.NotEmpty(t, src.Unsupported, desc)
		require.Empty(t, dialect.NewXugu().IndexStatements("Dst", src), desc)
	}
}

type pgXuguPlanTarget struct{ target.Writer }

func (pgXuguPlanTarget) PGXuguNumericTargets(context.Context, string) (map[string]source.ColumnInfo, error) {
	return map[string]source.ColumnInfo{"n": {Precision: 5, Scale: 2}}, nil
}

func TestPGXuguNumericPlanning(t *testing.T) {
	defaultValue := "'123456789012345678901'::numeric"
	nullDefault := "((NULL::numeric))"
	for _, tc := range []struct {
		name                     string
		precision, scale         int64
		defaultLiteral           *string
		values                   [][]any
		append                   bool
		wantPrecision, wantScale int64
		bad                      bool
	}{
		{name: "separate maxima", defaultLiteral: &defaultValue, values: [][]any{{".0007000"}}, wantPrecision: 25, wantScale: 4},
		{name: "NULL default and empty table", defaultLiteral: &nullDefault, wantPrecision: 38, wantScale: 6},
		{name: "NULL default with data", defaultLiteral: &nullDefault, values: [][]any{{"12.345"}}, wantPrecision: 5, wantScale: 3},
		{name: "empty", precision: 52, values: [][]any{{nil}}, wantPrecision: 38, wantScale: 6},
		{name: "overprecision", precision: 50, scale: 4, values: [][]any{{"100.01"}}, wantPrecision: 5, wantScale: 2},
		{name: "append exact", append: true, values: [][]any{{"999.9900"}}, wantPrecision: 5, wantScale: 2},
		{name: "append excess fraction", append: true, values: [][]any{{"1.001"}}, bad: true},
		{name: "append excess integer", append: true, values: [][]any{{"1000"}}, bad: true},
		{name: "overflow", values: [][]any{{"1e39"}}, bad: true},
		{name: "non-finite", values: [][]any{{"NaN"}}, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Migrator{reader: &pgXuguSourceProbe{rows: tc.values}, writer: pgXuguPlanTarget{}}
			if tc.append {
				m.cfg.Content = "data_only"
			}
			table := source.PGTable{Info: source.TableDDLInfo{TableName: "sales", Columns: []source.ColumnInfo{{Name: "n", DataType: "numeric", Precision: tc.precision, Scale: tc.scale, Default: tc.defaultLiteral}}}}
			_, err := m.preparePGXuguSourceTable(t.Context(), &table)
			if tc.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantPrecision, table.Info.Columns[0].Precision)
			require.Equal(t, tc.wantScale, table.Info.Columns[0].Scale)
		})
	}
}

func TestPGXuguNumericForeignKeyShapes(t *testing.T) {
	table := func(name string, p, s int64, inferred, empty bool, ref string) source.PGTable {
		x := source.PGTable{Info: source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{{Name: "value", DataType: "numeric", Precision: p, Scale: s, PGXuguInferredNumeric: inferred, PGXuguEmptyNumeric: empty}}}}
		if ref != "" {
			x.ForeignKeys = []source.FKInfo{{TableName: name, Columns: []string{"value"}, RefTable: ref, RefColumns: []string{"value"}}}
		}
		return x
	}
	snap := &source.PGSnapshot{Tables: []source.PGTable{table("first", 38, 6, true, true, "middle"), table("middle", 20, 0, true, false, "last"), table("last", 12, 11, true, false, "")}}
	require.Empty(t, coordinatePGXuguNumericFKs(snap, nil))
	for _, t0 := range snap.Tables {
		require.Equal(t, int64(31), t0.Info.Columns[0].Precision)
		require.Equal(t, int64(11), t0.Info.Columns[0].Scale)
	}
	snap.Tables[2] = table("last", 30, 15, false, false, "")
	result := coordinatePGXuguNumericFKs(snap, nil)
	require.Error(t, result["first"])
	require.Error(t, result["middle"])
	require.NoError(t, result["last"])
}

func TestPGXuguSequencePlanning(t *testing.T) {
	v := int64(20)
	for _, tc := range []struct {
		name                                                                       string
		nullable, unique, duplicate, hasNull, append, shared, cached, bounded, bad bool
	}{
		{name: "add unique nonnull", nullable: true},
		{name: "existing primary", unique: true},
		{name: "duplicate", nullable: true, duplicate: true, bad: true},
		{name: "null", nullable: true, hasNull: true, bad: true},
		{name: "append source constraints deferred", nullable: true, duplicate: true, hasNull: true, append: true},
		{name: "shared", shared: true, bad: true},
		{name: "source max", bounded: true, bad: true},
		{name: "unconsumed cache invisible", cached: true, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &pgXuguSourceProbe{duplicate: tc.duplicate, hasNull: tc.hasNull, max: &v}
			m := &Migrator{reader: probe}
			if tc.append {
				m.cfg.Content = "data_only"
				m.cfg.Mode = "include"
			}
			tbl := source.PGTable{Info: source.TableDDLInfo{TableName: "sample", Columns: []source.ColumnInfo{{Name: "id", DataType: "int4", Extra: "auto_increment", IsNullable: tc.nullable}}}, Sequences: []source.PGSequence{{SequenceInfo: source.SequenceInfo{ColumnName: "id", StartValue: 3}, Increment: 4, Max: math.MaxInt32, Shared: tc.shared, Bindings: []source.PGSequenceBinding{{TableName: "sample", ColumnName: "id"}}}}}
			if tc.bounded {
				tbl.Sequences[0].Max = 50
			}
			if tc.cached {
				tbl.Sequences[0].Cache = 5
				tbl.Sequences[0].IsCalled = true
			}
			if tc.unique {
				tbl.Indexes = []source.IndexInfo{{IsPrimary: true, Columns: []string{"id"}}}
			}
			_, err := m.preparePGXuguSourceTable(t.Context(), &tbl)
			if tc.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			c := tbl.Info.Columns[0]
			require.Equal(t, "23", c.XuguIdentityNext)
			require.Equal(t, int64(4), c.XuguIdentityIncrement)
			require.Equal(t, !tc.append && !tc.unique, probe.checkedUnique)
			require.Equal(t, !tc.append && tc.nullable, probe.checkedNull)
			require.Equal(t, tc.append && tc.nullable, c.IsNullable)
		})
	}
	maxValue := int64(math.MaxInt64)
	_, err := pgXuguNextIdentity(2, 3, math.MaxInt64, &maxValue)
	require.ErrorContains(t, err, "超出")
}

func TestPGXuguIdentityKeyNames(t *testing.T) {
	plain := func(name string, primary bool) source.IndexInfo {
		kind := "u"
		if primary {
			kind = "p"
		}
		return source.IndexInfo{IndexName: name + "_index", IsPrimary: primary, IsUnique: true, Method: "btree", Columns: []string{"id"}, PG: &source.PGIndexMetadata{ConstraintType: kind, ConstraintName: name, Immediate: true, Valid: true, Validated: true, KeyCount: 1}}
	}
	for _, primary := range []bool{true, false} {
		c := source.ColumnInfo{Name: "id"}
		key := plain("SourceKey", primary)
		unique, err := pgXuguIdentityKey(&c, []source.IndexInfo{key}, true)
		require.NoError(t, err)
		require.True(t, unique)
		require.Equal(t, "SourceKey", c.XuguIdentityKeyName)
		require.Equal(t, primary, c.XuguIdentityPrimaryKey)
	}
	partial := plain("partial", false)
	partial.PG.ConstraintName = ""
	partial.PG.Predicate = "id > 10"
	c := source.ColumnInfo{Name: "id"}
	unique, err := pgXuguIdentityKey(&c, []source.IndexInfo{partial}, true)
	require.NoError(t, err)
	require.False(t, unique)
	require.Empty(t, c.XuguIdentityKeyName)
	keys := []source.IndexInfo{plain("PK", true), plain("UK", false)}
	_, err = pgXuguIdentityKey(&c, keys, true)
	require.ErrorContains(t, err, "PK 和 UK")
	c = source.ColumnInfo{Name: "id"}
	unique, err = pgXuguIdentityKey(&c, keys, false)
	require.NoError(t, err)
	require.True(t, unique)
	require.Empty(t, c.XuguIdentityKeyName)
}

func TestPGXuguSourceErrorDefinitions(t *testing.T) {
	expression := "audit_amount()"
	for _, tc := range []source.PGTable{
		{Info: source.TableDDLInfo{Columns: []source.ColumnInfo{{Name: "gen", DataType: "int4", Generated: "s", Default: &expression}}}},
		{Info: source.TableDDLInfo{Columns: []source.ColumnInfo{{Name: "amount", DataType: "numeric", Default: &expression}}}},
		{Unsupported: []source.PGObject{{Kind: "metadata", Name: "table", Reason: "不可表示", Definition: expression}}},
	} {
		_, err := (&Migrator{}).preparePGXuguSourceTable(t.Context(), &tc)
		var def interface{ SourceDefinition() string }
		require.ErrorAs(t, err, &def)
		require.Equal(t, expression, def.SourceDefinition())
	}
}
