package target

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestCheckMySQLZeroLengthChar(t *testing.T) {
	db, m, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	for _, tc := range []struct {
		product, decl, sql string
	}{
		{"sqlserver", "NVARCHAR(1)", "SELECT CAST('' AS NVARCHAR(1)), CAST(@p1 AS NVARCHAR(1))"},
		{"xugu", "VARCHAR(1)", "SELECT CAST('' AS VARCHAR(1)), CAST(? AS VARCHAR(1)) FROM DUAL"},
		{"dameng", "VARCHAR2(1 CHAR)", "SELECT CAST('' AS VARCHAR2(1 CHAR)), CAST(? AS VARCHAR2(1 CHAR)) FROM DUAL"},
		{"vastbase", "character varying(1)", "SELECT CAST('' AS VARCHAR(1)), CAST($1 AS VARCHAR(1))"},
	} {
		t.Run(tc.product, func(t *testing.T) {
			for _, v := range []struct {
				literal, bound any
				reason         string
			}{
				{"", "", ""}, {"", nil, "NULL"}, {nil, "", "NULL"}, {" ", "", "长度"}, {"", " ", "长度"},
			} {
				m.ExpectQuery(tc.sql).WithArgs("").WillReturnRows(sqlmock.NewRows([]string{"literal", "bound"}).AddRow(v.literal, v.bound))
				err := CheckMySQLZeroLengthChar(t.Context(), db, tc.product, tc.decl)
				if v.reason == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, v.reason)
				}
			}
		})
	}
	require.ErrorContains(t, CheckMySQLZeroLengthChar(t.Context(), db, "postgres", "character(1)"), "变长字符")
	require.ErrorContains(t, CheckMySQLZeroLengthChar(t.Context(), db, "postgres", "character varying(1)[]"), "变长字符")
	require.ErrorContains(t, CheckMySQLZeroLengthChar(t.Context(), db, "dameng", "TEXT"), "大对象")
	require.ErrorContains(t, CheckMySQLZeroLengthChar(t.Context(), db, "oracle", "VARCHAR2(1 CHAR)"), "NULL")
	require.NoError(t, m.ExpectationsWereMet())
}

type emptyOscarBridge struct {
	*fakeOscarBridge
	values []any
	closed bool
	args   []string
}

func (b *emptyOscarBridge) OpenBoundCursor(_ context.Context, _ uint64, query string, args ...string) (uint64, error) {
	b.lastSQL, b.args = query, args
	return 1, nil
}
func (b *emptyOscarBridge) FetchCursor(context.Context, uint64, int, int) ([][]any, bool, error) {
	return [][]any{b.values}, true, nil
}
func (b *emptyOscarBridge) CloseCursor(context.Context, uint64) error { b.closed = true; return nil }

func TestMySQLOscarEmptyText(t *testing.T) {
	for _, bound := range []any{"", nil, " "} {
		b := &emptyOscarBridge{fakeOscarBridge: &fakeOscarBridge{}, values: []any{"", bound}}
		err := CheckMySQLEmptyTarget(t.Context(), &OscarWriter{bridge: b, session: 1}, "VARCHAR(1)")
		if bound == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "空串")
		}
		require.Equal(t, "SELECT CAST('' AS VARCHAR(1)), CAST(? AS VARCHAR(1))", b.lastSQL)
		require.Equal(t, []string{""}, b.args)
		require.True(t, b.closed)
	}
}
