package source

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMySQLReaderRetainsPGBitWidthPerTable(t *testing.T) {
	reader := &MySQLReader{}
	cols, wire := []string{"Id", "flags"}, []string{"INT", "BIT"}
	reader.rememberPGBitTypes(&TableDDLInfo{TableName: "Items", Columns: []ColumnInfo{{Name: "flags", DataType: "bit", FormattedType: "bit(64)"}}})
	require.Equal(t, wire, reader.pgColumnTypes("Items", cols, wire))
	reader.UsePGColumnTypes()
	require.Equal(t, []string{"INT", "BIT(64)"}, reader.pgColumnTypes("Items", cols, wire))
	require.Equal(t, []string{"INT", "BIT"}, reader.pgColumnTypes("items", cols, wire))
	reader.rememberPGBitTypes(&TableDDLInfo{TableName: "Items"})
	require.Equal(t, []string{"INT", "BIT"}, reader.pgColumnTypes("Items", cols, wire))
	require.Equal(t, []string{"INT", "BIT"}, wire)
}
