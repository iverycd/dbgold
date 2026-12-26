// Package diff compares database catalogs and plans additive target DDL.
package diff

import (
	"context"
	"database/sql"
	"slices"

	"dbgold/datamigrate/source"
)

type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type Catalog struct {
	Product, Namespace, Identity, Mode string
	CaseMode, IdentifierLimit          int
	Tables                             map[string]*Table
	Occupied                           map[string]string
	TransactionalDDL                   bool
	// MySQL defaults are part of a preview, even if there is no target table.
	MySQLVersion, MySQLCharset, MySQLCollation string
	MySQLPageSize                              int
	MySQLExisting                              bool // true on the per-table copy used for projecting columns
	// Only name dependencies not represented by a detailed table are kept
	// here. They participate in the same preview digest as the definitions.
	Names *CatalogNames `json:",omitempty"`
	pg    pgCatalog
	mysql *mySQLConstraintInventory
}

type Table struct {
	Name, Identity, Comment, Unsupported string
	Engine, Charset, Collation           string
	MySQLRowFormat                       string `json:",omitempty"`
	Columns                              []Column
	Keys, Indexes                        []Key
}

type Column struct {
	source.ColumnInfo
	Collation, Charset, Unsupported string
}

type Key struct {
	GeneratedName                                                                           bool `json:",omitempty"`
	Name, Kind, Method, RefNamespace, RefTable, OnUpdate, OnDelete, Definition, Unsupported string
	Columns, RefColumns                                                                     []string
	Descending                                                                              []bool
	PrefixLengths                                                                           []int
}

const (
	Applicable = "applicable"
	Manual     = "manual"
)

type Change struct {
	ID             string   `json:"id"`
	Table          string   `json:"table"`
	Object         string   `json:"object,omitempty"`
	Kind           string   `json:"kind"`
	Status         string   `json:"status"`
	Reason         string   `json:"reason,omitempty"`
	Source         any      `json:"source,omitempty"`
	Expected       any      `json:"expected,omitempty"`
	Target         any      `json:"target,omitempty"`
	SQL            []string `json:"sql,omitempty"`
	DependsOn      []string `json:"depends_on,omitempty"`
	Order          int      `json:"order"`
	ExecutionOrder int      `json:"execution_order,omitempty"`
}

type Options struct {
	Tables                                   []string
	PreserveCase, CharInLength, UseNvarchar2 bool
	// MySQLColumnComment prepares an exact MODIFY using the target's full definition.
	MySQLColumnComment func(table, column, comment string) (string, error)
}

type Pair struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// Both the public list and request validation use the same product set.
var comparisonProducts = append([]string{"mysql", "dameng"}, source.PGFamilyProducts()...)

func SupportedPairs() []Pair {
	pairs := make([]Pair, 0, len(comparisonProducts)*len(comparisonProducts))
	for _, src := range comparisonProducts {
		for _, dst := range comparisonProducts {
			pairs = append(pairs, Pair{src, dst})
		}
	}
	return pairs
}

func SupportsPair(src, target string) bool {
	return slices.Contains(comparisonProducts, src) && slices.Contains(comparisonProducts, target)
}

func IsDamengPGPair(src, target string) bool {
	return src == "dameng" && source.IsPGFamily(target) || target == "dameng" && source.IsPGFamily(src)
}

func IsCrossMySQLTarget(src, target string) bool {
	return target == "mysql" && (src == "dameng" || source.IsPGFamily(src))
}
