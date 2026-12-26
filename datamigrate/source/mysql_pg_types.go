package source

import (
	"slices"
	"strings"
)

// NewMySQLForPGCDC keeps DATE, DATETIME and TIMESTAMP as raw text until
// conversion. The MySQL driver otherwise normalizes partial zero dates to
// a different calendar date before the snapshot can reject them.
func NewMySQLForPGCDC(dsn, database string, pool ConnPoolConfig) (*MySQLReader, error) {
	raw, err := mysqlDamengDSN(dsn)
	if err != nil {
		return nil, err
	}
	return NewMySQL(raw, database, pool)
}

// UsePGColumnTypes carries the declared BIT width through COPY. The MySQL
// wire type only says BIT and cannot distinguish BIT(1) from BIT(8).
func (r *MySQLReader) UsePGColumnTypes() { r.pgTypes = true }

func (r *MySQLReader) rememberPGBitTypes(info *TableDDLInfo) {
	bits := map[string]string{}
	for _, col := range info.Columns {
		if strings.EqualFold(col.DataType, "bit") && col.FormattedType != "" {
			bits[col.Name] = strings.ToUpper(col.FormattedType)
		}
	}
	if len(bits) > 0 {
		r.pgBits.Store(info.TableName, bits)
	} else {
		r.pgBits.Delete(info.TableName)
	}
}

func (r *MySQLReader) pgColumnTypes(table string, cols, types []string) []string {
	if !r.pgTypes {
		return types
	}
	value, ok := r.pgBits.Load(table)
	if !ok {
		return types
	}
	result := slices.Clone(types)
	for i, name := range cols {
		if i < len(result) && result[i] == "BIT" {
			if decl := value.(map[string]string)[name]; decl != "" {
				result[i] = decl
			}
		}
	}
	return result
}

func (r *MySQLReader) withPGColumnTypes(table string, consume func([]string, []string, [][]interface{}) error) func([]string, []string, [][]interface{}) error {
	if !r.pgTypes {
		return consume
	}
	return func(cols, types []string, values [][]interface{}) error {
		return consume(cols, r.pgColumnTypes(table, cols, types), values)
	}
}
