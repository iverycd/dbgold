package handler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"dbgold/datamigrate/source"
	"dbgold/store"
)

var errWorksheetSchemaChanged = errors.New("所选 Schema 不存在或当前账号无法使用，请重新选择")

// This is a change detector, not an authorization credential. Use only the
// visible endpoint and login fields. The selected catalog and schema belong
// to the worksheet and may differ from the saved connection's defaults.
func queryTargetToken(c *store.Connection) string {
	b, _ := json.Marshal([]any{c.ID, c.OwnerID, c.DBType, c.Env, c.Host, c.Port, c.Username})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func matchesQueryCatalog(c *store.Connection, catalog, namespace string) bool {
	capability, ok := queryEngineCapabilities(c.DBType)
	if !ok {
		return false
	}
	// An empty catalog would silently adopt a newly configured default.
	if (catalog == "" || capability.CatalogMode == "fixed") && catalog != c.Database {
		return false
	}
	return capability.NamespaceMode != "database" || namespace == "" || namespace == catalog
}

func setWorksheetNamespace(ctx context.Context, conn *sql.Conn, product, namespace string) error {
	if err := setQueryNamespace(ctx, conn, product, namespace); err != nil {
		return err
	}
	// PostgreSQL accepts a search_path even if the schema disappeared or
	// USAGE was revoked since the browser loaded the names.
	if namespace != "" && source.IsPGFamily(product) {
		var actual sql.NullString
		if err := conn.QueryRowContext(ctx, "SELECT current_schema()").Scan(&actual); err != nil {
			return err
		}
		if !actual.Valid || actual.String != namespace {
			return errWorksheetSchemaChanged
		}
	}
	return nil
}

func queryAuditContext(c *store.Connection, namespace string) (string, string) {
	// Older clients can issue USE through namespace even if the initial
	// connection opened another MySQL database.
	if c.DBType == "mysql" {
		if namespace == "" {
			namespace = c.Database
		}
		return namespace, namespace
	}
	return c.Database, namespace
}

// The history reopens a step in a fresh session. Once a batch may have
// changed name resolution, its original target cannot safely be inferred
// from the catalog and schema used to open the connection.
func changesQueryTarget(words []string) bool {
	for i, word := range words {
		rest := words[i+1:]
		switch word {
		case "USE", "SET_CONFIG":
			return true
		case "SET", "RESET":
			// A SET clause in UPDATE (e.g. SET role=...) does not change
			// session state. ALTER SESSION SET is a session command.
			if i > 0 && words[i-1] != ";" && words[i-1] != "SESSION" {
				continue
			}
			if len(rest) > 0 && (rest[0] == "LOCAL" || rest[0] == "SESSION" || rest[0] == "CURRENT") {
				rest = rest[1:]
			}
			if len(rest) > 0 {
				switch rest[0] {
				case "SEARCH_PATH", "CURRENT_SCHEMA", "SCHEMA", "ROLE", "AUTHORIZATION", "ALL", queryIdentifier:
					return true
				}
			}
		case "DISCARD":
			if len(rest) > 0 && rest[0] == "ALL" {
				return true
			}
		}
	}
	return false
}
