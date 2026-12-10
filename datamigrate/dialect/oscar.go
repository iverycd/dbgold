package dialect

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"dbgold/datamigrate/coldefault"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

// OscarDialect is deliberately separate from PostgresDialect. Similar-looking
// syntax is kept here so Oscar compatibility changes cannot affect PG targets.
type OscarDialect struct{}

func NewOscar() *OscarDialect        { return &OscarDialect{} }
func (d *OscarDialect) Name() string { return "oscar" }
func (d *OscarDialect) Caps() Capabilities {
	return Capabilities{UsesSequences: true, SupportsChangeOwner: true}
}

func (d *OscarDialect) QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (d *OscarDialect) QualifyTable(schema, table string) string {
	if schema == "" {
		return d.QuoteIdent(table)
	}
	return d.QuoteIdent(schema) + "." + d.QuoteIdent(table)
}

func (d *OscarDialect) MapType(col source.ColumnInfo, srcType string, opt TypeOpt) string {
	if mapper, ok := typemap.Get(srcType, "oscar"); ok {
		return mapper(col, opt.CharInLength, opt.UseNvarchar2)
	}
	return strings.ToUpper(col.DataType)
}

var oscarNumericLiteral = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)$`)

func (d *OscarDialect) CreateTableStatements(schema string, info *source.TableDDLInfo, srcType string, opt TypeOpt, name NameFunc) ([]Statement, error) {
	columns := make([]string, 0, len(info.Columns))
	for _, col := range info.Columns {
		mappedType := opt.TargetColumnTypes[col.Name]
		if mappedType == "" {
			mappedType = d.MapType(col, srcType, opt)
		}
		definition := d.QuoteIdent(name(col.Name)) + " " + mappedType
		if !col.IsNullable {
			definition += " NOT NULL"
		}
		if col.Default != nil && col.Extra != "auto_increment" {
			value := strings.TrimSpace(coldefault.Strip(srcType, *col.Default))
			switch {
			case srcType == "mysql" && oscarMySQLTextType(col.DataType) && !strings.Contains(strings.ToUpper(col.Extra), "DEFAULT_GENERATED"):
				// COLUMN_DEFAULT holds ordinary MySQL character defaults as raw
				// text. Keep keyword-like strings, quotes and spaces intact even
				// when the target type was promoted from VARCHAR to CLOB.
				definition += " DEFAULT '" + strings.ReplaceAll(*col.Default, "'", "''") + "'"
			case reBitLiteral.MatchString(value):
				bits, err := strconv.ParseUint(value[2:len(value)-1], 2, 64)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: invalid MySQL BIT default %q: %w", info.TableName, col.Name, value, err)
				}
				if mappedType != "BOOLEAN" {
					definition += " DEFAULT " + strconv.FormatUint(bits, 10)
				} else if bits != 0 {
					definition += " DEFAULT TRUE"
				} else {
					definition += " DEFAULT FALSE"
				}
			case mappedType == "BOOLEAN" && (value == "0" || value == "1"):
				if value == "1" {
					definition += " DEFAULT TRUE"
				} else {
					definition += " DEFAULT FALSE"
				}
			case oscarNumericLiteral.MatchString(value), isFunctionDefault(value):
				definition += " DEFAULT " + d.functionDefault(value)
			default:
				definition += " DEFAULT '" + strings.ReplaceAll(value, "'", "''") + "'"
			}
		}
		columns = append(columns, "  "+definition)
	}
	qualified := d.QualifyTable(schema, name(info.TableName))
	drop := "DROP TABLE IF EXISTS " + qualified
	if !opt.RestrictTableDrop {
		drop += " CASCADE"
	}
	return []Statement{
		{SQL: drop},
		{SQL: fmt.Sprintf("CREATE TABLE %s (\n%s\n)", qualified, strings.Join(columns, ",\n"))},
	}, nil
}

func oscarMySQLTextType(dataType string) bool {
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "char", "varchar", "enum", "set", "tinytext", "text", "mediumtext", "longtext", "json", "xml":
		return true
	default:
		return false
	}
}

func (d *OscarDialect) functionDefault(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "NOW()", "GETDATE()":
		return "CURRENT_TIMESTAMP"
	case "TRUE":
		return "TRUE"
	case "FALSE":
		return "FALSE"
	case "NULL":
		return "NULL"
	default:
		return value
	}
}

func (d *OscarDialect) SequenceName(seq source.SequenceInfo) string {
	return "SEQ_" + seq.TableName + "_" + seq.ColumnName
}

func (d *OscarDialect) IndexName(idx source.IndexInfo) string {
	if idx.IsPrimary {
		return "PK_" + idx.TableName
	}
	return idx.TableName + "_" + idx.IndexName
}

func (d *OscarDialect) SequenceStatements(schema string, seq source.SequenceInfo, _ string) []Statement {
	seqName := SequenceName(d, seq)
	qualifiedSeq := d.QualifyTable(schema, seqName)
	return []Statement{
		{SQL: "DROP SEQUENCE IF EXISTS " + qualifiedSeq},
		{SQL: fmt.Sprintf("CREATE SEQUENCE %s INCREMENT BY 1 START WITH %d", qualifiedSeq, seq.StartValue)},
		{SQL: fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT nextval('%s')", d.QualifyTable(schema, seq.TableName), d.QuoteIdent(seq.ColumnName), qualifiedSeq)},
	}
}

func quotedOscarColumns(d *OscarDialect, columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = d.QuoteIdent(column)
	}
	return strings.Join(quoted, ", ")
}

func (d *OscarDialect) IndexStatements(schema string, idx source.IndexInfo) []Statement {
	columns := strings.Join(orderedIndexColumns(d, idx), ", ")
	name := d.QuoteIdent(IndexName(d, idx))
	if idx.IsPrimary {
		return []Statement{{SQL: fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s PRIMARY KEY (%s)", d.QualifyTable(schema, idx.TableName), name, columns)}}
	}
	unique := ""
	if idx.IsUnique {
		unique = "UNIQUE "
	}
	return []Statement{{SQL: fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)", unique, name, d.QualifyTable(schema, idx.TableName), columns)}}
}

func (d *OscarDialect) ForeignKeyStatements(schema string, fk source.FKInfo) []Statement {
	sql := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s (%s)",
		d.QualifyTable(schema, fk.TableName), d.QuoteIdent(fk.ConstraintName), quotedOscarColumns(d, fk.Columns),
		d.QualifyTable(schema, fk.RefTable), quotedOscarColumns(d, fk.RefColumns))
	if fk.OnDelete != "" {
		sql += " ON DELETE " + fk.OnDelete
	}
	if fk.OnUpdate != "" {
		sql += " ON UPDATE " + fk.OnUpdate
	}
	return []Statement{{SQL: sql}}
}

func (d *OscarDialect) ViewStatements(schema string, view source.ViewInfo) []Statement {
	return []Statement{{SQL: "CREATE OR REPLACE VIEW " + d.QualifyTable(schema, view.ViewName) + " AS " + view.Definition}}
}

func (d *OscarDialect) CommentStatements(schema string, cm source.CommentInfo) []Statement {
	comment := strings.ReplaceAll(cm.Comment, "'", "''")
	if cm.ColumnName == "" {
		return []Statement{{SQL: fmt.Sprintf("COMMENT ON TABLE %s IS '%s'", d.QualifyTable(schema, cm.TableName), comment)}}
	}
	return []Statement{{SQL: fmt.Sprintf("COMMENT ON COLUMN %s.%s IS '%s'", d.QualifyTable(schema, cm.TableName), d.QuoteIdent(cm.ColumnName), comment)}}
}

func (d *OscarDialect) AdjustViewDefinition(definition string) string { return definition }
