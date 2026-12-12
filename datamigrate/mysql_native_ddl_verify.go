package datamigrate

import (
	"fmt"
	"slices"
	"strings"
)

// SHOW CREATE is the authority for generated expressions, index key parts,
// executable CHECKs and options. Compare tokens instead of reformatted SQL.
// AUTO_INCREMENT's live counter can move during load. Its column attribute,
// unlike the current counter, is always included.
func verifyNativeMySQLDDL(plan *nativeMySQLDDL, actual string, includeForeignKeys bool) error {
	if plan == nil {
		return fmt.Errorf("缺少 MySQL 表结构计划")
	}
	got, err := planNativeMySQLDDL(actual, plan.TargetSchema, plan.TargetSchema, plan.TargetTable, plan.targetVersion, plan.targetVersion, false)
	if err != nil {
		return fmt.Errorf("复核目标表 %s 结构: %w", plan.TargetTable, err)
	}
	// The first check occurs before any data is written. Once installed,
	// a counter can advance or no longer be rendered as an explicit option.
	if !includeForeignKeys && plan.AutoIncrement != "" && plan.AutoIncrement != "1" && plan.AutoIncrement != got.AutoIncrement {
		return fmt.Errorf("目标表 %s 的 AUTO_INCREMENT 起点与源表不一致", plan.TargetTable)
	}
	wantTokens, err := nativeDDLSignature(plan)
	if err != nil {
		return err
	}
	gotTokens, err := nativeDDLSignature(got)
	if err != nil {
		return err
	}
	if !slices.Equal(wantTokens, gotTokens) {
		return fmt.Errorf("目标表 %s 的列、索引、CHECK、分区或表选项与源表定义不一致", plan.TargetTable)
	}
	if includeForeignKeys {
		if len(plan.ForeignKeys) != len(got.ForeignKeys) {
			return fmt.Errorf("目标表 %s 的外键数量与源表不一致", plan.TargetTable)
		}
		for _, fk := range plan.ForeignKeys {
			if !slices.ContainsFunc(got.ForeignKeys, func(actual nativeMySQLForeignKey) bool {
				return actual.SQL == fk.SQL
			}) {
				return fmt.Errorf("目标表 %s 的外键 %s 与源表定义不一致", plan.TargetTable, fk.TargetName)
			}
		}
	}
	return nil
}

// MySQL 5.7 suppresses a charset's primary collation. MySQL 8 can
// restate the same table collation on every text column and add a redundant
// CHARACTER SET. Resolve those cases without dropping custom collations.
func nativeDefaultCollation(charset string, version int) string {
	switch strings.ToLower(charset) {
	case "utf8mb4":
		if version >= 80000 {
			return "utf8mb4_0900_ai_ci"
		}
		return "utf8mb4_general_ci"
	case "utf8", "utf8mb3":
		return "utf8mb3_general_ci"
	case "latin1":
		return "latin1_swedish_ci"
	case "ascii":
		return "ascii_general_ci"
	}
	return ""
}

func nativeCanonicalCharset(name string) string {
	v := strings.ToLower(name)
	if v == "utf8" || strings.HasPrefix(v, "utf8_") {
		return "utf8mb3" + v[len("utf8"):]
	}
	return v
}

func nativeDDLSignature(p *nativeMySQLDDL) ([]string, error) {
	version, err := nativeDDLVersion(p.targetVersion)
	if err != nil {
		return nil, err
	}
	ts, err := nativeDDLTokens(p.CreateSQL, version, version)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ts))
	defaultCollation := nativeDefaultCollation(p.Charset, version)
	collation := nativeCanonicalCharset(p.Collation)
	if collation == "" {
		collation = defaultCollation
	}
	options := false
	for i := 0; i < len(ts); i++ {
		t := ts[i]
		if t.depth == 0 && t.is(")") {
			options = true
		}
		if t.depth == 0 && t.is("PARTITION") {
			options = false
		}
		if options && t.depth == 0 && t.is("COLLATE") && i+2 < len(ts) && ts[i+1].is("=") && nativeCanonicalCharset(ts[i+2].value) == defaultCollation {
			i += 2
			continue
		}
		if !options && t.depth == 1 && t.is("CHARACTER") && i+3 < len(ts) && ts[i+1].is("SET") && ts[i+3].is("COLLATE") && nativeCanonicalCharset(ts[i+2].value) == nativeCanonicalCharset(p.Charset) {
			i += 2
			continue
		}
		if !options && t.depth == 1 && t.is("COLLATE") && i+1 < len(ts) {
			implicit := collation
			if i >= 3 && ts[i-3].is("CHARACTER") && ts[i-2].is("SET") && nativeCanonicalCharset(ts[i-1].value) != nativeCanonicalCharset(p.Charset) {
				implicit = nativeDefaultCollation(ts[i-1].value, version)
			}
			if nativeCanonicalCharset(ts[i+1].value) == implicit {
				i++
				continue
			}
		}
		if t.depth == 0 && t.is("AUTO_INCREMENT") && i+2 < len(ts) && ts[i+1].is("=") {
			i += 2
			continue
		}
		value := t.value
		if t.kind == 'w' {
			value = strings.ToUpper(t.value)
			if value == "UTF8" || strings.HasPrefix(value, "UTF8_") || value == "_UTF8" {
				value = strings.Replace(value, "UTF8", "UTF8MB3", 1)
			}
			// An 8.x server omits ordinary integer display widths. ZEROFILL
			// has formatting semantics and TINYINT(1) affects driver typing.
			if t.depth == 1 && i > 0 && ts[i-1].kind == 'q' && i+3 < len(ts) && ts[i+1].is("(") && ts[i+3].is(")") {
				switch value {
				case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "YEAR":
					zeroFill := false
					for j := i + 4; j < len(ts) && ts[j].depth == 1 && !ts[j].is(","); j++ {
						if ts[j].is("ZEROFILL") {
							zeroFill = true
							break
						}
					}
					if !zeroFill && !(value == "TINYINT" && ts[i+2].value == "1") {
						i += 3
					}
				}
			}
		}
		out = append(out, string(t.kind)+value)
	}
	return out, nil
}
