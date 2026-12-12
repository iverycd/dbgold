package datamigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type nativeInboundKey struct{ schema, child, name string }
type nativeConstraintName struct{ kind, name string }
type nativeConstraintCatalog struct {
	inbound map[string][]nativeInboundKey
	owners  map[nativeConstraintName]string
}

func (m *Migrator) nativeConstraintNames(t *nativeMySQLTable) []nativeConstraintName {
	var names []nativeConstraintName
	if !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "foreign_keys") {
		for _, fk := range t.ddl.ForeignKeys {
			if !m.crossExcluded("foreign_key", t.SourceTable, fk.Name) {
				names = append(names, nativeConstraintName{"FOREIGN KEY", fk.TargetName})
			}
		}
	}
	if !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "check_constraints") {
		for _, c := range t.ddl.Checks {
			names = append(names, nativeConstraintName{"CHECK", c.TargetName})
		}
	}
	return names
}

func (b nativePlanBatch) constraints(ctx context.Context, replacing map[string]*nativeMySQLTable) (nativeConstraintCatalog, error) {
	var result nativeConstraintCatalog
	if !b.bulk || b.cfg.skipTargetConstraintChecks() || b.cfg.Content == "data_only" {
		return result, nil
	}
	var parents, names []string
	for _, t := range b.active() {
		if t.oldDDL != "" {
			parents = append(parents, t.Target)
		}
	}
	if len(parents) > 0 {
		keys, err := b.mysqlNative.inboundKeys(ctx, "", parents)
		if isMigrationTaskError(err) {
			return result, err
		}
		if err != nil {
			// The per-table fallback will inspect references before asking
			// about constraint names, exactly as in the unbatched path.
			return result, nil
		}
		result.inbound = keys
	}
	for _, t := range b.active() {
		if err := b.mysqlNative.checkInbound(t, replacing, result.inbound); err != nil {
			b.blockPartitionTable(t.PartitionTableResult, err)
			continue
		}
		for _, c := range b.nativeConstraintNames(t) {
			names = append(names, c.name)
		}
	}
	if len(names) != 0 {
		slices.Sort(names)
		owners, err := b.mysqlNative.constraintOwners(ctx, slices.Compact(names))
		if isMigrationTaskError(err) {
			return result, err
		}
		result.owners = owners
	}
	return result, nil
}

// Filter on the referenced end only. A child in another schema, or one not
// being rebuilt, must still protect its parent from DROP. Do not use DISTINCT
// here: catalog collations can equate differently spelled schema or table names.
func (n *nativeMySQLRun) inboundKeys(ctx context.Context, parent string, names []string) (map[string][]nativeInboundKey, error) {
	query := "SELECT TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_SCHEMA=? AND REFERENCED_TABLE_NAME=?"
	args := []any{n.to.schema, parent}
	if len(names) > 0 {
		var filter string
		filter, args = nativeScope(n.to.schema, names)
		query = "SELECT REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME,TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_SCHEMA=? AND REFERENCED_TABLE_NAME IN " + filter
	}
	rows, err := n.dst.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := map[string][]nativeInboundKey{}
	for rows.Next() {
		var key nativeInboundKey
		schema := n.to.schema
		fields := []any{&key.schema, &key.child, &key.name}
		if len(names) > 0 {
			fields = append([]any{&schema, &parent}, fields...)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, err
		}
		if n.to.key(schema) == n.to.key(n.to.schema) {
			id := n.to.key(parent)
			keys[id] = append(keys[id], key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

// IN does not tell us which requested names matched a row. Even an exact
// match for "café" can also match "cafe" under the catalog collation. Do not
// infer the absence of the second owner from its spelling or constraint type.
func nativeConstraintNamesAmbiguous(names []string) bool {
	if len(names) < 2 {
		return false
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		key := strings.ToLower(strings.TrimRight(name, " "))
		if seen[key] || strings.ContainsFunc(name, func(r rune) bool { return r > 127 }) {
			return true
		}
		seen[key] = true
	}
	return false
}

// Resolve constraint names in the entire target namespace, including tables
// outside the rebuild set. Fall back to server-side equality for ambiguous
// collations. Never treat an interrupted batch as proof of absence.
func (n *nativeMySQLRun) constraintOwners(ctx context.Context, names []string) (map[nativeConstraintName]string, error) {
	owners := map[nativeConstraintName]string{}
	for batch := range slices.Chunk(names, partitionBatchSize) {
		filter, args := nativeScope(n.to.schema, batch)
		rows, err := n.dst.QueryContext(ctx, "SELECT CONSTRAINT_SCHEMA,TABLE_NAME,CONSTRAINT_TYPE,CONSTRAINT_NAME FROM information_schema.TABLE_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=? AND CONSTRAINT_TYPE IN ('FOREIGN KEY','CHECK') AND CONSTRAINT_NAME IN "+filter, args...)
		if err != nil {
			return nil, err
		}
		ambiguous := nativeConstraintNamesAmbiguous(batch)
		for rows.Next() {
			var schema, owner string
			var key nativeConstraintName
			if err := rows.Scan(&schema, &owner, &key.kind, &key.name); err != nil {
				rows.Close()
				return nil, err
			}
			if n.to.key(schema) != n.to.key(n.to.schema) {
				continue
			}
			if _, match := slices.BinarySearch(batch, key.name); ambiguous || !match {
				rows.Close()
				return nil, fmt.Errorf("目标约束 %s 名称需按目录排序规则复核", key.name)
			}
			if previous, exists := owners[key]; exists && previous != owner {
				rows.Close()
				return nil, fmt.Errorf("目标约束 %s 的所属表不唯一", key.name)
			}
			owners[key] = owner
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return owners, nil
}

func (m *Migrator) nativeExistingConstraints(ctx context.Context, t *nativeMySQLTable, replacing map[string]*nativeMySQLTable, catalog nativeConstraintCatalog) error {
	if m.cfg.skipTargetConstraintChecks() || m.cfg.Content == "data_only" {
		return nil
	}
	n := m.mysqlNative
	if t.oldDDL != "" {
		if catalog.inbound == nil {
			var err error
			catalog.inbound, err = n.inboundKeys(ctx, t.Target, nil)
			if err != nil {
				return err
			}
		}
		// A preceding table may have failed another check since prefetch.
		if err := n.checkInbound(t, replacing, catalog.inbound); err != nil {
			return err
		}
	}
	for _, key := range m.nativeConstraintNames(t) {
		owner, found := catalog.owners[key]
		if catalog.owners == nil {
			err := n.dst.QueryRowContext(ctx, "SELECT TABLE_NAME FROM information_schema.TABLE_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=? AND CONSTRAINT_NAME=? AND CONSTRAINT_TYPE=?", n.to.schema, key.name, key.kind).Scan(&owner)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			found = err == nil
		}
		if found && (t.oldDDL == "" || owner != t.Target) {
			return fmt.Errorf("目标表 %s 已有同名 %s 约束 %s", owner, key.kind, key.name)
		}
	}
	return nil
}

func (n *nativeMySQLRun) checkInbound(t *nativeMySQLTable, replacing map[string]*nativeMySQLTable, inbound map[string][]nativeInboundKey) error {
	for _, fk := range inbound[n.to.key(t.Target)] {
		other := replacing[fk.child]
		if fk.schema != n.to.schema || other == nil || other.Status == "blocked" {
			return fmt.Errorf("目标表被保留表 %s.%s 的外键 %s 引用，停止覆盖", fk.schema, fk.child, fk.name)
		}
	}
	return nil
}
