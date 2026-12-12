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
func (p nativeMySQLProfile) triggerAccess(ctx context.Context, db *sql.DB, table string) error {
	i := strings.LastIndexByte(p.user, '@')
	if i < 0 {
		return fmt.Errorf("无法识别 MySQL 当前账号")
	}
	grantee := "'" + p.user[:i] + "'@'" + p.user[i+1:] + "'"
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT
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

func (m *Migrator) prepareNativeTriggers(ctx context.Context, t *nativeMySQLTable) error {
	n := m.mysqlNative
	if err := n.from.triggerAccess(ctx, n.src, t.SourceTable); err != nil {
		return fmt.Errorf("无法核对源触发器: %w", err)
	}
	type metadata struct {
		name, timing, event, body, mode, definer, charset, collation string
		order                                                        int
	}
	rows, err := n.src.QueryContext(ctx, `SELECT TRIGGER_NAME,ACTION_TIMING,EVENT_MANIPULATION,ACTION_STATEMENT,SQL_MODE,DEFINER,CHARACTER_SET_CLIENT,COLLATION_CONNECTION,ACTION_ORDER
 FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=? AND EVENT_OBJECT_TABLE=?
 ORDER BY ACTION_TIMING,EVENT_MANIPULATION,ACTION_ORDER,TRIGGER_NAME`, n.from.schema, t.SourceTable)
	if err != nil {
		return fmt.Errorf("读取源触发器: %w", err)
	}
	var list []metadata
	for rows.Next() {
		var x metadata
		if err = rows.Scan(&x.name, &x.timing, &x.event, &x.body, &x.mode, &x.definer, &x.charset, &x.collation, &x.order); err != nil {
			rows.Close()
			return err
		}
		if !m.crossExcluded("trigger", t.SourceTable, x.name) {
			list = append(list, x)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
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
func (m *Migrator) checkNativeDependencies(ctx context.Context) {
	n := m.mysqlNative
	s := m.partitionState
	for _, name := range n.order {
		t := n.tables[name]
		if t.Status == "blocked" {
			continue
		}
		if err := m.nativeExistingConstraints(ctx, t); err != nil {
			m.blockPartitionTable(t.PartitionTableResult, err)
			continue
		}
		for _, tr := range t.triggers {
			for _, dep := range tr.dependencies {
				if n.tables[dep] != nil {
					continue
				}
				if _, _, _, err := nativeTableMetadata(ctx, n.dst, n.to.schema, m.objName(dep)); err != nil {
					m.blockPartitionTable(t.PartitionTableResult, fmt.Errorf("触发器 %s 依赖的目标表或视图 %s 不存在或不可见: %w", tr.name, dep, err))
					break
				}
			}
			if s.blocked[name] {
				break
			}
		}
	}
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

func (m *Migrator) nativeExistingConstraints(ctx context.Context, t *nativeMySQLTable) error {
	if m.cfg.skipTargetConstraintChecks() || m.cfg.Content == "data_only" {
		return nil
	}
	n := m.mysqlNative
	if t.oldDDL != "" {
		rows, err := n.dst.QueryContext(ctx, `SELECT TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_SCHEMA=? AND REFERENCED_TABLE_NAME=?`, n.to.schema, t.Target)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var schema, child, fk string
			if err = rows.Scan(&schema, &child, &fk); err != nil {
				return err
			}
			if schema != n.to.schema || !slices.ContainsFunc(n.order, func(s string) bool {
				other := n.tables[s]
				return other.Target == child && other.oldDDL != "" && other.Status != "blocked"
			}) {
				return fmt.Errorf("目标表被保留表 %s.%s 的外键 %s 引用，停止覆盖", schema, child, fk)
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	check := func(kind, name string) error {
		var owner string
		err := n.dst.QueryRowContext(ctx, "SELECT TABLE_NAME FROM information_schema.TABLE_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=? AND CONSTRAINT_NAME=? AND CONSTRAINT_TYPE=?", n.to.schema, name, kind).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if t.oldDDL == "" || owner != t.Target {
			return fmt.Errorf("目标表 %s 已有同名 %s 约束 %s", owner, kind, name)
		}
		return nil
	}
	if !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "foreign_keys") {
		for _, fk := range t.ddl.ForeignKeys {
			if !m.crossExcluded("foreign_key", t.SourceTable, fk.Name) {
				if err := check("FOREIGN KEY", fk.TargetName); err != nil {
					return err
				}
			}
		}
	}
	if !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "check_constraints") {
		for _, c := range t.ddl.Checks {
			if err := check("CHECK", c.TargetName); err != nil {
				return err
			}
		}
	}
	return nil
}
