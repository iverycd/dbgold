package dialect

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/source"
)

const typeIdentifier = `(?:[\pL_][\pL\pN_$]*|"(?:""|[^"\r\n\x00])+"|` + "`(?:``|[^`\\r\\n\\x00])+`" + `|\[(?:\]\]|[^\]\r\n\x00])+\])`

const typeModifier = `(?:[+-]?[0-9]+(?:\s+(?:CHAR|BYTE))?|[\pL_][\pL\pN_$]*|'(?:''|[^'\\\r\n\x00])*')`

var repairTypePattern = regexp.MustCompile(`(?i)^(?P<name>` + typeIdentifier + `(?:\s*\.\s*` + typeIdentifier + `){0,2}|DOUBLE\s+PRECISION|CHARACTER\s+VARYING|NATIONAL\s+(?:CHARACTER(?:\s+VARYING)?|CHAR(?:\s+VARYING)?|VARCHAR)|LONG\s+RAW|BIT\s+VARYING|BINARY\s+VARYING|INTERVAL\s+(?:YEAR|DAY))(?P<args>\s*\(\s*` + typeModifier + `(?:\s*,\s*` + typeModifier + `)*\s*\))?(?P<qualifier>\s+(?:UNSIGNED(?:\s+ZEROFILL)?|ZEROFILL|(?:WITH(?:\s+LOCAL)?|WITHOUT)\s+TIME\s+ZONE|TO\s+(?:MONTH|SECOND(?:\s*\(\s*[0-9]+\s*\))?)))?(?P<array>(?:\s*\[\s*\])*)$`)
var literalModifier = regexp.MustCompile(`'(?:''|[^'])*'`)
var typeSpace = regexp.MustCompile(`\s+`)
var typePunctuation = regexp.MustCompile(`\s*([(),.\[\]])\s*`)

// NormalizeRepairColumnType accepts a single type declaration, including
// qualified user-defined types, without accepting column or statement clauses.
func NormalizeRepairColumnType(input string) (string, error) {
	value := strings.TrimSpace(input)
	if value == "" || len(value) > 256 || !utf8.ValidString(value) || strings.ContainsAny(value, "\\\r\n\x00;") ||
		strings.Contains(value, "--") || strings.Contains(value, "/*") {
		return "", fmt.Errorf("请输入一个有效的目标列类型")
	}
	parts := repairTypePattern.FindStringSubmatch(value)
	if parts == nil {
		return "", fmt.Errorf("请输入单一目标列类型（如 DECIMAL(18,4)、VARCHAR(255) 或 schema.type）")
	}
	name := parts[1]
	plain := !strings.ContainsAny(name, "\"`[.")
	if plain {
		name = strings.ToUpper(typeSpace.ReplaceAllString(name, " "))
	}
	switch name {
	case "NULL", "NOT", "DEFAULT", "CHECK", "UNIQUE", "PRIMARY", "REFERENCES", "CONSTRAINT", "IDENTITY", "AS", "COLLATE":
		return "", fmt.Errorf("请输入目标列类型，列约束沿用原定义")
	}
	args := normalizeRepairTypeModifiers(parts[2])
	suffix := strings.ToUpper(typeSpace.ReplaceAllString(parts[3], " "))
	return name + args + suffix + typePunctuation.ReplaceAllString(parts[4], "$1"), nil
}

func normalizeRepairTypeModifiers(raw string) string {
	var result strings.Builder
	last := 0
	for _, span := range literalModifier.FindAllStringIndex(raw, -1) {
		result.WriteString(typePunctuation.ReplaceAllString(strings.ToUpper(raw[last:span[0]]), "$1"))
		result.WriteString(raw[span[0]:span[1]])
		last = span[1]
	}
	result.WriteString(typePunctuation.ReplaceAllString(strings.ToUpper(raw[last:]), "$1"))
	return result.String()
}

func tableColumnType(opt TypeOpt, col source.ColumnInfo, mapDefault func() (string, error)) (string, error) {
	if typ := opt.TargetColumnTypes[col.Name]; typ != "" {
		return typ, nil
	}
	return mapDefault()
}
