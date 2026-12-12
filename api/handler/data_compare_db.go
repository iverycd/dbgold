package handler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"dbgold/driver/mongodb"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Deliberately has no writer. Both endpoints use native, unmodified projections.
// Count mode also supports products without a lossless content scanner.
type compareReader struct {
	product, namespace string
	db                 *sql.DB
	oscar              *source.OscarReader
	mongo              *mongo.Database
	scan               validation.Scanner
}

func openCompareReader(ctx context.Context, c *store.Connection, namespace string) (*compareReader, error) {
	r := &compareReader{product: c.DBType, namespace: namespace}
	connect, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch c.DBType {
	case "mongodb":
		client, err := mongodb.Open(connect, connectionOptions(c))
		if err != nil {
			return nil, err
		}
		r.mongo = client.Database(c.Database)
	case "oscar":
		reader, err := source.NewOscarContext(connect, buildDSN(c), c.Username, c.Password, namespace, source.ConnPoolConfig{MaxOpenConns: 2, MaxIdleConns: 1})
		if err != nil {
			return nil, err
		}
		r.oscar, r.scan = reader, reader
	default:
		db, err := openQueryDB(c)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(2)
		db.SetMaxIdleConns(1)
		if err = db.PingContext(connect); err != nil {
			db.Close()
			return nil, err
		}
		r.db = db
		family := c.DBType
		if source.IsPGFamily(family) {
			family = "postgres"
		}
		if family != "xugu" {
			r.scan = validation.NewSQLScanner(db, family, namespace)
		}
	}
	return r, nil
}

func (r *compareReader) close() {
	switch {
	case r.oscar != nil:
		_ = r.oscar.Close()
	case r.mongo != nil:
		_ = mongodb.Close(r.mongo.Client())
	case r.db != nil:
		_ = r.db.Close()
	}
}

// The separate picker needs table names only. In particular it should not
// load view definitions, trigger bodies, indexes or all columns in a schema.
func DataCompareTables(c *gin.Context) {
	id, err := strconv.ParseUint(c.Query("connection_id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(400, gin.H{"error": "请选择连接"})
		return
	}
	ep := compareEndpoint{ConnectionID: uint(id), Catalog: c.Query("catalog"), Namespace: c.Query("namespace")}
	conn, err := resolveCompareEndpoint(&ep, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), queryTimeout)
	defer cancel()
	r, err := openCompareReader(ctx, conn, ep.Namespace)
	if err != nil {
		c.JSON(502, gin.H{"error": analysisError(err, analysisWork{Source: conn})})
		return
	}
	defer r.close()
	names, err := r.tables(ctx, nil)
	if err != nil {
		c.JSON(502, gin.H{"error": analysisError(err, analysisWork{Source: conn})})
		return
	}
	c.JSON(200, names)
}

func (r *compareReader) tables(ctx context.Context, exact []string) ([]string, error) {
	if exact != nil && len(exact) == 0 {
		return []string{}, nil
	}
	var names []string
	var err error
	switch {
	case r.mongo != nil:
		filter := bson.D{{Key: "type", Value: "collection"}}
		if exact != nil {
			filter = append(filter, bson.E{Key: "name", Value: bson.D{{Key: "$in", Value: exact}}})
		}
		names, err = r.mongo.ListCollectionNames(ctx, filter)
		names = slices.DeleteFunc(names, func(n string) bool { return strings.HasPrefix(n, "system.") })
	case r.oscar != nil:
		if exact == nil {
			names, err = r.oscar.ListTables(ctx)
		} else {
			names, err = r.oscar.ListTablesByName(ctx, exact)
		}
		if err == nil {
			var roots map[string]string
			roots, err = r.oscar.PartitionRootsForTables(ctx, names)
			names = slices.DeleteFunc(names, func(n string) bool { return roots[n] != "" && roots[n] != n })
		}
	default:
		names, err = r.sqlTables(ctx, exact)
	}
	if err != nil {
		return nil, err
	}
	if names == nil {
		names = []string{}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func (r *compareReader) sqlTables(ctx context.Context, exact []string) ([]string, error) {
	var query, field string
	switch r.product {
	case "mysql":
		query, field = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA=:namespace AND TABLE_TYPE='BASE TABLE'", "TABLE_NAME"
	case "oracle":
		query, field = "SELECT t.TABLE_NAME FROM ALL_TABLES t WHERE t.OWNER=:namespace AND NOT EXISTS (SELECT 1 FROM ALL_MVIEWS m WHERE m.OWNER=t.OWNER AND m.MVIEW_NAME=t.TABLE_NAME)", "t.TABLE_NAME"
	case "dameng":
		query, field = "SELECT t.TABLE_NAME FROM ALL_TABLES t WHERE t.OWNER=:namespace AND NOT EXISTS (SELECT 1 FROM SYS.SYSHPARTTABLEINFO h JOIN SYS.SYSOBJECTS p ON p.ID=h.PART_TABLE_ID JOIN SYS.SYSOBJECTS s ON s.ID=p.SCHID WHERE s.NAME=t.OWNER AND p.NAME=t.TABLE_NAME)", "t.TABLE_NAME"
	case "sqlserver":
		query, field = "SELECT t.name FROM sys.tables t JOIN sys.schemas s ON s.schema_id=t.schema_id WHERE s.name=:namespace AND t.is_ms_shipped=0", "t.name"
	case "xugu":
		query, field = "SELECT t.TABLE_NAME FROM ALL_TABLES t"+xgTableJoin+" AND t.TABLE_TYPE IN (0,1)", "t.TABLE_NAME"
	default:
		if !source.IsPGFamily(r.product) {
			return nil, errors.New("不支持此表目录")
		}
		query, field = "SELECT c.relname"+pgMetaRelations+"WHERE n.nspname=:namespace AND c.relkind IN ('r','p') AND NOT EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhrelid=c.oid)", "c.relname"
	}
	query, _ = bindMetadata(r.product, query, metadataParams{namespace: r.namespace})
	var names []string
	read := func(batch []string) error {
		args := []any{r.namespace}
		q := query
		if len(batch) > 0 {
			binds := make([]string, len(batch))
			for i, name := range batch {
				bind := "?"
				switch {
				case source.IsPGFamily(r.product):
					bind = "$" + strconv.Itoa(i+2)
				case r.product == "sqlserver":
					bind = "@p" + strconv.Itoa(i+2)
				case r.product == "oracle":
					bind = ":" + strconv.Itoa(i+2)
				}
				binds[i] = bind
				args = append(args, name)
			}
			q += " AND " + field + " IN (" + strings.Join(binds, ",") + ")"
		}
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			names = append(names, name)
		}
		return rows.Err()
	}
	if exact == nil {
		err := read(nil)
		return names, err
	}
	for batch := range slices.Chunk(exact, 500) {
		if err := read(batch); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func (r *compareReader) partition(ctx context.Context, table string) (*source.PartitionSpec, error) {
	if r.mongo != nil {
		return nil, nil
	}
	if r.oscar != nil {
		return r.oscar.PartitionMetadata(ctx, table)
	}
	return source.ReadPartitionMetadata(ctx, r.db, r.product, r.namespace, table)
}

func (r *compareReader) count(ctx context.Context, table string, spec *source.PartitionSpec) (compareCounts, error) {
	if spec != nil {
		var counts map[string]int64
		var err error
		if r.oscar != nil {
			counts, err = r.oscar.CountPartitionRows(ctx, table, spec)
		} else {
			counts, err = source.CountPartitionRows(ctx, r.db, r.product, r.namespace, table, spec)
		}
		if err != nil {
			return compareCounts{}, err
		}
		return compareLeafCounts(spec, r.product, r.namespace, counts)
	}
	var total int64
	var err error
	switch {
	case r.mongo != nil:
		total, err = r.mongo.Collection(table).CountDocuments(ctx, bson.D{})
		if err == nil {
			// CountDocuments returns zero for a dropped collection too.
			var found []string
			found, err = r.tables(ctx, []string{table})
			if err == nil && !slices.Contains(found, table) {
				err = errors.New("读取期间目标集合已不存在")
			}
		}
	case r.oscar != nil:
		total, err = r.oscar.CountRows(ctx, table)
	default:
		count := "COUNT(*)"
		if r.product == "sqlserver" {
			count = "COUNT_BIG(*)"
		}
		q := "SELECT " + count + " FROM " + validation.QuoteValidationIdent(r.product, r.namespace) + "." + validation.QuoteValidationIdent(r.product, table)
		err = r.db.QueryRowContext(ctx, q).Scan(&total)
	}
	if err == nil && total < 0 {
		err = fmt.Errorf("表 %s 的行数无效", table)
	}
	return compareCounts{total: total}, err
}
