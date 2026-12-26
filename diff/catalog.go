package diff

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"dbgold/datamigrate/source"
)

// ReadCatalog inventories the full namespace and reads definitions for the
// requested exact table names. A nil selection reads all table definitions.
// It only accesses system catalogs and never reads application rows.
func ReadCatalog(ctx context.Context, q Queryer, product, namespace string, tables []string) (Catalog, error) {
	c, err := readInventory(ctx, q, product, namespace)
	if err != nil {
		return Catalog{}, err
	}
	if tables != nil {
		c = c.subset(tables)
	}
	if err := c.readDetails(ctx, q, tables != nil); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

func readInventory(ctx context.Context, q Queryer, product, namespace string) (Catalog, error) {
	c := Catalog{Product: product, Namespace: namespace, Tables: map[string]*Table{}, Occupied: map[string]string{}}
	var err error
	switch {
	case product == "mysql":
		err = readMySQLInventory(ctx, q, &c)
	case product == "dameng":
		err = readDamengInventory(ctx, q, &c)
	case source.IsPGFamily(product):
		err = readPGInventory(ctx, q, &c)
	default:
		return Catalog{}, fmt.Errorf("数据库类型暂不支持结构比对: %s", product)
	}
	if err != nil {
		return Catalog{}, fmt.Errorf("读取 %s 的 %s 结构: %w", product, namespace, err)
	}
	return c, nil
}

// subset reuses inventory rows but never expands an empty match to all tables.
func (c Catalog) subset(names []string) Catalog {
	all := c.Tables
	c.Tables = make(map[string]*Table, len(names))
	for _, name := range names {
		if t := all[name]; t != nil {
			c.Tables[name] = t
		}
	}
	return c
}

func (c *Catalog) readDetails(ctx context.Context, q Queryer, filtered bool) error {
	if len(c.Tables) == 0 {
		return ctx.Err()
	}
	var err error
	switch c.Product {
	case "mysql":
		err = readMySQLDetails(ctx, q, c, filtered)
	case "dameng":
		err = readDamengDetails(ctx, q, c, filtered)
	default:
		err = readPGDetails(ctx, q, c, filtered)
	}
	if err != nil {
		return fmt.Errorf("读取 %s 的 %s 结构: %w", c.Product, c.Namespace, err)
	}
	for _, table := range c.Tables {
		if len(table.Columns) == 0 {
			table.Unsupported = catalogReason(table.Unsupported, "表的列定义不可见或读取时已发生变化")
		}
	}
	return ctx.Err()
}

// CatalogStageError identifies the metadata query that failed.
type CatalogStageError struct {
	Stage string
	Err   error
}

func (e *CatalogStageError) Error() string { return e.Stage + ": " + e.Err.Error() }
func (e *CatalogStageError) Unwrap() error { return e.Err }

// CatalogEvent reports metadata timings without exposing SQL, parameters or row values.
// A completed call with Rows == 0 did not see a first row.
type CatalogEvent struct {
	Stage             string
	Done, Failed      bool
	Failure           string
	Rows              int
	FirstRow, Elapsed time.Duration
}

type catalogObserverKey struct{}

func catalogRows(ctx context.Context, q Queryer, stage, query string, scan func(*sql.Rows) error, args ...any) (result error) {
	observe, _ := ctx.Value(catalogObserverKey{}).(func(CatalogEvent))
	event := CatalogEvent{Stage: stage}
	if observe != nil {
		observe(event)
	}
	start := time.Now()
	phase := "query"
	defer func() {
		if ctx.Err() != nil {
			result, phase = ctx.Err(), ctx.Err().Error()
		}
		if result != nil {
			event.Failure = phase
			result = &CatalogStageError{Stage: stage, Err: result}
		}
		if observe != nil {
			event.Done, event.Failed, event.Elapsed = true, result != nil, time.Since(start)
			observe(event)
		}
	}()
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	phase = "read"
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if event.Rows == 0 {
			event.FirstRow = time.Since(start)
		}
		event.Rows++
		if err := scan(rows); err != nil {
			phase = "scan"
			return err
		}
	}
	return rows.Err()
}

func catalogReason(current, next string) string {
	if current == "" {
		return next
	}
	if next == "" || strings.Contains(current, next) {
		return current
	}
	return current + "；" + next
}

func catalogAppendKey(table *Table, key Key) {
	if key.Kind == "index" {
		table.Indexes = append(table.Indexes, key)
		return
	}
	table.Keys = append(table.Keys, key)
}
