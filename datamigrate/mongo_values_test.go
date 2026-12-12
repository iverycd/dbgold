package datamigrate

import (
	"math"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/validation"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func mongoValueMap(t *testing.T, product string, columns []validation.Column, key ...string) (*mongoMapping, []string) {
	t.Helper()
	m, warnings, err := newMongoMapping(product, validation.Table{Columns: columns, PrimaryKey: key})
	require.NoError(t, err)
	return m, warnings
}

func mongoValueDoc(t *testing.T, m *mongoMapping, values ...any) bson.Raw {
	t.Helper()
	doc, err := m.encode(values)
	require.NoError(t, err)
	require.NoError(t, doc.Validate())
	return doc
}

func TestMongoMappingKeys(t *testing.T) {
	cols := []validation.Column{
		{Name: "Name", Kind: validation.Text},
		{Name: "ID", Kind: validation.Number, DatabaseType: "BIGINT"},
		{Name: "name", Kind: validation.Text},
	}
	m, w := mongoValueMap(t, "sqlserver", cols, "ID")
	require.Empty(t, w)
	doc := mongoValueDoc(t, m, "abc", int64(5), nil)
	require.Equal(t, int64(5), doc.Lookup("_id").Int64())
	require.Equal(t, doc.Lookup("_id"), doc.Lookup("ID"))
	require.Equal(t, "abc", doc.Lookup("Name").StringValue())
	require.Equal(t, bson.TypeNull, doc.Lookup("name").Type)

	m, _ = mongoValueMap(t, "sqlserver", cols, "ID", "Name")
	doc = mongoValueDoc(t, m, "abc", "25", "xyz")
	id, err := doc.Lookup("_id").Document().Elements()
	require.NoError(t, err)
	require.Len(t, id, 2)
	require.Equal(t, "ID", id[0].Key())
	require.Equal(t, doc.Lookup("ID"), id[0].Value())
	require.Equal(t, "Name", id[1].Key())
	require.Equal(t, doc.Lookup("Name"), id[1].Value())
	_, err = m.encode([]any{"abc", nil, nil})
	require.ErrorContains(t, err, "主键列")

	m, w = mongoValueMap(t, "mysql", cols)
	require.Contains(t, strings.Join(w, ""), "重复追加")
	a := mongoValueDoc(t, m, nil, "1", "").Lookup("_id").ObjectID()
	b := mongoValueDoc(t, m, nil, "1", "").Lookup("_id").ObjectID()
	require.NotEqual(t, a, b)

	cols[1].Name = "_id"
	m, _ = mongoValueMap(t, "mysql", cols, "_id")
	cols[1].Name = "modified after preflight"
	doc = mongoValueDoc(t, m, "a", int64(2), "b")
	elements, err := doc.Elements()
	require.NoError(t, err)
	require.Len(t, elements, 3)
	require.Equal(t, "_id", elements[0].Key())
	require.Equal(t, int64(2), elements[0].Value().Int64())
	require.Equal(t, "a", doc.Lookup("Name").StringValue())
	require.Equal(t, "b", doc.Lookup("name").StringValue())
}

func TestMongoMappingInvalidMetadata(t *testing.T) {
	col := func(name string) validation.Column { return validation.Column{Name: name, Kind: validation.Text} }
	for _, test := range []validation.Table{
		{},
		{Columns: []validation.Column{col("")}},
		{Columns: []validation.Column{col("a\x00b")}},
		{Columns: []validation.Column{col("\xff")}},
		{Columns: []validation.Column{col("id"), col("id")}},
		{Columns: []validation.Column{col("id")}, PrimaryKey: []string{"ID"}},
		{Columns: []validation.Column{col("id")}, PrimaryKey: []string{"id", "id"}},
		{Columns: []validation.Column{col("_id")}},
		{Columns: []validation.Column{col("_id"), col("id")}, PrimaryKey: []string{"id"}},
		{Columns: []validation.Column{col("_id"), col("id")}, PrimaryKey: []string{"id", "_id"}},
		{Columns: []validation.Column{col("$k"), col("id")}, PrimaryKey: []string{"id", "$k"}},
		{Columns: []validation.Column{{Name: "shape", Kind: validation.Unsupported, DatabaseType: "geometry"}}},
		{Columns: []validation.Column{{Name: "obj", Kind: validation.DamengComplex}}},
		{Columns: []validation.Column{{Name: "price", Kind: validation.Number, DatabaseType: "money"}}},
	} {
		_, _, err := newMongoMapping("postgres", test)
		require.Error(t, err, "%+v", test)
	}
}

func TestMongoMappingExactNumericTypes(t *testing.T) {
	m, w := mongoValueMap(t, "mysql", []validation.Column{
		{Name: "U64", Kind: validation.Number, DatabaseType: "bigint", Precision: 20},
		{Name: "I64", Kind: validation.Number, DatabaseType: "bigint", Precision: 19},
		{Name: "U32", Kind: validation.Number, DatabaseType: "int", Precision: 10},
		{Name: "Small", Kind: validation.Number, DatabaseType: "smallint"},
		{Name: "Amount", Kind: validation.Number, DatabaseType: "decimal", Precision: 34, Scale: 4},
		{Name: "Exact", Kind: validation.Number, DatabaseType: "numeric", Precision: 38, Scale: 3},
		{Name: "Unlimited", Kind: validation.Number, DatabaseType: "number"},
	}, "U64")
	require.Len(t, w, 2)
	long := "12345678901234567890123456789012345.100"
	doc := mongoValueDoc(t, m, []byte("18446744073709551615"), int64(math.MinInt64), uint32(math.MaxUint32), int16(-15), []byte("123456789012345678901234567890.1234"), long, "-.123E+41")
	require.Equal(t, "18446744073709551615", doc.Lookup("_id").Decimal128().String())
	require.Equal(t, int64(math.MinInt64), doc.Lookup("I64").Int64())
	require.Equal(t, int64(math.MaxUint32), doc.Lookup("U32").Int64())
	require.Equal(t, int32(-15), doc.Lookup("Small").Int32())
	require.Equal(t, "123456789012345678901234567890.1234", doc.Lookup("Amount").Decimal128().String())
	require.Equal(t, long, doc.Lookup("Exact").StringValue())
	require.Equal(t, "-.123E+41", doc.Lookup("Unlimited").StringValue())
	doc = mongoValueDoc(t, m, uint64(3), 1, 1, nil, "0.10", "0.005", 0)
	require.Equal(t, bson.TypeDecimal128, doc.Lookup("U64").Type)
	require.Equal(t, bson.TypeInt64, doc.Lookup("I64").Type)
	require.Equal(t, bson.TypeInt64, doc.Lookup("U32").Type)
	require.Equal(t, bson.TypeNull, doc.Lookup("Small").Type)
	require.Equal(t, "0.10", doc.Lookup("Amount").Decimal128().String())
	require.Equal(t, "0.005", doc.Lookup("Exact").StringValue())
	require.Equal(t, "0", doc.Lookup("Unlimited").StringValue())
	for _, value := range []any{float64(1.25), "1e99999", "12345678901234567890123456789012345", "oops"} {
		_, err := m.encode([]any{1, 2, 3, 4, value, nil, nil})
		require.ErrorContains(t, err, "Amount")
	}
	_, err := m.encode([]any{1, 2, 3, 4})
	require.ErrorContains(t, err, "列数")
}

func TestMongoMappingNativeScalars(t *testing.T) {
	m, w := mongoValueMap(t, "postgres", []validation.Column{
		{Name: "$name", Kind: validation.Text},
		{Name: "ID.Code", Kind: validation.UUID},
		{Name: "Enabled", Kind: validation.Bool},
		{Name: "Bytes", Kind: validation.Binary},
		{Name: "Real", Kind: validation.Float, FloatBits: 32},
		{Name: "Double", Kind: validation.Float, FloatBits: 64},
		{Name: "Bits", Kind: validation.Bits, DatabaseType: "bit", Length: 4},
	}, "ID.Code")
	require.Len(t, w, 1)
	value := []byte{0, 255, 2, 1}
	const uuid = "9D8A9C99-B17D-4F20-A3F7-1A5DF11D3268"
	doc := mongoValueDoc(t, m, []byte(" 你\x00好 "), uuid, true, value, float32(0.1), math.Inf(1), "0010")
	value[0] = 12
	require.Equal(t, " 你\x00好 ", doc.Lookup("$name").StringValue())
	require.Equal(t, uuid, doc.Lookup("ID.Code").StringValue())
	require.True(t, doc.Lookup("Enabled").Boolean())
	subtype, b := doc.Lookup("Bytes").Binary()
	require.Zero(t, subtype)
	require.Equal(t, []byte{0, 255, 2, 1}, b)
	require.Equal(t, float64(float32(0.1)), doc.Lookup("Real").Double())
	require.True(t, math.IsInf(doc.Lookup("Double").Double(), 1))
	require.Equal(t, "0010", doc.Lookup("Bits").StringValue())
	doc = mongoValueDoc(t, m, "", uuid, []byte("0"), []byte{}, nil, "NaN", nil)
	require.Equal(t, bson.TypeBinary, doc.Lookup("Bytes").Type)
	require.True(t, math.IsNaN(doc.Lookup("Double").Double()))
	require.False(t, doc.Lookup("Enabled").Boolean())
	for _, row := range [][]any{
		{[]byte{255}, uuid, nil, nil, nil, nil, nil},
		{"ok", uuid, 2, nil, nil, nil, nil},
		{"ok", uuid, nil, "text", nil, nil, nil},
		{"ok", uuid, nil, nil, nil, nil, "011"},
	} {
		_, err := m.encode(row)
		require.Error(t, err)
	}
}

func TestMongoMappingPGRealWidensOriginalBinary32(t *testing.T) {
	// The pq text protocol parses both PostgreSQL float widths into float64.
	// A short decimal for REAL must round-trip through its original width.
	columns := []validation.Column{{Name: "r", DatabaseType: "real"}, {Name: "d", DatabaseType: "double precision"}}
	for i := range columns {
		validation.ClassifyColumn("postgres", &columns[i])
	}
	m, _ := mongoValueMap(t, "postgres", columns, "r")
	doc := mongoValueDoc(t, m, float64(0.1), float64(0.1))
	require.Equal(t, float64(float32(0.1)), doc.Lookup("r").Double())
	require.Equal(t, doc.Lookup("r"), doc.Lookup("_id"))
	require.Equal(t, float64(0.1), doc.Lookup("d").Double())
	text := mongoValueDoc(t, m, []byte("0.1"), "0.1")
	require.Equal(t, doc, text)
	_, err := m.encode([]any{math.MaxFloat64, nil})
	require.ErrorContains(t, err, "REAL")
}

func TestMongoMappingTemporalPrecision(t *testing.T) {
	m, w := mongoValueMap(t, "oracle", []validation.Column{
		{Name: "Date", Kind: validation.Date},
		{Name: "Clock", Kind: validation.Time},
		{Name: "Wall", Kind: validation.Timestamp},
		{Name: "Zoned", Kind: validation.TimestampTZ, TimePrecision: 3},
		{Name: "Precise", Kind: validation.TimestampTZ, TimePrecision: 6},
	}, "Zoned")
	require.Len(t, w, 4)
	doc := mongoValueDoc(t, m, "0000-00-00", "-838:59:58.000016", []byte("2024-02-29 23:59:59.987654321"), " +2024-03-01T08:00:00.123000000+08:00", "2024-03-01 01:02:03.123456 +08:00")
	require.Equal(t, "0000-00-00", doc.Lookup("Date").StringValue())
	require.Equal(t, "-838:59:58.000016", doc.Lookup("Clock").StringValue())
	require.Equal(t, "2024-02-29T23:59:59.987654321", doc.Lookup("Wall").StringValue())
	require.Equal(t, time.Date(2024, 3, 1, 0, 0, 0, 123000000, time.UTC).UnixMilli(), doc.Lookup("Zoned").DateTime())
	require.Equal(t, "2024-03-01T01:02:03.123456+08:00", doc.Lookup("Precise").StringValue())
	doc = mongoValueDoc(t, m, nil, nil, nil, "1969-12-31 23:59:59.999+00", "2024-01-01 00:00:00+00")
	require.Equal(t, int64(-1), doc.Lookup("_id").DateTime())
	require.Equal(t, bson.TypeString, doc.Lookup("Precise").Type)
	for _, bad := range []any{"2024-01-01 01:02:03", "2024-01-01T00:00:00.1230000001Z", "infinity", time.Unix(0, 123)} {
		_, err := m.encode([]any{nil, nil, nil, bad, nil})
		require.ErrorContains(t, err, "Zoned")
	}
}

func TestMongoMappingScannerRepresentations(t *testing.T) {
	for _, tc := range []struct {
		product, typ string
		precision    int64
		value        any
		want         bson.Type
	}{
		{"mysql", "bit", 8, []byte("00010101"), bson.TypeString},
		{"dameng", "BIT", 1, int8(1), bson.TypeBoolean},
		{"oscar", "BIT", 1, "0", bson.TypeBoolean},
		{"oracle", "NUMBER", 20, []byte("-.5"), bson.TypeDecimal128},
		{"oracle", "FLOAT", 126, "1.234E22", bson.TypeString},
		{"oracle", "DATE", 0, " 2025-02-03T17:45:12", bson.TypeString},
		{"sqlserver", "money", 19, "4.2300", bson.TypeDecimal128},
		{"sqlserver", "timestamp", 0, []byte{1, 2, 3, 4, 5, 6, 7, 8}, bson.TypeBinary},
		{"postgres", "integer", 32, "42", bson.TypeInt32},
		{"postgres", "bigint", 64, "42", bson.TypeInt64},
	} {
		t.Run(tc.product+" "+tc.typ, func(t *testing.T) {
			column := validation.Column{Name: "value", DatabaseType: tc.typ, Precision: tc.precision}
			validation.ClassifyColumn(tc.product, &column)
			m, _ := mongoValueMap(t, tc.product, []validation.Column{column})
			doc := mongoValueDoc(t, m, tc.value)
			require.Equal(t, tc.want, doc.Lookup("value").Type)
		})
	}
}

func TestMongoMappingJSON(t *testing.T) {
	m, _ := mongoValueMap(t, "postgres", []validation.Column{{Name: "payload", Kind: validation.JSON}})
	doc := mongoValueDoc(t, m, []byte(`{"$date":1,"x.y":[9007199254740993,18446744073709551615,0.100000000000000000000000001,true,null,{},[]],"text":"\uD83D\uDE80"}`))
	payload := doc.Lookup("payload").Document()
	require.Equal(t, int32(1), payload.Lookup("$date").Int32())
	array, err := payload.Lookup("x.y").Array().Values()
	require.NoError(t, err)
	require.Equal(t, int64(9007199254740993), array[0].Int64())
	require.Equal(t, "18446744073709551615", array[1].Decimal128().String())
	require.Equal(t, "0.100000000000000000000000001", array[2].Decimal128().String())
	require.True(t, array[3].Boolean())
	require.Equal(t, bson.TypeNull, array[4].Type)
	require.Equal(t, bson.TypeEmbeddedDocument, array[5].Type)
	require.Equal(t, bson.TypeArray, array[6].Type)
	require.Equal(t, "🚀", payload.Lookup("text").StringValue())
	long := "1" + strings.Repeat("0", 10000) + "e-10000"
	require.Equal(t, "1", mongoValueDoc(t, m, long).Lookup("payload").Decimal128().String())
	require.Equal(t, "-0", mongoValueDoc(t, m, "-0").Lookup("payload").Decimal128().String())
	for text, expected := range map[string]bson.Type{`"abc"`: bson.TypeString, "false": bson.TypeBoolean, "-1": bson.TypeInt32, "0.01": bson.TypeDecimal128, "null": bson.TypeNull, "[]": bson.TypeArray} {
		require.Equal(t, expected, mongoValueDoc(t, m, text).Lookup("payload").Type)
	}
	for _, bad := range []string{"", `{"x":1,"\u0078":2}`, `{"\u0000":0}`, `"\uDEAD"`, `1 2`, `[1,]`, `{"x":true`, "12345678901234567890123456789012345", "1e99999"} {
		_, err := m.encode([]any{bad})
		require.ErrorContains(t, err, "payload", bad)
	}
	m, _ = mongoValueMap(t, "postgres", []validation.Column{{Name: "_id", Kind: validation.JSON}}, "_id")
	for _, bad := range []string{"[]", "null", `{"$key":"bad"}`} {
		_, err := m.encode([]any{bad})
		require.ErrorContains(t, err, "_id")
	}
}

func TestMongoMappingDocumentLimits(t *testing.T) {
	m, _ := mongoValueMap(t, "postgres", []validation.Column{{Name: "json", Kind: validation.JSON}})
	nested := func(n int) string { return strings.Repeat("[", n) + "0" + strings.Repeat("]", n) }
	mongoValueDoc(t, m, nested(99))
	_, err := m.encode([]any{nested(100)})
	require.ErrorContains(t, err, "100")
	m, _ = mongoValueMap(t, "postgres", []validation.Column{{Name: "json", Kind: validation.JSON}, {Name: "key", Kind: validation.Text}}, "json", "key")
	_, err = m.encode([]any{nested(99), "a"})
	require.ErrorContains(t, err, "100")

	m, _ = mongoValueMap(t, "postgres", []validation.Column{{Name: "file", Kind: validation.Binary}})
	overhead := len(mongoValueDoc(t, m, []byte{}))
	blob := make([]byte, 16<<20-overhead+1)
	require.Len(t, mongoValueDoc(t, m, blob[:len(blob)-1]), 16<<20)
	_, err = m.encode([]any{blob})
	require.ErrorContains(t, err, "16 MiB")
}
