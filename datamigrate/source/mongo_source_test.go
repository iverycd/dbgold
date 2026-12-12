package source

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
	"time"

	"dbgold/datamigrate/validation"
	highgo "dbgold/internal/highgopq"
	"dbgold/internal/jdbcbridge"
	opengauss "gitee.com/opengauss/openGauss-connector-go-pq"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestMongoSourceCancelledBeforeOpeningAnyDriver(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, product := range []string{"mysql", "oracle", "dameng", "sqlserver", "postgres", "gaussdb", "highgo", "kingbase", "seabox", "gbase", "vastbase"} {
		r, err := NewMongoSourceContext(ctx, product, "invalid DSN", "app", ConnPoolConfig{})
		require.ErrorIs(t, err, context.Canceled, product)
		require.Nil(t, r)
	}
	r, err := NewMongoSourceContext(t.Context(), "mongodb", "", "", ConnPoolConfig{})
	require.Error(t, err)
	require.Nil(t, r)
}

func TestMongoSourceDeadlineClosesFailedInitialization(t *testing.T) {
	const stall = 2 * time.Second
	for _, tc := range []struct{ product, probe string }{
		{"mysql", ""}, {"sqlserver", ""}, {"dameng", ""}, {"oracle", ""}, {"postgres", ""},
		{"oracle", "SELECT VERSION"}, {"kingbase", "SELECT version"},
	} {
		t.Run(tc.product+tc.probe, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			defer db.Close()
			ping := mock.ExpectPing()
			if tc.probe == "" {
				ping.WillDelayFor(stall)
			} else {
				mock.ExpectQuery(tc.probe).WillDelayFor(stall).WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("19.0"))
			}
			mock.ExpectClose()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			start := time.Now()
			r, err := initializeMongoSource(ctx, db, tc.product, "app", ConnPoolConfig{})
			require.Nil(t, r)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Less(t, time.Since(start), stall)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMongoSourcePreservesScopesAndSQLServerTableIdentity(t *testing.T) {
	for _, product := range []string{"mysql", "oracle", "sqlserver", "dameng"} {
		t.Run(product, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectPing()
			if product == "oracle" {
				mock.ExpectQuery("SELECT VERSION").WillReturnError(errors.New("catalog unavailable"))
			}
			ctx, cancel := context.WithCancel(t.Context())
			reader, err := initializeMongoSource(ctx, db, product, "MiXeD", ConnPoolConfig{MaxOpenConns: 3})
			cancel()
			require.NoError(t, err)
			require.Equal(t, 3, db.Stats().MaxOpenConnections)
			switch product {
			case "oracle":
				oracle := reader.(*OracleReader)
				require.Equal(t, "MIXED", oracle.owner)
				require.Equal(t, 11, oracle.version)
			case "sqlserver":
				require.Equal(t, "MiXeD", reader.(*SQLServerMySQLReader).dbName)
			case "mysql":
				require.Equal(t, "MiXeD", reader.(*MySQLReader).dbName)
			case "dameng":
				require.Equal(t, "MiXeD", reader.(*DaMengReader).schema)
			}
			mock.ExpectPing()
			require.NoError(t, db.PingContext(t.Context()), "cancelling setup must not close the active pool")
			mock.ExpectClose()
			require.NoError(t, reader.Close())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMongoPGSourceSelectsNativeConnector(t *testing.T) {
	// OpenDB creates a pool only. No server or network access is required.
	for _, product := range []string{"postgres", "gaussdb", "highgo", "kingbase", "seabox", "gbase", "vastbase"} {
		db, err := openMongoPGSource(t.Context(), product, "host=localhost port=5432 user=reader dbname=fixture sslmode=disable")
		require.NoError(t, err)
		switch product {
		case "highgo":
			require.IsType(t, &highgo.Driver{}, db.Driver())
		case "gaussdb":
			require.IsType(t, &opengauss.Driver{}, db.Driver())
		default:
			require.IsType(t, &pq.Driver{}, db.Driver())
		}
		require.NoError(t, db.Close())
	}
}

type stalledMongoPGLogin struct {
	driver.Connector
	driver.Conn
	started, resume, closed chan struct{}
}

func (c *stalledMongoPGLogin) Connect(context.Context) (driver.Conn, error) {
	close(c.started)
	<-c.resume
	return c, nil
}

func (c *stalledMongoPGLogin) Close() error {
	close(c.closed)
	return nil
}

func TestMongoPGSourceCancellationClosesLateLogin(t *testing.T) {
	login := &stalledMongoPGLogin{started: make(chan struct{}), resume: make(chan struct{}), closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := (mongoPGConnector{login}).Connect(ctx)
		finished <- err
	}()
	<-login.started
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		close(login.resume)
		t.Fatal("task cancellation waited for the server's login reply")
	}
	close(login.resume)
	select {
	case <-login.closed:
	case <-time.After(time.Second):
		t.Fatal("late login leaked a connection")
	}
}

func TestOscarMongoSourceFetchesSingleLargeRow(t *testing.T) {
	const pkQuery = "SELECT TABLE_NAME,PK_NAME,COLUMN_NAME,KEY_SEQ FROM V_SYS_PRIMARY_KEYS WHERE TABLE_SCHEM=? AND TABLE_NAME=? ORDER BY TABLE_NAME,PK_NAME,KEY_SEQ"
	large := make([]byte, oscarCursorBytes+1)
	large[len(large)-1] = 7
	fixture := &oscarReaderFixture{
		cols:    []jdbcbridge.MigrationColumn{{Name: "payload", Type: "BLOB", Ordinal: 1}},
		queries: map[string][][]any{pkQuery: nil},
		fetches: []oscarFixtureFetch{{rows: [][]any{{large}}, done: true}},
	}
	r := &OscarReader{bridge: fixture, session: 1, schema: "MiXeD"}
	ctx := validation.WithLargeRowScan(t.Context())
	meta, err := r.DescribeValidationTable(ctx, `Table"Name`)
	require.NoError(t, err)
	scan, err := r.OpenValidationScan(ctx, `Table"Name`, meta.Columns)
	require.NoError(t, err)
	row, err := scan.Next(ctx)
	require.NoError(t, err)
	require.Len(t, row[0], len(large))
	require.Equal(t, byte(7), row[0].([]byte)[len(large)-1])
	require.Empty(t, fixture.fetches)
	_, err = scan.Next(ctx)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, scan.Close())
	require.Equal(t, fixture.opened, fixture.closed)
}
