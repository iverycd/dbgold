package datamigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/mysqltrigger"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

// MySQL hides trigger rows from accounts without TRIGGER. Treat an empty
// catalog as evidence of absence only after proving visibility for this table.
func (p nativeMySQLProfile) triggerGrantee() (string, error) {
	i := strings.LastIndexByte(p.user, '@')
	if i < 0 {
		return "", fmt.Errorf("无法识别 MySQL 当前账号")
	}
	return "'" + p.user[:i] + "'@'" + p.user[i+1:] + "'", nil
}

func (p nativeMySQLProfile) triggerAccess(ctx context.Context, db *sql.DB, table string) error {
	grantee, err := p.triggerGrantee()
	if err != nil {
		return err
	}
	var allowed bool
	err = db.QueryRowContext(ctx, `SELECT
	 EXISTS(SELECT 1 FROM information_schema.USER_PRIVILEGES WHERE GRANTEE=? AND PRIVILEGE_TYPE='TRIGGER')
	 OR EXISTS(SELECT 1 FROM information_schema.SCHEMA_PRIVILEGES WHERE GRANTEE=? AND PRIVILEGE_TYPE='TRIGGER' AND TABLE_SCHEMA=?)
	 OR EXISTS(SELECT 1 FROM information_schema.TABLE_PRIVILEGES WHERE GRANTEE=? AND PRIVILEGE_TYPE='TRIGGER' AND TABLE_SCHEMA=? AND TABLE_NAME=?)`, grantee, grantee, p.schema, grantee, p.schema, table).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("无法确认账号 %s 对 %s.%s 的 TRIGGER 权限", p.user, p.schema, table)
	}
	return nil
}

type nativeMySQLTrigger struct {
	name, target, sourceDDL, sql, previous string
	session                                repair.NativeMySQLPlan
	dependencies                           []string
}

// A schema or global grant proves visibility for the whole batch. Accounts
// relying on per-table grants still use the original table-specific probe.
func (b nativePlanBatch) triggerVisibility(ctx context.Context, targetSide bool) error {
	db, profile, name := b.mysqlNative.catalogSide(targetSide)
	label := "源"
	if targetSide {
		label = "目标"
	}
	if b.bulk && len(b.active()) > 0 {
		grantee, err := profile.triggerGrantee()
		if err == nil {
			var allowed bool
			err = db.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM information_schema.USER_PRIVILEGES WHERE GRANTEE=? AND PRIVILEGE_TYPE='TRIGGER')
 OR EXISTS(SELECT 1 FROM information_schema.SCHEMA_PRIVILEGES WHERE GRANTEE=? AND PRIVILEGE_TYPE='TRIGGER' AND TABLE_SCHEMA=?)`, grantee, grantee, profile.schema).Scan(&allowed)
			if isMigrationTaskError(err) || err == nil && allowed {
				return err
			}
		}
	}
	return b.each(ctx, func(t *nativeMySQLTable) error {
		if err := profile.triggerAccess(ctx, db, name(t)); err != nil {
			return fmt.Errorf("无法核对%s触发器: %w", label, err)
		}
		return nil
	})
}

func (b nativePlanBatch) loadConditions(ctx context.Context, targets map[string]nativeTableInfo) error {
	if err := b.triggerVisibility(ctx, true); err != nil {
		return err
	}
	if b.bulk {
		n := b.mysqlNative
		var names []string
		for _, t := range b.active() {
			if engine := targets[t.Target].engine; engine != "InnoDB" {
				b.blockPartitionTable(t.PartitionTableResult, fmt.Errorf("目标表 %s.%s 使用 %s，无法确认按批回滚，写入需要 InnoDB", n.to.schema, t.Target, engine))
				continue
			}
			names = append(names, t.Target)
		}
		if len(names) == 0 {
			return ctx.Err()
		}
		hits, err := n.insertTriggers(ctx, names)
		if isMigrationTaskError(err) {
			return err
		}
		if err == nil {
			return b.each(ctx, func(t *nativeMySQLTable) error {
				if trigger, ok := hits[n.to.key(t.Target)]; ok {
					return fmt.Errorf("目标表 %s.%s 存在 INSERT 触发器 %s，无法保证原值和写入范围", n.to.schema, t.Target, trigger)
				}
				return nil
			})
		}
	}
	return b.each(ctx, func(t *nativeMySQLTable) error {
		return b.writer.(*target.MySQLWriter).CheckMySQLLoad(ctx, t.Target)
	})
}

func (n *nativeMySQLRun) insertTriggers(ctx context.Context, names []string) (map[string]string, error) {
	filter, args := nativeScope(n.to.schema, names)
	rows, err := n.dst.QueryContext(ctx, `SELECT TRIGGER_SCHEMA,EVENT_OBJECT_TABLE,TRIGGER_NAME FROM information_schema.TRIGGERS
 WHERE TRIGGER_SCHEMA=? AND EVENT_MANIPULATION='INSERT' AND EVENT_OBJECT_TABLE IN `+filter+` ORDER BY TRIGGER_NAME`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := map[string]string{}
	for rows.Next() {
		var schema, table, trigger string
		if err := rows.Scan(&schema, &table, &trigger); err != nil {
			return nil, err
		}
		if n.to.key(schema) == n.to.key(n.to.schema) {
			if _, ok := hits[n.to.key(table)]; !ok {
				hits[n.to.key(table)] = trigger
			}
		}
	}
	return hits, rows.Err()
}

type nativeTriggerMetadata struct {
	name, timing, event, body, mode, definer, charset, collation string
	order                                                        int
}

func (b nativePlanBatch) triggers(ctx context.Context) error {
	if err := b.triggerVisibility(ctx, false); err != nil {
		return err
	}
	var byTable map[string][]nativeTriggerMetadata
	if b.bulk {
		var names []string
		for _, t := range b.active() {
			names = append(names, t.SourceTable)
		}
		if len(names) == 0 {
			return ctx.Err()
		}
		var err error
		byTable, err = b.readNativeTriggers(ctx, "", names)
		if isMigrationTaskError(err) {
			return err
		}
	}
	return b.each(ctx, func(t *nativeMySQLTable) error {
		data := byTable
		if data == nil {
			var err error
			data, err = b.readNativeTriggers(ctx, t.SourceTable, nil)
			if err != nil {
				return fmt.Errorf("读取源触发器: %w", err)
			}
		}
		return b.prepareNativeTriggers(ctx, t, data[t.SourceTable])
	})
}

func (m *Migrator) readNativeTriggers(ctx context.Context, table string, names []string) (map[string][]nativeTriggerMetadata, error) {
	n := m.mysqlNative
	const fields = "TRIGGER_NAME,ACTION_TIMING,EVENT_MANIPULATION,ACTION_STATEMENT,SQL_MODE,DEFINER,CHARACTER_SET_CLIENT,COLLATION_CONNECTION,ACTION_ORDER"
	query := "SELECT " + fields + " FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=? AND EVENT_OBJECT_TABLE=? ORDER BY ACTION_TIMING,EVENT_MANIPULATION,ACTION_ORDER,TRIGGER_NAME"
	args := []any{n.from.schema, table}
	var selected map[string]string
	if len(names) > 0 {
		// Match the server's table identity, but keep the selected spelling
		// for exclusions and for attaching the trigger to its source table.
		selected = make(map[string]string, len(names))
		for _, name := range names {
			key := n.from.key(name)
			if prior, ok := selected[key]; ok && prior != name {
				return nil, fmt.Errorf("源触发器所属表 %s 与 %s 名称冲突，需逐表复核", prior, name)
			}
			selected[key] = name
		}
		var filter string
		filter, args = nativeScope(n.from.schema, names)
		query = "SELECT TRIGGER_SCHEMA,EVENT_OBJECT_TABLE," + fields + " FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=? AND EVENT_OBJECT_TABLE IN " + filter + " ORDER BY EVENT_OBJECT_TABLE,ACTION_TIMING,EVENT_MANIPULATION,ACTION_ORDER,TRIGGER_NAME"
	}
	rows, err := n.src.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := map[string][]nativeTriggerMetadata{}
	for rows.Next() {
		var x nativeTriggerMetadata
		schema := n.from.schema
		dest := []any{&x.name, &x.timing, &x.event, &x.body, &x.mode, &x.definer, &x.charset, &x.collation, &x.order}
		if len(names) > 0 {
			dest = append([]any{&schema, &table}, dest...)
		}
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		if selected != nil {
			var ok bool
			if table, ok = selected[n.from.key(table)]; !ok {
				continue
			}
		}
		if n.from.key(schema) == n.from.key(n.from.schema) && !m.crossExcluded("trigger", table, x.name) {
			results[table] = append(results[table], x)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (m *Migrator) prepareNativeTriggers(ctx context.Context, t *nativeMySQLTable, list []nativeTriggerMetadata) error {
	n := m.mysqlNative
	var err error
	if len(list) == 0 {
		return nil
	}
	if err = n.to.triggerAccess(ctx, n.dst, t.Target); err != nil {
		return fmt.Errorf("无法核对目标触发器: %w", err)
	}
	var previous, group string
	var order int
	for _, x := range list {
		if (x.timing != "BEFORE" && x.timing != "AFTER") || (x.event != "INSERT" && x.event != "UPDATE" && x.event != "DELETE") {
			return fmt.Errorf("触发器 %s 时机或事件无效", x.name)
		}
		if group != x.timing+x.event {
			group = x.timing + x.event
			previous = ""
			order = 0
		}
		if x.order <= order {
			return fmt.Errorf("触发器 %s 执行顺序不明确", x.name)
		}
		order = x.order
		tr := nativeMySQLTrigger{name: x.name, target: m.objName(x.name), previous: previous, session: n.session()}
		tr.session.Definer = n.to.user
		tr.session.SQLMode = x.mode
		if strings.HasPrefix(n.to.version, "8.") {
			// MySQL 8 removed NO_AUTO_CREATE_USER. It governs GRANT, which cannot
			// occur in trigger programs, so dropping that flag cannot change the DML.
			tr.session.SQLMode = strings.Join(slices.DeleteFunc(strings.Split(x.mode, ","), func(v string) bool { return v == "NO_AUTO_CREATE_USER" }), ",")
		}
		tr.session.Charset = nativeCharset(x.charset, n.to.version)
		tr.session.Collation = nativeCharset(x.collation, n.to.version)
		if err = n.checkNativeCapabilities(ctx, &nativeMySQLDDL{Charsets: []string{tr.session.Charset}, Collation: tr.session.Collation}); err != nil {
			return fmt.Errorf("触发器 %s: %w", x.name, err)
		}
		// Check combinations as well as individual charsets. In particular,
		// 5.7 compatibility modes need not exist on the target server.
		key := "trigger-session:" + repair.Hash(tr.session)
		if !n.supported[key] {
			if err = m.writer.(*target.MySQLWriter).CheckNativeMySQLSession(ctx, n.to.schema, &tr.session); err != nil {
				return fmt.Errorf("触发器 %s 的创建环境不兼容: %w", x.name, err)
			}
			n.supported[key] = true
		}
		body, refs, err := mysqltrigger.RewriteNative(x.body, x.mode, n.from.schema, n.to.schema, m.cfg.LowerCaseNames)
		if err != nil {
			return fmt.Errorf("触发器 %s: %w", x.name, err)
		}
		var existing string
		err = n.dst.QueryRowContext(ctx, "SELECT EVENT_OBJECT_TABLE FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=? AND TRIGGER_NAME=?", n.to.schema, tr.target).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (m.cfg.objectMode() || t.oldDDL == "" || existing != t.Target) {
			return fmt.Errorf("触发器 %s 与已有目标触发器重名，已保留 %s", x.name, existing)
		}
		for _, ref := range refs {
			if ref.Kind == "table" {
				if !slices.Contains(tr.dependencies, ref.Name) {
					tr.dependencies = append(tr.dependencies, ref.Name)
				}
				continue
			}
			const lookup = "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=? AND ROUTINE_NAME=? AND ROUTINE_TYPE=?"
			var count int
			if ref.Kind == "function" && !ref.Qualified {
				if err = n.src.QueryRowContext(ctx, lookup, n.from.schema, ref.Name, "FUNCTION").Scan(&count); err != nil {
					return err
				}
				if count == 0 {
					continue
				}
			}
			if err = n.dst.QueryRowContext(ctx, lookup, n.to.schema, ref.Name, strings.ToUpper(ref.Kind)).Scan(&count); err != nil {
				return err
			}
			if count == 0 {
				return fmt.Errorf("触发器 %s 依赖的 %s %s 在目标库不存在或不可见", x.name, ref.Kind, ref.Name)
			}
		}
		tr.sourceDDL, err = m.reader.(*source.MySQLReader).NativeTriggerDDL(ctx, x.name)
		if err != nil {
			return fmt.Errorf("读取源触发器 %s 定义: %w", x.name, err)
		}
		position := ""
		if previous != "" {
			position = " FOLLOWS " + nativeIdent(previous)
		}
		tr.sql = fmt.Sprintf("CREATE DEFINER=CURRENT_USER TRIGGER %s %s %s ON %s FOR EACH ROW%s %s", nativeQualified(n.to.schema, tr.target), x.timing, x.event, nativeQualified(n.to.schema, t.Target), position, body)
		if !strings.HasPrefix(tr.session.Charset, "utf8") && strings.ContainsFunc(tr.sql, func(r rune) bool { return r > 127 }) {
			return fmt.Errorf("触发器 %s 使用 %s，无法安全重放非 ASCII 文本", x.name, x.charset)
		}
		t.TriggerDefiners = append(t.TriggerDefiners, fmt.Sprintf("%s: %s → %s", x.name, x.definer, n.to.user))
		t.triggers = append(t.triggers, tr)
		previous = tr.target
	}
	return nil
}

// When a dependency is selected, its own failure takes precedence over an
// old same-named object on the target. Unselected tables are never migrated.
func (m *Migrator) checkNativeDependencies(ctx context.Context, bulk bool) error {
	n := m.mysqlNative
	replacing := make(map[string]*nativeMySQLTable)
	for _, t := range n.tables {
		if t.oldDDL != "" {
			replacing[t.Target] = t
		}
	}
	for names := range slices.Chunk(n.order, partitionBatchSize) {
		batch := nativePlanBatch{m, names, bulk}
		catalog, err := batch.constraints(ctx, replacing)
		if err != nil {
			return err
		}
		if err := batch.each(ctx, func(t *nativeMySQLTable) error {
			if err := m.nativeExistingConstraints(ctx, t, replacing, catalog); err != nil {
				return err
			}
			for _, tr := range t.triggers {
				for _, dep := range tr.dependencies {
					if n.tables[dep] != nil {
						continue
					}
					if _, _, _, err := nativeTableMetadata(ctx, n.dst, n.to.schema, m.objName(dep)); err != nil {
						return fmt.Errorf("触发器 %s 依赖的目标表或视图 %s 不存在或不可见: %w", tr.name, dep, err)
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Propagate failures even when a prerequisite appears later in the catalog.
func (m *Migrator) propagateNativeDependencies() {
	n, s := m.mysqlNative, m.partitionState
	for changed := true; changed; {
		changed = false
		for _, name := range n.order {
			t := n.tables[name]
			if s.blocked[name] {
				continue
			}
			for _, tr := range t.triggers {
				if dep := slices.IndexFunc(tr.dependencies, func(d string) bool { return s.blocked[d] }); dep >= 0 {
					m.blockPartitionTable(t.PartitionTableResult, fmt.Errorf("触发器 %s 依赖的表 %s 未通过预检", tr.name, tr.dependencies[dep]))
					changed = true
					break
				}
			}
		}
	}
}
