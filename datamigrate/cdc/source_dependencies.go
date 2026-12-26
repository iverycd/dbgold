package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-mysql-org/go-mysql/replication"
)

// InnoDB does not write a separate row event for an FK cascade. Start at
// the effective children and walk towards their parents (also across schemas).
// Names stay separate: a quoted database or table may itself contain a dot.
type sourceTable struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

func (t sourceTable) String() string { return t.Schema + "." + t.Name }

type sourceDependency struct {
	Child    sourceTable `json:"child"`
	Parent   sourceTable `json:"parent"`
	Name     string      `json:"name"`
	OnUpdate string      `json:"on_update"`
	OnDelete string      `json:"on_delete"`
}

// Keep the table row even if no FK exists. A missing table, invisible parent,
// or a constraint without a visible referential rule is not proof of no FKs.
const sourceDependenciesSQL = `SELECT t.TABLE_SCHEMA,t.TABLE_NAME,f.CONSTRAINT_NAME,
 r.UNIQUE_CONSTRAINT_SCHEMA,r.REFERENCED_TABLE_NAME,r.UPDATE_RULE,r.DELETE_RULE
 FROM information_schema.TABLES t
 LEFT JOIN information_schema.TABLE_CONSTRAINTS f
   ON f.TABLE_SCHEMA=t.TABLE_SCHEMA AND f.TABLE_NAME=t.TABLE_NAME
   AND BINARY f.TABLE_SCHEMA=BINARY t.TABLE_SCHEMA AND BINARY f.TABLE_NAME=BINARY t.TABLE_NAME
   AND f.CONSTRAINT_TYPE='FOREIGN KEY'
 LEFT JOIN information_schema.REFERENTIAL_CONSTRAINTS r
   ON r.CONSTRAINT_SCHEMA=f.TABLE_SCHEMA AND r.TABLE_NAME=f.TABLE_NAME
   AND BINARY r.CONSTRAINT_SCHEMA=BINARY f.TABLE_SCHEMA AND BINARY r.TABLE_NAME=BINARY f.TABLE_NAME
   AND r.CONSTRAINT_NAME=f.CONSTRAINT_NAME
 WHERE t.TABLE_SCHEMA=? AND t.TABLE_TYPE='BASE TABLE' AND t.TABLE_NAME IN (`

func readDependencyBatch(ctx context.Context, db SourceMetadataReader, schema string, names []string) ([]sourceDependency, error) {
	missing := make(map[string]bool, len(names))
	args := []any{schema}
	for _, name := range names {
		missing[name] = true
		args = append(args, name)
	}
	// Avoid MySQL's single-name wildcard optimization.
	if len(names) == 1 {
		args = append(args, "")
	}
	query := sourceDependenciesSQL + strings.Repeat("?,", len(args)-2) + "?)"
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读取 MySQL 级联依赖失败: %w", err)
	}
	defer rows.Close()
	var result []sourceDependency
	for rows.Next() {
		var child sourceTable
		var name, parentDB, parent, update, del sql.NullString
		if err := rows.Scan(&child.Schema, &child.Name, &name, &parentDB, &parent, &update, &del); err != nil {
			return nil, err
		}
		if _, ok := missing[child.Name]; !ok || child.Schema != schema {
			continue
		}
		missing[child.Name] = false
		if !name.Valid {
			continue
		}
		if name.String == "" || parentDB.String == "" || parent.String == "" || !knownFKRule(update.String) || !knownFKRule(del.String) {
			return nil, fmt.Errorf("源表 %s 的外键 %s 级联规则缺失或不可识别", child, name.String)
		}
		dep := sourceDependency{Child: child, Parent: sourceTable{parentDB.String, parent.String}, Name: name.String, OnUpdate: update.String, OnDelete: del.String}
		if dep.parentActions(changeUpdate|changeDelete) != 0 {
			result = append(result, dep)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, name := range names {
		if missing[name] {
			return nil, fmt.Errorf("无法确认源表 %s.%s 的级联依赖，表不存在或元数据不可见", schema, name)
		}
	}
	return result, nil
}

func knownFKRule(rule string) bool {
	switch rule {
	case "CASCADE", "SET NULL", "SET DEFAULT", "RESTRICT", "NO ACTION":
		return true
	}
	return false
}

func readSourceDependencies(ctx context.Context, db SourceMetadataReader, database string, names []string) ([]sourceDependency, error) {
	pending := map[string][]string{}
	seen := make(map[sourceTable]bool)
	enqueue := func(t sourceTable) {
		if !seen[t] {
			seen[t] = true
			pending[t.Schema] = append(pending[t.Schema], t.Name)
		}
	}
	for _, name := range names {
		enqueue(sourceTable{database, name})
	}
	var result []sourceDependency
	for len(pending) > 0 {
		current := pending
		pending = map[string][]string{}
		for _, schema := range slices.Sorted(maps.Keys(current)) {
			batch := current[schema]
			slices.Sort(batch)
			for chunk := range slices.Chunk(batch, 256) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				edges, err := readDependencyBatch(ctx, db, schema, chunk)
				if err != nil {
					return nil, err
				}
				result = append(result, edges...)
			}
		}
		// A DELETE-only cascade cannot travel through an UPDATE-only edge.
		// Do not require access to catalogs outside the reachable action graph.
		for table := range sourceDependencyScope(database, names, result).watched {
			enqueue(table)
		}
	}
	slices.SortFunc(result, func(a, b sourceDependency) int {
		if n := strings.Compare(a.Child.Schema, b.Child.Schema); n != 0 {
			return n
		}
		if n := strings.Compare(a.Child.Name, b.Child.Name); n != 0 {
			return n
		}
		return strings.Compare(a.Name, b.Name)
	})
	return result, ctx.Err()
}

type sourceAction uint8

const (
	changeUpdate sourceAction = 1 << iota
	changeDelete
)

func (dep sourceDependency) parentActions(child sourceAction) sourceAction {
	var result sourceAction
	if child&changeUpdate != 0 {
		switch dep.OnUpdate {
		case "CASCADE", "SET NULL", "SET DEFAULT":
			result |= changeUpdate
		}
		switch dep.OnDelete {
		case "SET NULL", "SET DEFAULT":
			result |= changeDelete
		}
	}
	if child&changeDelete != 0 && dep.OnDelete == "CASCADE" {
		result |= changeDelete
	}
	return result
}

type sourceScope struct {
	selected map[sourceTable]bool
	watched  map[sourceTable]bool
	unsafe   map[sourceTable]sourceAction
}

// A child outside the migration can remove an inbound constraint without
// naming its parent in the DDL. Watch that child's DDL but not its ordinary DML.
func (scope sourceScope) watchInboundDDL(tables []TableInfo) {
	for _, t := range tables {
		for _, fk := range t.InboundForeignKeys {
			scope.watched[sourceTable{fk.Schema, fk.Table}] = true
		}
	}
}

// A path wholly inside the effective scope is checked by the target FK
// guard. If it leaves that scope even once, changes at the far end cannot be
// reconstructed from the selected row events, even if it re-enters later.
func sourceDependencyScope(database string, names []string, deps []sourceDependency) sourceScope {
	scope := sourceScope{selected: map[sourceTable]bool{}, watched: map[sourceTable]bool{}, unsafe: map[sourceTable]sourceAction{}}
	byChild := map[sourceTable][]sourceDependency{}
	for _, dep := range deps {
		byChild[dep.Child] = append(byChild[dep.Child], dep)
	}
	type step struct {
		table    sourceTable
		action   sourceAction
		external bool
	}
	var queue []step
	for _, name := range names {
		table := sourceTable{database, name}
		scope.selected[table] = true
		scope.watched[table] = true
		queue = append(queue, step{table, changeDelete | changeUpdate, false})
	}
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		for _, dep := range byChild[item.table] {
			action := dep.parentActions(item.action)
			if action == 0 {
				continue
			}
			scope.watched[dep.Parent] = true
			if !item.external && scope.selected[dep.Parent] {
				continue
			}
			action &^= scope.unsafe[dep.Parent]
			if action == 0 {
				continue
			}
			scope.unsafe[dep.Parent] |= action
			queue = append(queue, step{dep.Parent, action, true})
		}
	}
	return scope
}

func (scope sourceScope) rowImpact(table sourceTable, kind replication.EventType, cutover bool) error {
	if cutover && scope.selected[table] {
		return fmt.Errorf("指定表 %s 在停写边界之后仍有写入（%s）", table, kind)
	}
	action := scope.unsafe[table]
	switch kind {
	case replication.DELETE_ROWS_EVENTv0, replication.DELETE_ROWS_EVENTv1, replication.DELETE_ROWS_EVENTv2:
		action &= changeDelete
	case replication.UPDATE_ROWS_EVENTv0, replication.UPDATE_ROWS_EVENTv1, replication.UPDATE_ROWS_EVENTv2, replication.PARTIAL_UPDATE_ROWS_EVENT:
		action &= changeUpdate
	default:
		return nil
	}
	if action == 0 {
		return nil
	}
	return fmt.Errorf("源表 %s 的 %s 可能通过范围外外键级联修改有效表，binlog 不含独立的级联行事件", table, kind)
}

func (s *transactionState) loadDependencies(ctx context.Context, db *sql.DB, snapshot SourceSchemaSnapshot, cfg Config) error {
	names := slices.Sorted(maps.Keys(s.tables))
	// Older digests did not include the dependency graph. Merely reading
	// today's graph could miss an FK already dropped after the checkpoint.
	deps := snapshot.Dependencies
	if !snapshot.DependenciesKnown {
		var err error
		deps, err = readSourceDependencies(ctx, db, s.database, names)
		if err != nil {
			return err
		}
	}
	s.scope = sourceDependencyScope(s.database, names, deps)
	for _, t := range s.tables {
		s.scope.watchInboundDDL([]TableInfo{*t})
	}
	if snapshot.DependenciesKnown {
		return ctx.Err()
	}
	head, err := CurrentPosition(ctx, db)
	if err != nil {
		return err
	}
	cfg.SourceSchema = snapshot
	cfg.SourceSchema.Dependencies = deps
	cfg.TableNames = names
	return validateSchemaInterval(ctx, cfg, s.Position, head)
}
