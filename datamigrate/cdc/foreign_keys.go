package cdc

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/lib/pq"
)

type foreignKey struct {
	Schema     string
	Table      string
	Name       string
	Columns    []string
	RefColumns []string
	OnUpdate   string
	OnDelete   string
}

// The referenced schema is the parent schema, so children from other schemas
// are visible to the extent allowed by the MySQL account. Such children aren't
// migrated in a single-schema job.
const sourceInboundForeignKeyRulesSQL = `SELECT CONSTRAINT_SCHEMA,TABLE_NAME,CONSTRAINT_NAME,
	UNIQUE_CONSTRAINT_SCHEMA,REFERENCED_TABLE_NAME,UPDATE_RULE,DELETE_RULE
	FROM information_schema.REFERENTIAL_CONSTRAINTS
	WHERE UNIQUE_CONSTRAINT_CATALOG = 'def' AND UNIQUE_CONSTRAINT_SCHEMA = ?`

const sourceInboundForeignKeyColumnsSQL = `SELECT CONSTRAINT_SCHEMA,TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME,
	REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME,COLUMN_NAME,REFERENCED_COLUMN_NAME,ORDINAL_POSITION
	FROM information_schema.KEY_COLUMN_USAGE
	WHERE REFERENCED_TABLE_SCHEMA = ?`

const maxSourceInboundForeignKeyTableFilters = 256

type sourceForeignKeyIdentity struct {
	schema string
	table  string
	name   string
}

type sourceForeignKeyActions struct {
	update string
	delete string
}

// LoadSourceInboundForeignKeys must run in the same metadata capture as the
// source columns. Empty and unknown inventories have different meanings.
func LoadSourceInboundForeignKeys(ctx context.Context, db SourceMetadataReader, database string, tables []TableInfo) error {
	if len(tables) == 0 {
		return ctx.Err()
	}
	selected := make(map[string]bool, len(tables))
	for i := range tables {
		selected[tables[i].Name] = true
		tables[i].InboundForeignKeys = nil
		tables[i].ForeignKeysKnown = false
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Finish and close the first result set before reading column metadata on
	// the snapshot transaction.
	rules, err := readSourceInboundForeignKeyRules(ctx, db, database, selected)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	var keysByParent map[string][]foreignKey
	if len(rules) > 0 {
		keysByParent, err = readSourceInboundForeignKeyColumns(ctx, db, database, selected, rules)
		if err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	for i := range tables {
		tables[i].InboundForeignKeys = keysByParent[tables[i].Name]
		tables[i].ForeignKeysKnown = true
	}
	return nil
}

func readSourceInboundForeignKeyRules(ctx context.Context, db SourceMetadataReader, database string, selected map[string]bool) (map[sourceForeignKeyIdentity]sourceForeignKeyActions, error) {
	rows, err := db.QueryContext(ctx, sourceInboundForeignKeyRulesSQL, database)
	if err != nil {
		return nil, fmt.Errorf("读取 MySQL 入向外键规则失败: %w", err)
	}
	defer rows.Close()
	rules := make(map[sourceForeignKeyIdentity]sourceForeignKeyActions)
	for rows.Next() {
		var id sourceForeignKeyIdentity
		var parentSchema, parent string
		var actions sourceForeignKeyActions
		if err = rows.Scan(&id.schema, &id.table, &id.name, &parentSchema, &parent, &actions.update, &actions.delete); err != nil {
			return nil, fmt.Errorf("读取 MySQL 入向外键规则失败: %w", err)
		}
		// The catalog's equality can be case-insensitive. Keep raw names and
		// match them byte for byte, as the original SQL did with BINARY.
		if parentSchema == database && selected[parent] {
			rules[id] = actions
		}
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("读取 MySQL 入向外键规则失败: %w", err)
	}
	return rules, nil
}

func sourceInboundForeignKeyColumnsQuery(database string, rules map[sourceForeignKeyIdentity]sourceForeignKeyActions) (string, []any) {
	args := []any{database}
	childTables := make(map[string]struct{})
	for id := range rules {
		childTables[id.table] = struct{}{}
		if len(childTables) > maxSourceInboundForeignKeyTableFilters {
			return sourceInboundForeignKeyColumnsSQL, args
		}
	}
	if len(childTables) == 0 {
		return sourceInboundForeignKeyColumnsSQL, args
	}
	// A child table name is part of the exact match key. Restricting these
	// names lets MySQL skip unrelated tables while still checking every schema.
	tables := slices.Sorted(maps.Keys(childTables))
	if len(tables) == 1 {
		// MySQL 5.7 can turn a single-element IN into a direct equality lookup
		// that folds the table name. An empty second candidate keeps the list form.
		tables = append(tables, "")
	}
	query := sourceInboundForeignKeyColumnsSQL + " AND TABLE_NAME IN (" + strings.Repeat("?,", len(tables)-1) + "?)"
	for _, table := range tables {
		args = append(args, table)
	}
	return query, args
}

func readSourceInboundForeignKeyColumns(ctx context.Context, db SourceMetadataReader, database string, selected map[string]bool, rules map[sourceForeignKeyIdentity]sourceForeignKeyActions) (map[string][]foreignKey, error) {
	query, args := sourceInboundForeignKeyColumnsQuery(database, rules)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读取 MySQL 入向外键列失败: %w", err)
	}
	defer rows.Close()
	type keyColumn struct {
		id          sourceForeignKeyIdentity
		childSchema string
		parent      string
		name        string
		refName     string
		ordinal     int
	}
	var columns []keyColumn
	for rows.Next() {
		var column keyColumn
		var parentSchema string
		if err = rows.Scan(&column.id.schema, &column.childSchema, &column.id.table, &column.id.name, &parentSchema,
			&column.parent, &column.name, &column.refName, &column.ordinal); err != nil {
			return nil, fmt.Errorf("读取 MySQL 入向外键列失败: %w", err)
		}
		if _, ok := rules[column.id]; ok && parentSchema == database && selected[column.parent] {
			columns = append(columns, column)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("读取 MySQL 入向外键列失败: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	// Preserve the previous binary ordering for the saved snapshot digest.
	slices.SortFunc(columns, func(a, b keyColumn) int {
		return cmp.Or(cmp.Compare(a.parent, b.parent), cmp.Compare(a.childSchema, b.childSchema),
			cmp.Compare(a.id.table, b.id.table), cmp.Compare(a.id.name, b.id.name), cmp.Compare(a.ordinal, b.ordinal))
	})
	keysByParent := make(map[string][]foreignKey)
	var current *foreignKey
	var currentParent string
	for _, column := range columns {
		if current == nil || currentParent != column.parent || current.Schema != column.childSchema ||
			current.Table != column.id.table || current.Name != column.id.name {
			actions := rules[column.id]
			keys := append(keysByParent[column.parent], foreignKey{Schema: column.childSchema, Table: column.id.table, Name: column.id.name,
				OnUpdate: actions.update, OnDelete: actions.delete})
			keysByParent[column.parent] = keys
			current = &keys[len(keys)-1]
			currentParent = column.parent
		}
		current.Columns = append(current.Columns, column.name)
		current.RefColumns = append(current.RefColumns, column.refName)
	}
	return keysByParent, nil
}

func canReferenceChangedKey(t *TableInfo, before, after []any) bool {
	for _, columns := range [][]int{t.PrimaryKey, t.AutoIncrement} {
		for _, index := range columns {
			if index >= 0 && index < len(before) && index < len(after) && !reflect.DeepEqual(before[index], after[index]) {
				return true
			}
		}
	}
	for _, index := range t.UniqueIndexes {
		if columnsChanged(t, index.Columns, before, after) {
			return true
		}
	}
	return t.LocatorStrategy != LocatorFullRow && locatorChanged(t, before, after)
}

func columnsChanged(t *TableInfo, columns []string, before, after []any) bool {
	for _, column := range columns {
		i := columnIndex(t, column)
		if i >= 0 && i < len(before) && i < len(after) && !reflect.DeepEqual(before[i], after[i]) {
			return true
		}
	}
	return false
}

func changesReferencedColumns(t *TableInfo, rule foreignKey, ch Change) bool {
	return ch.Action == "delete" || (ch.Action == "update" && columnsChanged(t, rule.RefColumns, ch.Before, ch.After))
}

func fkAction(rule foreignKey, operation string) string {
	if operation == "delete" {
		return rule.OnDelete
	}
	return rule.OnUpdate
}

func fkMutatesChild(action string) bool {
	return action != "NO ACTION" && action != "RESTRICT"
}

func sourceChildInScope(cfg Config, rule foreignKey) bool {
	if rule.Schema != cfg.SourceDatabase {
		return false
	}
	if cfg.TableNames == nil {
		return true
	}
	for _, table := range cfg.TableNames {
		if rule.Table == table {
			return true
		}
	}
	return false
}

// Read FK actions and pair child/parent attributes by their catalog ordinals.
// Parsing the ordinals avoids dependencies on server-version-specific array
// helper expressions in the catalog dialect of supported PG derivatives.
const postgresInboundForeignKeysSQL = `SELECT f.oid,nc.nspname,c.relname,f.conname,f.confupdtype,f.confdeltype,
	f.conkey::text,f.confkey::text,ca.attnum,ca.attname,pa.attnum,pa.attname,
	(current_setting('session_replication_role') <> 'replica' AND NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger trg WHERE trg.tgconstraint=f.oid AND trg.tgenabled NOT IN ('O','A')
	))
	FROM pg_catalog.pg_constraint f
	JOIN pg_catalog.pg_class p ON p.oid=f.confrelid
	JOIN pg_catalog.pg_namespace np ON np.oid=p.relnamespace
	JOIN pg_catalog.pg_class c ON c.oid=f.conrelid
	JOIN pg_catalog.pg_namespace nc ON nc.oid=c.relnamespace
	JOIN pg_catalog.pg_attribute ca ON ca.attrelid=c.oid AND ca.attnum=ANY(f.conkey)
	JOIN pg_catalog.pg_attribute pa ON pa.attrelid=p.oid AND pa.attnum=ANY(f.confkey)
	WHERE f.contype='f' AND np.nspname=$1 AND p.relname=$2
	ORDER BY f.oid`

type postgresForeignKey struct {
	rule    foreignKey
	enabled bool
}

func postgresFKAction(action string) string {
	switch action {
	case "a":
		return "NO ACTION"
	case "r":
		return "RESTRICT"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	default:
		return action
	}
}

func readPostgresInboundForeignKeys(ctx context.Context, tx *sql.Tx, schema, table string) ([]postgresForeignKey, error) {
	rows, err := tx.QueryContext(ctx, postgresInboundForeignKeysSQL, schema, table)
	if err != nil {
		return nil, fmt.Errorf("核对目标表 %s.%s 的入向外键失败: %w", schema, table, err)
	}
	defer rows.Close()
	type constraint struct {
		rule                          postgresForeignKey
		childOrdinals, parentOrdinals []int64
		childNames, parentNames       map[int64]string
	}
	var constraints []*constraint
	var previousID int64 = -1
	var current *constraint
	for rows.Next() {
		var id, childOrdinal, parentOrdinal int64
		var fk postgresForeignKey
		var childName, parentName string
		var childKey, parentKey []int64
		err = rows.Scan(&id, &fk.rule.Schema, &fk.rule.Table, &fk.rule.Name, &fk.rule.OnUpdate, &fk.rule.OnDelete,
			pq.Array(&childKey), pq.Array(&parentKey), &childOrdinal, &childName, &parentOrdinal, &parentName, &fk.enabled)
		if err != nil {
			return nil, err
		}
		if id != previousID {
			fk.rule.OnUpdate = postgresFKAction(fk.rule.OnUpdate)
			fk.rule.OnDelete = postgresFKAction(fk.rule.OnDelete)
			current = &constraint{rule: fk, childOrdinals: childKey, parentOrdinals: parentKey, childNames: map[int64]string{}, parentNames: map[int64]string{}}
			constraints = append(constraints, current)
			previousID = id
		}
		current.childNames[childOrdinal] = childName
		current.parentNames[parentOrdinal] = parentName
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	result := make([]postgresForeignKey, 0, len(constraints))
	for _, constraint := range constraints {
		if len(constraint.childOrdinals) == 0 || len(constraint.parentOrdinals) != len(constraint.childOrdinals) {
			return nil, fmt.Errorf("目标外键 %s 的列元数据不完整", constraint.rule.rule.Name)
		}
		for i, child := range constraint.childOrdinals {
			childName := constraint.childNames[child]
			parentName := constraint.parentNames[constraint.parentOrdinals[i]]
			if childName == "" || parentName == "" {
				return nil, fmt.Errorf("目标外键 %s 的列元数据不完整", constraint.rule.rule.Name)
			}
			constraint.rule.rule.Columns = append(constraint.rule.rule.Columns, childName)
			constraint.rule.rule.RefColumns = append(constraint.rule.rule.RefColumns, parentName)
		}
		result = append(result, constraint.rule)
	}
	return result, nil
}

func mappedForeignKey(cfg Config, rule foreignKey) foreignKey {
	result := rule
	result.Schema, result.Table = targetSchemaName(cfg), targetObjectName(cfg, rule.Table)
	result.Columns, result.RefColumns = nil, nil
	for i, column := range rule.Columns {
		result.Columns = append(result.Columns, targetObjectName(cfg, column))
		result.RefColumns = append(result.RefColumns, targetObjectName(cfg, rule.RefColumns[i]))
	}
	return result
}

func fkSignature(rule foreignKey, action string) string {
	pairs := make([]string, len(rule.Columns))
	for i, column := range rule.Columns {
		pairs[i] = column + "\x00" + rule.RefColumns[i]
	}
	sort.Strings(pairs)
	return strings.Join(append([]string{rule.Schema, rule.Table, action}, pairs...), "\x00")
}

func setApplierForeignKeyScope(applier targetApplier, tables []TableInfo) {
	switch a := applier.(type) {
	case *PostgresApplier:
		a.cfg.TableNames = tableNames(tables)
		a.foreignKeyTables = tableMap(tables)
	case *DamengApplier:
		a.cfg.TableNames = tableNames(tables)
	}
}

type pgForeignKeyVisit struct {
	table, action, columns string
}
type pgForeignKeyChecks struct {
	rules          map[string][]postgresForeignKey
	lockedChildren map[string]bool
	visited        map[pgForeignKeyVisit]bool
}

func (a *PostgresApplier) checkForeignKeyActions(ctx context.Context, tx *sql.Tx, ch Change, checks *pgForeignKeyChecks) error {
	if !ch.Table.ForeignKeysKnown || (ch.Action != "update" && ch.Action != "delete") {
		return nil
	}
	changed := make(map[string]bool)
	if ch.Action == "update" {
		for i, name := range ch.Table.Columns {
			if i < len(ch.Before) && i < len(ch.After) && !reflect.DeepEqual(ch.Before[i], ch.After[i]) {
				changed[name] = true
			}
		}
		if len(changed) == 0 {
			return nil
		}
	}
	return a.checkCascade(ctx, tx, ch.Table, ch.Action, changed, checks)
}

func (a *PostgresApplier) checkCascade(ctx context.Context, tx *sql.Tx, table *TableInfo, operation string, changed map[string]bool, checks *pgForeignKeyChecks) error {
	var columns []string
	for _, column := range table.Columns {
		if changed[column] {
			columns = append(columns, column)
		}
	}
	visit := pgForeignKeyVisit{table.Name, operation, strings.Join(columns, "\x00")}
	if checks.visited[visit] {
		return nil
	}
	checks.visited[visit] = true

	rules, loaded := checks.rules[table.Name]
	if !loaded {
		var err error
		rules, err = readPostgresInboundForeignKeys(ctx, tx, a.schema, a.name(table.Name))
		if err != nil {
			return err
		}
		checks.rules[table.Name] = rules
	}
	touches := func(refColumns []string, changed map[string]bool) bool {
		if operation == "delete" {
			return true
		}
		for _, col := range refColumns {
			if changed[col] {
				return true
			}
		}
		return false
	}
	mappedChanged := make(map[string]bool, len(changed))
	for name := range changed {
		mappedChanged[a.name(name)] = true
	}
	expected := make(map[string]foreignKey)
	for _, rule := range table.InboundForeignKeys {
		action := fkAction(rule, operation)
		if sourceChildInScope(a.cfg, rule) && fkMutatesChild(action) && touches(rule.RefColumns, changed) {
			expected[fkSignature(mappedForeignKey(a.cfg, rule), action)] = rule
		}
	}
	for _, rule := range rules {
		action := fkAction(rule.rule, operation)
		if !fkMutatesChild(action) || !touches(rule.rule.RefColumns, mappedChanged) {
			continue
		}
		key := fkSignature(rule.rule, action)
		sourceRule, exists := expected[key]
		if !exists || !rule.enabled {
			return fmt.Errorf("目标表 %s 的入向外键 %s.%s (%s) 级联动作 %s 与源端不一致或未启用", table.Name, rule.rule.Schema, rule.rule.Table, rule.rule.Name, action)
		}
		if err := a.lockCascadeChild(ctx, tx, sourceRule.Table, checks); err != nil {
			return err
		}
		if child := a.foreignKeyTables[sourceRule.Table]; child != nil {
			childOperation := "update"
			if operation == "delete" && action == "CASCADE" {
				childOperation = "delete"
			}
			childChanged := make(map[string]bool, len(sourceRule.Columns))
			for i, col := range sourceRule.Columns {
				if action != "CASCADE" || changed[sourceRule.RefColumns[i]] {
					childChanged[col] = true
				}
			}
			if err := a.checkCascade(ctx, tx, child, childOperation, childChanged, checks); err != nil {
				return err
			}
		}
		delete(expected, key)
	}
	for _, rule := range expected {
		return fmt.Errorf("目标表 %s 缺少与源入向外键 %s.%s (%s) 匹配的 %s 级联规则", table.Name, rule.Schema, rule.Table, rule.Name, fkAction(rule, operation))
	}
	return nil
}

func (a *PostgresApplier) lockCascadeChild(ctx context.Context, tx *sql.Tx, child string, checks *pgForeignKeyChecks) error {
	if checks.lockedChildren[child] {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+a.qualified(child)+" IN ROW EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("锁定目标级联子表 %s: %w", child, err)
	}
	if err := checkTargetBusinessTriggers(ctx, tx, a.cfg, []TableInfo{{Name: child}}); err != nil {
		return err
	}
	checks.lockedChildren[child] = true
	return nil
}

const damengInboundConstraintSQL = `SELECT c.OWNER,c.TABLE_NAME,c.CONSTRAINT_NAME
	FROM DBA_CONSTRAINTS c JOIN DBA_CONSTRAINTS p ON p.OWNER=c.R_OWNER AND p.CONSTRAINT_NAME=c.R_CONSTRAINT_NAME
	WHERE p.OWNER=? AND p.TABLE_NAME=? AND c.CONSTRAINT_TYPE='R' AND ROWNUM=1`

func (r *damengRow) guardIdentityReplacement(ctx context.Context, tx damengDMLExecutor) error {
	if r.identityReplacementChecked {
		return nil
	}
	// ALL_CONSTRAINTS can hide child tables owned by other schemas. A row
	// replacement needs authoritative evidence, including such references.
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+r.qualified()+" IN EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("锁定达梦 IDENTITY 替换目标表 %s: %w", r.qualified(), err)
	}
	var owner, table, name string
	err := tx.QueryRowContext(ctx, damengInboundConstraintSQL, r.applier.schema, r.applier.name(r.table.Name)).Scan(&owner, &table, &name)
	if err == sql.ErrNoRows {
		r.identityReplacementChecked = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法核验达梦 IDENTITY 替换的入向外键，已保留检查点: %w", err)
	}
	return fmt.Errorf("达梦表 %s 存在入向外键 %s.%s (%s)，禁止通过删除重插替换 IDENTITY", r.qualified(), owner, table, name)
}

func (r *damengRow) checkForeignKeyUpdate(ch Change) error {
	if !r.table.ForeignKeysKnown {
		if r.applier.checkpointGuard != nil && (canReferenceChangedKey(r.table, ch.Before, ch.After) || r.identityChanged(ch.Before, ch.After)) {
			return fmt.Errorf("达梦表 %s 的旧检查点缺少可信的入向外键信息，禁止更新可能被引用的键，请重新建立增量起点", r.table.Name)
		}
		return nil
	}
	for _, rule := range r.table.InboundForeignKeys {
		if sourceChildInScope(r.applier.cfg, rule) && fkMutatesChild(rule.OnUpdate) && changesReferencedColumns(r.table, rule, ch) {
			return fmt.Errorf("达梦不支持表 %s 的源入向外键 %s.%s (%s) 所需的 ON UPDATE %s，已保留检查点", r.table.Name, rule.Schema, rule.Table, rule.Name, rule.OnUpdate)
		}
	}
	return nil
}
