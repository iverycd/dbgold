package valueconv

import (
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/require"
)

// TestPostgresConvert_MySQL 验证 MySQL 中立值 → PG 形态,
// 与 mysql.go ReadPage 旧的 PG 定制逻辑一致。
func TestPostgresConvert_MySQL(t *testing.T) {
	c := NewPostgres()
	// BIT: []byte{0x00} → hex "00" → [1:] = "0"
	if got := mustPGConvert(t, c, []byte{0x00}, "mysql", "BIT"); got != "0" {
		t.Errorf("mysql BIT 0x00: got %v want %q", got, "0")
	}
	if got := mustPGConvert(t, c, []byte{0x01}, "mysql", "BIT"); got != "1" {
		t.Errorf("mysql BIT 0x01: got %v want %q", got, "1")
	}
	// 普通 []byte 不变(字符串清洗仍在 Reader 做)
	if got := mustPGConvert(t, c, []byte("abc"), "mysql", "VARCHAR"); string(got.([]byte)) != "abc" {
		t.Errorf("mysql VARCHAR passthrough failed: %v", got)
	}
	// nil 透传
	if got := mustPGConvert(t, c, nil, "mysql", "BIT"); got != nil {
		t.Errorf("nil should pass through, got %v", got)
	}
}

// TestPostgresConvert_SQLServer 验证 SqlServer 中立值 → PG 形态。
func TestPostgresConvert_SQLServer(t *testing.T) {
	c := NewPostgres()
	ts := time.Date(2024, 3, 15, 9, 30, 45, 123456000, time.UTC)
	if got := mustPGConvert(t, c, ts, "sqlserver", "DATETIME"); got != "2024-03-15 09:30:45.123456" {
		t.Errorf("sqlserver DATETIME: got %v", got)
	}
	if got := mustPGConvert(t, c, ts, "sqlserver", "TIME"); got != "09:30:45.123456" {
		t.Errorf("sqlserver TIME: got %v", got)
	}
	if got := mustPGConvert(t, c, []byte("12.50"), "sqlserver", "MONEY"); got != "12.50" {
		t.Errorf("sqlserver MONEY: got %v", got)
	}
	if got := mustPGConvert(t, c, []byte("<x/>"), "sqlserver", "XML"); got != "<x/>" {
		t.Errorf("sqlserver XML: got %v", got)
	}
	var uid mssql.UniqueIdentifier
	_ = uid.Scan("6F9619FF-8B86-D011-B42D-00C04FC964FF")
	if got := mustPGConvert(t, c, uid, "sqlserver", "UNIQUEIDENTIFIER"); got != uid.String() {
		t.Errorf("sqlserver UUID: got %v", got)
	}
	// BIT 在 SqlServer 已由 Reader 转 int64,Converter 不动
	if got := mustPGConvert(t, c, int64(1), "sqlserver", "BIT"); got != int64(1) {
		t.Errorf("sqlserver BIT passthrough: got %v", got)
	}
}

func TestPostgresConvert_SQLServerExactNumbers(t *testing.T) {
	c := NewPostgres()
	for _, dt := range []string{"DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY"} {
		t.Run(dt, func(t *testing.T) {
			for _, raw := range []string{"0", "-12.3400", "0.0001"} {
				// A []byte must become text before pq COPY sees it; otherwise pq
				// encodes even a decimal zero as bytea (\\x30).
				require.Equal(t, raw, mustPGConvert(t, c, []byte(raw), "sqlserver", dt))
				require.Equal(t, raw, mustPGConvert(t, c, raw, "sqlserver", dt))
			}
			require.Nil(t, mustPGConvert(t, c, nil, "sqlserver", dt))
		})
	}
	for _, dt := range []string{"DECIMAL", "NUMERIC"} {
		for _, raw := range []string{
			"12345678901234567890.123456789012345678",
			"-12345678901234567890123456789012345678",
		} {
			// The 38 significant digits must survive without float conversion.
			require.Equal(t, raw, mustPGConvert(t, c, []byte(raw), "sqlserver", dt))
		}
	}
}

func TestPostgresConvert_SQLServerBinaryStaysBinary(t *testing.T) {
	c := NewPostgres()
	for _, dt := range []string{"VARBINARY", "BINARY", "IMAGE", "TIMESTAMP", "ROWVERSION"} {
		t.Run(dt, func(t *testing.T) {
			for _, raw := range [][]byte{{0, 255, 0}, []byte("0"), {}} {
				require.Equal(t, raw, mustPGConvert(t, c, raw, "sqlserver", dt))
			}
			require.Nil(t, mustPGConvert(t, c, nil, "sqlserver", dt))
		})
	}
}

// TestPostgresConvert_DaMengOracle 验证达梦/Oracle 日期格式化。
func TestPostgresConvert_DaMengOracle(t *testing.T) {
	c := NewPostgres()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := mustPGConvert(t, c, ts, "dameng", "TIMESTAMP"); got != "2024-01-02 03:04:05" {
		t.Errorf("dameng TIMESTAMP: got %v", got)
	}
	if got := mustPGConvert(t, c, ts, "oracle", "DATE"); got != "2024-01-02 03:04:05" {
		t.Errorf("oracle DATE: got %v", got)
	}
	if got := mustPGConvert(t, c, ts, "oracle", "TIMESTAMP WITH TIME ZONE"); got != "2024-01-02 03:04:05" {
		t.Errorf("oracle TIMESTAMPTZ: got %v", got)
	}
}

func mustPGConvert(t *testing.T, c *PostgresValueConverter, value interface{}, sourceType, dataType string) interface{} {
	t.Helper()
	got, err := c.Convert(value, sourceType, dataType)
	require.NoError(t, err)
	return got
}

func TestMySQLBitSnapshotAndBinlogMatch(t *testing.T) {
	converter := NewPostgres()
	for _, tc := range []struct {
		kind     string
		raw      []byte
		binlog   int64
		expected string
	}{
		{"BIT(1)", []byte{1}, 1, "1"},
		{"BIT(8)", []byte{0x0f}, 15, "00001111"},
		{"BIT(9)", []byte{0x01, 0x01}, 257, "100000001"},
		{"BIT(64)", []byte{255, 255, 255, 255, 255, 255, 255, 255}, -1, "1111111111111111111111111111111111111111111111111111111111111111"},
	} {
		for _, v := range []any{tc.raw, tc.binlog, uint64(tc.binlog)} {
			require.Equal(t, tc.expected, mustPGConvert(t, converter, v, "mysql", tc.kind))
		}
	}
	for _, kind := range []string{"BIT(1)", "BIT(8)", "BIT(0)", "BIT(65)", "BIT(8"} {
		_, err := converter.Convert(int64(256), "mysql", kind)
		require.Error(t, err)
	}
}

func TestMySQLClockValueBounds(t *testing.T) {
	for _, v := range []any{"00:00:00", []byte("23:59:59.123456")} {
		val, err := NewPostgres().Convert(v, "mysql", "TIME")
		require.NoError(t, err)
		dm, err := MySQLDamengDate(v, "TIME")
		require.NoError(t, err)
		require.Equal(t, dm, val)
	}
	for _, v := range []any{"-00:00:01", "24:00:00", "838:59:59", "10:00:00.0000001"} {
		_, err := NewPostgres().Convert(v, "mysql", "TIME")
		require.ErrorContains(t, err, "TIME")
		_, err = MySQLDamengDate(v, "TIME")
		require.ErrorContains(t, err, "TIME")
	}
	_, err := NewPostgres().Convert("2025-00-14", "mysql", "DATE")
	require.ErrorContains(t, err, "零日期")
	require.Equal(t, "18446744073709551615", mustPGConvert(t, NewPostgres(), ^uint64(0), "mysql", "UNSIGNED BIGINT"))
}
