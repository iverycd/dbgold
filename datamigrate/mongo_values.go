package datamigrate

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	mongoMaxDocumentBytes = 16 << 20
	mongoMaxDepth         = 100
)

// A projection is frozen before reading any rows. In particular, an early NULL
// or small numeric value cannot change the BSON type chosen for a column.
type mongoMapping struct {
	fields []mongoField
	key    []int // SQL primary-key order, independent of SELECT order
}

type mongoEncoder func(any) (any, error)

type mongoField struct {
	name   string
	encode mongoEncoder
}

func newMongoMapping(product string, meta validation.Table) (*mongoMapping, []string, error) {
	if len(meta.Columns) == 0 {
		return nil, nil, fmt.Errorf("缺少可映射的源列")
	}
	m := &mongoMapping{fields: make([]mongoField, len(meta.Columns))}
	positions := make(map[string]int, len(meta.Columns))
	for i, c := range meta.Columns {
		// Dots and leading dollars are literal field names on MongoDB 5+.
		if c.Name == "" || !utf8.ValidString(c.Name) || strings.ContainsRune(c.Name, 0) {
			return nil, nil, fmt.Errorf("第 %d 列的名称无法作为 BSON 字段名", i+1)
		}
		if _, exists := positions[c.Name]; exists {
			return nil, nil, fmt.Errorf("源列名 %q 重复", c.Name)
		}
		positions[c.Name] = i
	}
	if _, exists := positions["_id"]; exists && (len(meta.PrimaryKey) != 1 || meta.PrimaryKey[0] != "_id") {
		return nil, nil, fmt.Errorf("源列 _id 必须是唯一的主键列，否则会覆盖源数据")
	}
	keyFields := make([]bool, len(meta.Columns))
	for _, name := range meta.PrimaryKey {
		pos, ok := positions[name]
		if !ok || keyFields[pos] {
			return nil, nil, fmt.Errorf("主键列 %q 缺失或重复", name)
		}
		if len(meta.PrimaryKey) > 1 && strings.HasPrefix(name, "$") {
			return nil, nil, fmt.Errorf("联合主键列 %q 不能作为 _id 中以 $ 开头的字段", name)
		}
		keyFields[pos] = true
		m.key = append(m.key, pos)
	}
	var warnings []string
	if len(m.key) == 0 {
		warnings = append(warnings, "源表没有主键，每行将生成 ObjectId 作为 _id，重复追加可能产生重复文档")
	}
	for i, c := range meta.Columns {
		encode, warning, err := mongoColumnEncoder(product, c, keyFields[i], len(m.key) > 1)
		if err != nil {
			return nil, nil, fmt.Errorf("列 %q（%s）%w", c.Name, c.DatabaseType, err)
		}
		if warning != "" {
			warnings = append(warnings, fmt.Sprintf("列 %q（%s）%s", c.Name, c.DatabaseType, warning))
		}
		m.fields[i] = mongoField{c.Name, encode}
	}
	return m, warnings, nil
}

func (m *mongoMapping) encode(row []any) (bson.Raw, error) {
	if len(row) != len(m.fields) {
		return nil, fmt.Errorf("行列数 %d 与冻结的映射列数 %d 不一致", len(row), len(m.fields))
	}
	// Reserve the first element for _id. Marshal before the scanner advances
	// because its byte slices need only be valid until the next read.
	doc := make(bson.D, len(row)+1)
	for i, f := range m.fields {
		var v any
		if row[i] != nil {
			var err error
			v, err = f.encode(row[i])
			if err != nil {
				return nil, fmt.Errorf("列 %q 转换 BSON 失败: %w", f.name, err)
			}
		}
		doc[i+1] = bson.E{Key: f.name, Value: v}
	}
	doc[0].Key = "_id"
	for _, i := range m.key {
		if doc[i+1].Value == nil {
			return nil, fmt.Errorf("主键列 %q 不能为 null", m.fields[i].name)
		}
	}
	switch len(m.key) {
	case 0:
		doc[0].Value = bson.NewObjectID()
	case 1:
		pos := m.key[0] + 1
		if _, array := doc[pos].Value.(bson.A); array {
			return nil, fmt.Errorf("主键列 %q 是数组，不能作为 _id", doc[pos].Key)
		}
		doc[0].Value = doc[pos].Value
		if doc[pos].Key == "_id" {
			doc = append(doc[:pos], doc[pos+1:]...)
		}
	default:
		id := make(bson.D, len(m.key))
		for j, i := range m.key {
			id[j] = doc[i+1]
		}
		doc[0].Value = id
	}
	raw, err := bson.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("编码 BSON 文档失败: %w", err)
	}
	if len(raw) > mongoMaxDocumentBytes {
		return nil, fmt.Errorf("BSON 文档大小 %d 字节，超过 16 MiB 上限", len(raw))
	}
	return raw, nil
}

func mongoColumnEncoder(product string, c validation.Column, key, composite bool) (mongoEncoder, string, error) {
	typ := strings.ToLower(strings.TrimSpace(c.DatabaseType))
	switch c.Kind {
	case validation.Number:
		return mongoNumberEncoder(product, c, typ)
	case validation.Text, validation.UUID:
		if typ == "bfile" {
			return nil, "", fmt.Errorf("只能读取外部文件定位符，无法迁移文件数据")
		}
		return func(v any) (any, error) { return mongoText(v) }, "", nil
	case validation.Binary:
		return func(v any) (any, error) {
			b, ok := v.([]byte)
			if !ok {
				return nil, fmt.Errorf("二进制列没有返回原始字节")
			}
			return bson.Binary{Data: b}, nil
		}, "", nil
	case validation.Bool:
		return mongoBoolean, "", nil
	case validation.Bits:
		if product == "dameng" || product == "oscar" {
			// These readers expose a single flag as 0/1 or a native bool.
			return mongoBoolean, "", nil
		}
		return func(v any) (any, error) {
			s, err := mongoScalar(v)
			if err != nil || strings.Trim(s, "01") != "" || ((typ == "bit" || product == "mysql") && c.Length > 0 && int64(len(s)) != c.Length) {
				return nil, fmt.Errorf("未返回完整的 BIT 位串")
			}
			return s, nil
		}, "按原始位串保存为文本，保留前导零", nil
	case validation.Float:
		return func(v any) (any, error) {
			switch x := v.(type) {
			case float64:
				// pq and openGauss parse the text of REAL as float64 too.
				// Recover the stored float32 before widening to BSON Double.
				if c.FloatBits == 32 {
					n := float64(float32(x))
					if math.IsInf(n, 0) && !math.IsInf(x, 0) || n == 0 && x != 0 {
						return nil, fmt.Errorf("驱动返回值超出 REAL 的有效范围")
					}
					return n, nil
				}
				return x, nil
			case float32:
				return float64(x), nil
			}
			s, err := mongoText(v)
			if err != nil {
				return nil, err
			}
			n, err := strconv.ParseFloat(s, c.FloatBits)
			if err != nil {
				return nil, fmt.Errorf("无法读取浮点数")
			}
			return n, nil
		}, "", nil
	case validation.Date, validation.Time, validation.Timestamp, validation.TimestampTZ:
		if c.Kind == validation.TimestampTZ && c.TimePrecision >= 0 && max(c.TimePrecision, c.Scale) <= 3 {
			return mongoInstant, "", nil
		}
		return func(v any) (any, error) { return mongoTemporalText(v, c.Kind) }, "按原始日期时间保存为标准化文本，保留时区语义和精度", nil
	case validation.JSON:
		depth := 1
		if key && composite {
			depth++
		}
		return func(v any) (any, error) {
			s, err := mongoText(v)
			if err != nil {
				return nil, err
			}
			return mongoJSON(s, depth, key)
		}, "", nil
	default:
		return nil, "", fmt.Errorf("缺少可靠的 BSON 映射")
	}
}

func mongoNumberEncoder(product string, c validation.Column, typ string) (mongoEncoder, string, error) {
	unsigned := strings.Contains(typ, "unsigned")
	if end := strings.IndexAny(typ, " ("); end >= 0 {
		typ = typ[:end]
	}
	switch typ {
	case "tinyint", "smallint", "mediumint", "integer", "int", "int2", "int4", "year":
		// The MySQL validation projection reports DATA_TYPE without UNSIGNED.
		// INT(10) has 10 decimal digits for either sign, so reserve 64 bits.
		if (typ == "int" || typ == "integer" || typ == "int4") && (unsigned || product == "mysql" && c.Precision == 10) {
			return mongoInt64, "", nil
		}
		return mongoInt32, "", nil
	case "bigint", "int8":
		if unsigned || product == "mysql" && c.Precision == 20 {
			return func(v any) (any, error) {
				s, err := mongoScalar(v)
				if err != nil {
					return nil, err
				}
				if _, err = strconv.ParseUint(s, 10, 64); err != nil {
					return nil, fmt.Errorf("无效的无符号 64 位整数")
				}
				return mongoDecimal(s)
			}, "", nil
		}
		return mongoInt64, "", nil
	case "money":
		if source.IsPGFamily(product) {
			return nil, "", fmt.Errorf("货币格式取决于会话语言，无法可靠映射为精确数值")
		}
	}
	// Unbounded NUMBER/NUMERIC may require more than 34 significant digits.
	// Freeze the entire column as text, including rows that happen to fit.
	if c.Precision <= 0 || c.Precision > 34 || c.Scale > -bson.MinDecimal128Exp || c.Scale < c.Precision-34-bson.MaxDecimal128Exp {
		return func(v any) (any, error) {
			s, err := mongoScalar(v)
			if err != nil || !mongoDecimalText.MatchString(s) {
				return nil, fmt.Errorf("未返回完整的十进制文本")
			}
			return s, nil
		}, "精度未限定或超出 Decimal128 范围，整列保留为精确文本", nil
	}
	return func(v any) (any, error) {
		s, err := mongoScalar(v)
		if err != nil {
			return nil, err
		}
		return mongoDecimal(s)
	}, "", nil
}

func mongoInt32(v any) (any, error) {
	s, err := mongoScalar(v)
	if err != nil {
		return nil, err
	}
	i, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("不是有效的 Int32")
	}
	return int32(i), nil
}

func mongoInt64(v any) (any, error) {
	s, err := mongoScalar(v)
	if err != nil {
		return nil, err
	}
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("不是有效的 Int64")
	}
	return i, nil
}

var mongoDecimalText = regexp.MustCompile(`(?i)^[+-]?(?:(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:e[+-]?[0-9]+)?|inf(?:inity)?|nan)$`)

func mongoDecimal(s string) (any, error) {
	// The Decimal128 parser reduces trailing zeroes using repeated big.Int
	// division. Normalize unusually long JSON coefficients first so a tiny
	// representable number cannot force work quadratic in the input length.
	if len(s) > 128 {
		mantissa, exponent, _ := strings.Cut(strings.ToLower(s), "e")
		exp := int64(0)
		if exponent != "" {
			var err error
			exp, err = strconv.ParseInt(exponent, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("数值指数超出 Decimal128 范围")
			}
		}
		if !mongoDecimalText.MatchString(s) {
			return nil, fmt.Errorf("无效的十进制数值")
		}
		if i := strings.IndexByte(mantissa, '.'); i >= 0 {
			exp -= int64(len(mantissa) - i - 1)
			mantissa = mantissa[:i] + mantissa[i+1:]
		}
		digits := strings.TrimLeft(mantissa, "+-0")
		significant := strings.TrimRight(digits, "0")
		if len(significant) > 34 {
			return nil, fmt.Errorf("数值超出 Decimal128 精度")
		}
		exp += int64(len(digits) - len(significant))
		if significant == "" {
			significant = "0"
		}
		if strings.HasPrefix(s, "-") {
			significant = "-" + significant
		}
		s = significant + "e" + strconv.FormatInt(exp, 10)
	}
	n, err := bson.ParseDecimal128(s)
	if err != nil {
		return nil, fmt.Errorf("数值无法精确表示为 Decimal128")
	}
	return n, nil
}

func mongoBoolean(v any) (any, error) {
	if b, ok := v.(bool); ok {
		return b, nil
	}
	s, err := mongoScalar(v)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(s) {
	case "1", "true", "t":
		return true, nil
	case "0", "false", "f":
		return false, nil
	default:
		return nil, fmt.Errorf("无效的布尔值")
	}
}

// SQL validation scans return exact numbers as text or native integers.
// Accepting a float here would silently round large integers and decimals.
func mongoScalar(v any) (string, error) {
	switch x := v.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(x), nil
	case json.Number:
		return string(x), nil
	case float32, float64:
		return "", fmt.Errorf("精确数值已被驱动转换为浮点数")
	default:
		return mongoText(v)
	}
}

func mongoText(v any) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case []byte:
		s = string(x)
	default:
		return "", fmt.Errorf("无法无损读取驱动值类型 %T", v)
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("文本不是有效 UTF-8")
	}
	return s, nil
}

func mongoTemporalText(v any, k validation.Kind) (string, error) {
	if t, ok := v.(time.Time); ok {
		switch k {
		case validation.Date:
			return t.Format(time.DateOnly), nil
		case validation.Time:
			return t.Format("15:04:05.999999999"), nil
		case validation.TimestampTZ:
			return t.Format(time.RFC3339Nano), nil
		default:
			return t.Format("2006-01-02T15:04:05.999999999"), nil
		}
	}
	s, err := mongoText(v)
	if err != nil {
		return "", err
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("空日期时间")
	}
	// Preserve zero dates, BC years, extended MySQL durations, and all
	// fractional digits without interpreting wall time in the server zone.
	if k == validation.Timestamp || k == validation.TimestampTZ {
		s = strings.TrimPrefix(s, "+")
		if i := strings.IndexByte(s, ' '); i >= 0 && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
			s = s[:i] + "T" + s[i+1:]
		}
		if k == validation.TimestampTZ {
			s = strings.Replace(s, " +", "+", 1)
			s = strings.Replace(s, " -", "-", 1)
		}
	}
	return s, nil
}

func mongoInstant(v any) (any, error) {
	t, ok := v.(time.Time)
	if !ok {
		s, err := mongoTemporalText(v, validation.TimestampTZ)
		if err != nil {
			return nil, err
		}
		// Go's time.Parse silently truncates fractions past nanoseconds.
		if i := strings.IndexAny(s, ".,"); i >= 0 {
			for j := i + 1; j < len(s) && s[j] >= '0' && s[j] <= '9'; j++ {
				if j > i+3 && s[j] != '0' {
					return nil, fmt.Errorf("时间精度超过毫秒，无法写入 BSON Date")
				}
			}
		}
		if n := len(s); n >= 3 && (s[n-3] == '+' || s[n-3] == '-') {
			s += ":00"
		}
		t, err = time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("无法确定带时区时间戳的准确时间")
		}
	}
	if t.Nanosecond()%1e6 != 0 {
		return nil, fmt.Errorf("时间精度超过毫秒，无法写入 BSON Date")
	}
	return bson.NewDateTimeFromTime(t), nil
}

// Parse ordinary JSON instead of Extended JSON. For example {"$date":1}
// is a user document and must not be reinterpreted as a BSON Date.
func mongoJSON(s string, depth int, inID bool) (any, error) {
	if !validation.ValidJSONSurrogates(s) {
		return nil, fmt.Errorf("JSON 含未配对的 UTF-16 代理项")
	}
	d := mongoJSONDecoder{Decoder: json.NewDecoder(strings.NewReader(s)), inID: inID, remaining: mongoMaxDocumentBytes}
	d.UseNumber()
	v, err := d.value(depth)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, fmt.Errorf("JSON 末尾有多余内容")
	}
	return v, nil
}

// Bound the object graph while it is being built. Even a short sequence
// of JSON digits can become a large BSON array with decimal index keys.
// The final encoded document (including _id) is checked separately.
type mongoJSONDecoder struct {
	*json.Decoder
	inID      bool
	remaining int
}

func (d *mongoJSONDecoder) value(depth int) (any, error) {
	if d.remaining < 0 {
		return nil, fmt.Errorf("JSON 编码后超过 BSON 文档 16 MiB 上限")
	}
	token, err := d.Token()
	if err != nil {
		return nil, fmt.Errorf("JSON 格式无效")
	}
	switch t := token.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil && t != "-0" {
			if i >= math.MinInt32 && i <= math.MaxInt32 {
				d.remaining -= 4
				return int32(i), nil
			}
			d.remaining -= 8
			return i, nil
		}
		d.remaining -= 16
		return mongoDecimal(t.String())
	case string:
		d.remaining -= 5 + len(t)
		return t, nil
	case json.Delim:
		d.remaining -= 5
		if depth >= mongoMaxDepth {
			return nil, fmt.Errorf("BSON 文档嵌套超过 100 层")
		}
		switch t {
		case '[':
			arr := bson.A{}
			for d.More() {
				d.remaining -= 2 + len(strconv.Itoa(len(arr)))
				v, err := d.value(depth + 1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			if end, err := d.Token(); err == nil && end == json.Delim(']') {
				return arr, nil
			}
		case '{':
			doc := bson.D{}
			seen := make(map[string]bool)
			for d.More() {
				token, err := d.Token()
				name, ok := token.(string)
				if err != nil || !ok || strings.ContainsRune(name, 0) || seen[name] {
					return nil, fmt.Errorf("JSON 对象键无效或重复")
				}
				if d.inID && strings.HasPrefix(name, "$") {
					return nil, fmt.Errorf("_id 中的字段不能以 $ 开头")
				}
				seen[name] = true
				d.remaining -= 2 + len(name)
				v, err := d.value(depth + 1)
				if err != nil {
					return nil, err
				}
				doc = append(doc, bson.E{Key: name, Value: v})
			}
			if end, err := d.Token(); err == nil && end == json.Delim('}') {
				return doc, nil
			}
		}
		return nil, fmt.Errorf("JSON 结构不完整")
	default:
		return token, nil
	}
}
