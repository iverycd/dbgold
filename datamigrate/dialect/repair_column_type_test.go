package dialect

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeRepairColumnType(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{" decimal(18, 4) ", "DECIMAL(18,4)"},
		{"enum('a', 'B C', 'it''s fine')", "ENUM('a','B C','it''s fine')"},
		{"geometry(Point, 4326)", "GEOMETRY(POINT,4326)"},
		{`"app"."My Domain"[]`, `"app"."My Domain"[]`},
		{"app.money_type", "app.money_type"},
		{"timestamp(6) with time zone", "TIMESTAMP(6) WITH TIME ZONE"},
		{"interval day(2) to second(3)", "INTERVAL DAY(2) TO SECOND(3)"},
		{"number(16,-5)", "NUMBER(16,-5)"},
		{"varchar2(255 char)", "VARCHAR2(255 CHAR)"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := NormalizeRepairColumnType(tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	for _, input := range []string{"int not null", "DEFAULT", "x(1); foo", "x(1) --foo", "x/* comment */", "x(1) REFERENCES y(z)", "int), x integer", "enum('a\\'b')", "enum('x') DEFAULT 'x'"} {
		t.Run(input, func(t *testing.T) {
			_, err := NormalizeRepairColumnType(input)
			require.Error(t, err)
		})
	}
}
