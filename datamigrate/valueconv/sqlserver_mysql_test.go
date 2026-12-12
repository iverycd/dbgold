package valueconv

import (
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/require"
)

func TestSQLServerMySQLValues(t *testing.T) {
	guid := []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	const guidText = "00112233-4455-6677-8899-AABBCCDDEEFF"
	var id mssql.UniqueIdentifier
	require.NoError(t, id.Scan(guid))
	const decimal = "12345678901234567890.123456789012345678"
	clock := time.Date(2024, 2, 29, 23, 34, 56, 123456000, time.FixedZone("local", 8*3600))
	for _, tc := range []struct {
		dt   string
		in   any
		want any
	}{
		{"UNIQUEIDENTIFIER", guid, guidText},
		{"UNIQUEIDENTIFIER", id, guidText},
		{"UNIQUEIDENTIFIER", guidText, guidText},
		{"DECIMAL", []byte(decimal), decimal},
		{"NUMERIC", decimal, decimal},
		{"MONEY", []byte("-922337203685477.5808"), "-922337203685477.5808"},
		{"SMALLMONEY", []byte("-0.0001"), "-0.0001"},
		{"BIT", true, int64(1)}, {"BIT", false, int64(0)}, {"BIT", nil, nil},
		{"NVARCHAR", []byte("中文\x00😀"), "中文\x00😀"},
		{"XML", []byte("<x/>"), "<x/>"},
		{"VARBINARY", []byte{}, []byte{}},
		{"TIMESTAMP", guid[:8], guid[:8]},
		{"ROWVERSION", guid[:8], guid[:8]},
		{"TIME", time.Time{}, "00:00:00.000000"},
		{"TIME", clock, "23:34:56.123456"},
		{"DATE", clock, "2024-02-29"},
		{"DATETIME2", clock, "2024-02-29 23:34:56.123456"},
		{"DATETIME", clock.Truncate(time.Millisecond), "2024-02-29 23:34:56.123000"},
		{"SMALLDATETIME", clock.Truncate(time.Minute), "2024-02-29 23:34:00.000000"},
		{"DATETIMEOFFSET", nil, nil},
	} {
		got, err := SQLServerMySQL(tc.in, tc.dt)
		require.NoError(t, err, tc.dt)
		require.Equal(t, tc.want, got, tc.dt)
	}
	require.Equal(t, guidText, NewMySQL().Convert(guid, "sqlserver", "UNIQUEIDENTIFIER"))
}

func TestSQLServerMySQLRejectsLossyValues(t *testing.T) {
	clock := time.Date(2025, 1, 1, 1, 1, 1, 123456700, time.UTC)
	for _, tc := range []struct {
		dt string
		in any
	}{
		{"TIME", clock},
		{"DATETIME2", clock},
		{"DATETIMEOFFSET", clock.Truncate(time.Second)},
		{"DATE", time.Time{}},
		{"DATETIME2", time.Date(999, 12, 31, 0, 0, 0, 0, time.UTC)},
		{"UNIQUEIDENTIFIER", []byte{1, 2, 3}},
		{"UNIQUEIDENTIFIER", "00112233445566778899AABBCCDDEEFF0011"},
		{"NUMERIC", 0.1},
	} {
		_, err := SQLServerMySQL(tc.in, tc.dt)
		require.ErrorContains(t, err, tc.dt)
	}
}
