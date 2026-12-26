package diff

import (
	"context"
	"database/sql"
	"maps"
	"strings"

	"dbgold/datamigrate/source"
)

// CatalogNames holds only the influence of objects outside the detail set.
// For instance a second MySQL index named "ix" changes its projected PG name.
type CatalogNames struct {
	IndexCounts map[string]int
	Reserved    map[string]bool
	Collisions  map[string]bool
}

// CatalogEndpoint describes one side of a comparison. Check runs before its
// first catalog query. OnError adds the side and the request's deadline.
type CatalogEndpoint struct {
	DB                 Queryer
	Product, Namespace string
	Check              func(context.Context) error
	Observe            func(CatalogEvent)
	OnError            func(error) error
}

func (e CatalogEndpoint) read(ctx context.Context, full bool) (Catalog, error) {
	if e.Check != nil {
		if err := e.Check(ctx); err != nil {
			return Catalog{}, err
		}
	}
	if full {
		return ReadCatalog(ctx, e.DB, e.Product, e.Namespace, nil)
	}
	return readInventory(ctx, e.DB, e.Product, e.Namespace)
}

func (e CatalogEndpoint) wrap(err error) error {
	if e.OnError != nil {
		return e.OnError(err)
	}
	return err
}

func (e CatalogEndpoint) observed(ctx context.Context) context.Context {
	if e.Observe == nil {
		return ctx
	}
	return context.WithValue(ctx, catalogObserverKey{}, e.Observe)
}

// ReadComparisonCatalogs is shared by preview and apply. Resolve spelling
// against BOTH inventories before pushing real table names into detail SQL.
func ReadComparisonCatalogs(ctx context.Context, left, right CatalogEndpoint, opts Options) (Catalog, Catalog, error) {
	full := len(opts.Tables) == 0
	lctx, rctx := left.observed(ctx), right.observed(ctx)
	src, err := left.read(lctx, full)
	if err != nil {
		return Catalog{}, Catalog{}, left.wrap(err)
	}
	dst, err := right.read(rctx, full)
	if err != nil {
		return Catalog{}, Catalog{}, right.wrap(err)
	}
	if full {
		return src, dst, nil
	}
	p := newPlanner(src, dst, opts)
	if err = p.preflight(ctx); err != nil {
		return Catalog{}, Catalog{}, err
	}
	selected, extras, _ := p.selection()
	names := make([]string, 0, len(selected))
	var targets []string
	for _, t := range selected {
		names = append(names, t.source.Name)
		if t.target != nil {
			targets = append(targets, t.target.Name)
		}
	}
	src = src.subset(names)
	if err = src.readDetails(lctx, left.DB, true); err != nil {
		return Catalog{}, Catalog{}, left.wrap(err)
	}
	// Read direct parents in one pass. They can satisfy an FK, but the
	// original request remains the sole authority for generating changes.
	if err = loadParents(lctx, left.DB, p.src, &src, names); err != nil {
		return Catalog{}, Catalog{}, left.wrap(err)
	}
	dst = dst.subset(p.targetDetails(src, extras))
	if err = dst.readDetails(rctx, right.DB, true); err != nil {
		return Catalog{}, Catalog{}, right.wrap(err)
	}
	if err = loadParents(rctx, right.DB, p.dst, &dst, append(targets, extras...)); err != nil {
		return Catalog{}, Catalog{}, right.wrap(err)
	}
	if err = p.scopedNames(lctx, rctx, left, right, &src, &dst, selected); err != nil {
		return Catalog{}, Catalog{}, err
	}
	return src, dst, nil
}

func loadParents(ctx context.Context, db Queryer, inventory Catalog, c *Catalog, selected []string) error {
	var parents []string
	for _, name := range selected {
		for _, key := range c.Tables[name].Keys {
			if key.Kind == "foreign" && (key.RefNamespace == "" || key.RefNamespace == c.Namespace) && key.RefTable != "" && c.Tables[key.RefTable] == nil {
				parents = append(parents, key.RefTable)
			}
		}
	}
	if len(parents) == 0 {
		return nil
	}
	extra := inventory.subset(parents)
	if err := extra.readDetails(ctx, db, true); err != nil {
		return err
	}
	maps.Copy(c.Tables, extra.Tables)
	return nil
}

func (p *planner) targetDetails(src Catalog, extras []string) []string {
	keys := make(map[string]bool, len(src.Tables))
	for name := range src.Tables {
		keys[p.tableKey(p.tables[name].name)] = true
	}
	for name := range p.dst.Tables {
		// Keep all candidates for an ambiguous match. Dropping one would
		// silently turn a conflict into an applicable change.
		if keys[p.tableKey(name)] {
			extras = append(extras, name)
		}
	}
	return extras
}

// scopedNames reduces global name lookups to the keys actually consulted
// for this selection. A new unrelated table must not expire this preview.
func (p *planner) scopedNames(lctx, rctx context.Context, left, right CatalogEndpoint, src, dst *Catalog, selected []*tableProjection) error {
	src.Names = &CatalogNames{IndexCounts: map[string]int{}, Reserved: map[string]bool{}, Collisions: map[string]bool{}}
	dst.Names = &CatalogNames{Reserved: map[string]bool{}}
	sourceNames, folded := map[string]bool{}, map[string]bool{}
	for name := range src.Tables {
		sourceNames[p.sourceNameKey(name)] = true
		folded[strings.ToLower(p.mappedName(name))] = true
	}
	if src.Product == "mysql" && source.IsPGFamily(dst.Product) {
		if err := p.countMySQLNames(lctx, left.DB, src, selected); err != nil {
			return left.wrap(err)
		}
	}
	keys := p.reservedNames(selected)
	for name := range p.src.Tables {
		if src.Tables[name] != nil {
			continue
		}
		key := p.sourceNameKey(name)
		if sourceNames[key] {
			src.Names.Collisions[key] = true
		}
		if !p.dmNames && keys[key] {
			src.Names.Reserved[key] = true
		}
	}
	src.Occupied = map[string]string{}
	for name := range src.Tables {
		src.Occupied[name] = p.src.Occupied[name]
	}
	dst.Occupied = map[string]string{}
	for name, kind := range p.dst.Occupied {
		if dst.Tables[name] != nil || folded[strings.ToLower(name)] || keys[p.creationKey(name)] {
			dst.Occupied[name] = kind
		}
	}
	if len(dst.Tables) < len(p.dst.Tables) {
		if err := p.otherTargetKeys(rctx, right.DB, dst, keys, sourceNames); err != nil {
			return right.wrap(err)
		}
	}
	return nil
}

func (p *planner) sourceNameKey(name string) string {
	mapped := p.mappedName(name)
	if p.dmNames {
		return p.creationKey(mapped)
	}
	return p.tableKey(mapped)
}

// Match prepareCreate and planMissingKey. PG foreign keys are table-local
// and do not reserve a relation name. MySQL foreign keys share a database scope.
func (p *planner) reservedNames(selected []*tableProjection) map[string]bool {
	keys := map[string]bool{}
	for _, t := range selected {
		for k := range t.source.allKeys() {
			if p.dmNative && k.GeneratedName {
				continue
			}
			if p.dst.Product == "mysql" {
				if k.Kind == "foreign" {
					keys[foreignScope(p.projectedKeyName(t, k))] = true
				}
				continue
			}
			switch k.Kind {
			case "index":
			case "unique", "primary":
				if t.target != nil || k.Kind == "primary" && (p.src.Product == "mysql" || k.Name == "") {
					continue
				}
			case "foreign":
				if p.dst.Product != "dameng" {
					continue
				}
			default:
				continue
			}
			keys[p.creationKey(p.projectedKeyName(t, k))] = true
		}
	}
	return keys
}

func (p *planner) countMySQLNames(ctx context.Context, q Queryer, src *Catalog, selected []*tableProjection) error {
	// Only a selected non-primary key can require a prefix. A parent
	// or another table may supply the second occurrence.
	for _, t := range selected {
		for k := range t.source.allKeys() {
			if k.Kind != "primary" {
				p.indexCounts[p.mappedName(k.Name)] = 0
			}
		}
	}
	if len(p.indexCounts) == 0 {
		return nil
	}
	for _, t := range src.Tables {
		for k := range t.allKeys() {
			key := p.mappedName(k.Name)
			if _, needed := p.indexCounts[key]; needed {
				p.indexCounts[key]++
			}
		}
	}
	if len(src.Tables) == len(p.src.Tables) {
		return nil
	}
	// Count each composite index once. Reuse the constraint inventory already
	// loaded for CHECK ambiguities and foreign keys, including parent lookups.
	record := func(table, name, _ string) {
		key := p.mappedName(name)
		if src.Tables[table] == nil && p.src.Tables[table] != nil && p.indexCounts[key] == 1 {
			// Only the distinction between unique and repeated affects DDL.
			src.Names.IndexCounts[key] = 1
			p.indexCounts[key]++
		}
	}
	if err := src.eachMySQLConstraint(ctx, q, record); err != nil {
		return err
	}
	const query = `SELECT TABLE_NAME,INDEX_NAME FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA=? AND BINARY TABLE_SCHEMA=BINARY ? AND SEQ_IN_INDEX=1`
	return catalogRows(ctx, q, "读取 MySQL 跨表键名", query, func(rows *sql.Rows) error {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			return err
		}
		record(table, name, "")
		return nil
	}, src.Namespace, src.Namespace)
}

func (p *planner) otherTargetKeys(ctx context.Context, q Queryer, dst *Catalog, keys, tables map[string]bool) error {
	var query string
	switch {
	case dst.Product == "mysql" && len(keys) > 0:
		return dst.eachMySQLConstraint(ctx, q, func(table, name, kind string) {
			key := foreignScope(name)
			if kind == "FOREIGN KEY" && dst.Tables[table] == nil && p.dst.Tables[table] != nil && keys[key] {
				dst.Names.Reserved[key] = true
			}
		})
	case dst.Product == "dameng" && (len(keys) > 0 || p.dmNames && len(tables) > 0):
		query = `SELECT TABLE_NAME,CONSTRAINT_NAME FROM ALL_CONSTRAINTS WHERE OWNER=? AND CONSTRAINT_TYPE IN ('P','U','R','C')`
	case p.dmNames && source.IsPGFamily(dst.Product) && len(tables) > 0:
		query = dst.pg.sql(`SELECT t.relname,k.conname FROM $catalog.pg_constraint k JOIN $catalog.pg_class t ON t.oid=k.conrelid
JOIN $catalog.pg_namespace n ON t.relnamespace=n.oid WHERE n.nspname=$1 AND k.contype IN ('p','u')`)
	default:
		return nil
	}
	return catalogRows(ctx, q, "读取目标约束名称占用", query, func(rows *sql.Rows) error {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			return err
		}
		if dst.Tables[table] != nil || p.dst.Tables[table] == nil {
			return nil
		}
		key := p.creationKey(name)
		if keys[key] || tables[key] {
			dst.Names.Reserved[key] = true
		}
		return nil
	}, dst.Namespace)
}
