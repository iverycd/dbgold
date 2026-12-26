//go:build integration

package cdc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/cdc/testdata/fixture"
	"github.com/stretchr/testify/require"
)

// The real driver executes the transaction. Replace only the acknowledgement
// at the commit boundary. sql.ErrConnDone on the client or a mocked SQL result
// cannot tell whether keyless DML actually ran more than once.
type lostReplyConnector struct {
	driver   driver.Driver
	dsn      string
	before   bool
	attempts int
	onLoss   func()
}

func (c *lostReplyConnector) Driver() driver.Driver { return c.driver }

func (c *lostReplyConnector) Connect(context.Context) (driver.Conn, error) {
	db, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &lostReplyConn{Conn: db, connector: c}, nil
}

type lostReplyConn struct {
	closed bool
	driver.Conn
	connector *lostReplyConnector
}

func (c *lostReplyConn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	return c.Conn.Close()
}

func (c *lostReplyConn) Begin() (driver.Tx, error) {
	tx, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	return &lostReplyTx{tx, c}, nil
}

type lostReplyTx struct {
	driver.Tx
	conn *lostReplyConn
}

func (tx *lostReplyTx) Commit() error {
	c := tx.conn.connector
	c.attempts++
	if c.attempts > 1 {
		return tx.Tx.Commit()
	}
	if !c.before {
		if err := tx.Tx.Commit(); err != nil {
			return err
		}
	}
	if err := tx.conn.Close(); err != nil {
		return err
	}
	// Return ErrBadConn to force verification through a new physical connection.
	// Check the durable state on a separate connection before recovery begins.
	c.onLoss()
	return driver.ErrBadConn
}

func TestManagedCommitFaultIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated CDC matrix targets")
	}
	for _, target := range []string{"postgres", "gaussdb", "dameng"} {
		t.Run(target, func(t *testing.T) { exerciseCommitFault(t, target) })
	}
}

func exerciseCommitFault(t *testing.T, target string) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	schema := fmt.Sprintf("itfault_%x", time.Now().UnixNano())
	auth := ""
	dsn := matrixTargetDSN(t, target)
	if target == "dameng" {
		auth = " AUTHORIZATION SYSDBA"
		schema = strings.ToUpper(schema)
	}
	cfg := Config{JobID: schema, SourceDatabase: "cdc_source", TargetDSN: dsn, TargetSchema: schema, TargetDBType: target, LowerCaseNames: target != "dameng", ManagedCheckpoint: true}
	verify, err := openTargetDB(cfg)
	require.NoError(t, err)
	defer verify.Close()
	exec := func(stmt string) {
		t.Helper()
		_, err := verify.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	exec("CREATE SCHEMA " + schema + auth)
	defer func() { _, err := verify.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, err) }()
	orders, ledger := schema+".orders", schema+".ledger"
	if target == "dameng" {
		orders, ledger = strings.ToUpper(orders), strings.ToUpper(ledger)
	}
	exec("CREATE TABLE " + orders + " (ID INT PRIMARY KEY, AMOUNT INT NOT NULL)")
	exec("CREATE TABLE " + ledger + " (AMOUNT INT CONSTRAINT valid_amount CHECK(AMOUNT>0))")
	exec("INSERT INTO " + orders + " VALUES(1,10)")
	tables := []TableInfo{
		{Name: "orders", Engine: "InnoDB", Columns: []string{"id", "amount"}, ColumnTypes: []string{"INT", "INT"}, ColumnDefinitions: []string{"int", "int"}, ColumnCharsets: []string{"", ""}, PrimaryKey: []int{0}, LocatorStrategy: LocatorPrimaryKey, LocatorColumns: []string{"id"}, ForeignKeysKnown: true},
		{Name: "ledger", Engine: "InnoDB", Columns: []string{"amount"}, ColumnTypes: []string{"INT"}, ColumnDefinitions: []string{"int"}, ColumnCharsets: []string{""}, LocatorStrategy: LocatorFullRow, LocatorColumns: []string{"amount"}, ForeignKeysKnown: true},
	}
	snapshot, err := NewSourceSchema(cfg.SourceDatabase, tables)
	require.NoError(t, err)
	cfg.SourceSchema = snapshot
	previous := Position{File: "mysql-bin.000001", Pos: 4}
	next := Position{File: previous.File, Pos: 200}
	record := BootstrapRecord{State: "completed", SourceSchema: snapshot, Position: previous, EffectiveTables: []string{"ledger", "orders"}, LocatorStrategyVersion: LocatorStrategyVersion, LocatorStrategies: LocatorStrategiesFromTables(tables)}
	record.ManifestHash = HashBootstrapManifest(record)
	require.NoError(t, ClaimTargetSchema(ctx, cfg, nil, func(string) (bool, error) { return false, nil }))
	require.NoError(t, InitializeTargetBootstrapRecord(ctx, cfg, record))
	a, err := newExistingTargetApplier(ctx, cfg)
	require.NoError(t, err)
	defer a.Close()
	setApplierForeignKeyScope(a, tables)
	checkpoint := checkpointStoreFor(a).table
	type state struct {
		amount, ledgerRows int
		position           uint32
	}
	readState := func() (s state, err error) {
		query := "SELECT o.amount,(SELECT COUNT(*) FROM " + ledger + "),c.binlog_position FROM " + orders + " o," + checkpoint + " c WHERE o.id=1 AND c.job_id='" + cfg.JobID + "'"
		err = verify.QueryRowContext(ctx, query).Scan(&s.amount, &s.ledgerRows, &s.position)
		return
	}
	assertState := func(want state) {
		t.Helper()
		got, err := readState()
		require.NoError(t, err)
		require.Equal(t, want, got)
		t.Logf("orders.amount=%d, ledger rows=%d, position=%d", got.amount, got.ledgerRows, got.position)
	}
	changes := []Change{
		{Action: "update", Table: &tables[0], Before: []any{1, 10}, After: []any{1, 20}},
		{Action: "insert", Table: &tables[1], After: []any{-1}},
	}
	apply := func() (Stats, error) { return applyExistingCheckpoint(ctx, a, changes, previous, next, snapshot.Hash) }
	initial := state{10, 0, 4}
	if target == "postgres" {
		t.Run("batch_last_row_failure", func(t *testing.T) {
			t.Setenv("DBGOLD_CDC_PG_BATCH", "1")
			// The first batch succeeds and the second fails at its last row.
			mixed := []Change{changes[0]}
			for range 35 {
				mixed = append(mixed, Change{Action: "insert", Table: &tables[1], After: []any{1}})
			}
			mixed = append(mixed, changes[1])
			_, e := applyExistingCheckpoint(ctx, a, mixed, previous, next, snapshot.Hash)
			require.ErrorContains(t, e, "valid_amount")
			s, e := readState()
			require.NoError(t, e)
			require.Equal(t, initial, s)
		})
	}
	_, err = apply()
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "valid_amount")
	assertState(initial)
	changes[1].After = []any{1}
	exec("ALTER TABLE " + checkpoint + " ADD CONSTRAINT deny_position CHECK(binlog_position<>200)")
	_, err = apply()
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "deny_position")
	assertState(initial)
	exec("ALTER TABLE " + checkpoint + " DROP CONSTRAINT deny_position")

	for _, before := range []bool{true, false} {
		var seen state
		var seenErr error
		inject := &lostReplyConnector{driver: verify.Driver(), dsn: dsn, before: before, onLoss: func() { seen, seenErr = readState() }}
		require.NoError(t, a.Close())
		wrapped := sql.OpenDB(inject)
		switch impl := a.(type) {
		case *DamengApplier:
			impl.db = wrapped
		case *PostgresApplier:
			impl.db = wrapped
		}
		stats, err := apply()
		require.NoError(t, err)
		require.NoError(t, seenErr)
		require.Equal(t, next, stats.Position)
		require.EqualValues(t, 1, stats.Inserts)
		require.EqualValues(t, 1, stats.Updates)
		final := state{20, 1, 200}
		if before {
			require.Equal(t, 2, inject.attempts)
			require.Equal(t, initial, seen)
		} else {
			final = state{30, 2, 300}
			require.Equal(t, 1, inject.attempts)
			require.Equal(t, final, seen)
		}
		t.Logf("before_commit=%t, intermediate=%+v, commit_attempts=%d", before, seen, inject.attempts)
		assertState(final)
		// Retrying from stale process memory must never duplicate the keyless row.
		_, err = apply()
		require.ErrorContains(t, err, "检查点")
		assertState(final)
		previous = next
		next.Pos += 100
		changes[0].Before, changes[0].After = changes[0].After, []any{1, 30}
	}
}

func matrixTargetDSN(t *testing.T, target string) string {
	t.Helper()
	var dsn string
	switch target {
	case "dameng":
		dsn = os.Getenv("CDC_DAMENG_DSN")
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1", u.Hostname())
		require.Equal(t, "SYSDBA", u.User.Username())
	case "postgres":
		require.NotEmpty(t, os.Getenv("CDC_POSTGRES_PORT"))
		dsn = fixture.Postgres
	case "gaussdb":
		require.NotEmpty(t, os.Getenv("CDC_GAUSSDB_PORT"))
		require.NotEmpty(t, os.Getenv("CDC_GAUSSDB_PASSWORD"))
		dsn = fmt.Sprintf("host=127.0.0.1 port=%d user=slave password=%s dbname=slave sslmode=disable", fixture.Port("CDC_GAUSSDB_PORT", 0), os.Getenv("CDC_GAUSSDB_PASSWORD"))
	}

	require.NotEmpty(t, dsn)
	return dsn
}
