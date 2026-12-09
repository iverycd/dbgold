package source

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPostgresMySQLConstructorRespectsCallerDeadline(t *testing.T) {
	const queryDelay = 2 * time.Second
	for _, step := range []string{"ping", "catalog"} {
		t.Run(step, func(t *testing.T) {
			dsn := t.Name()
			db, mock, err := sqlmock.NewWithDSN(dsn, sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			defer db.Close()

			ping := mock.ExpectPing()
			if step == "ping" {
				ping.WillDelayFor(queryDelay)
			} else {
				mock.ExpectQuery("SELECT version").WillDelayFor(queryDelay).
					WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("Kingbase fixture"))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			start := time.Now()
			reader, err := NewPostgresProductForMySQLContext(ctx, "kingbase", "sqlmock", dsn, "app", ConnPoolConfig{})
			require.Error(t, err)
			require.Nil(t, reader)
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			require.Less(t, time.Since(start), queryDelay)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
