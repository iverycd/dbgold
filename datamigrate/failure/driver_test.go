package failure

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"dbgold/internal/jdbcbridge"
	xugu "gitee.com/XuguDB/go-xugu-driver"
	"gitee.com/chunanyong/dm"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	mssql "github.com/microsoft/go-mssqldb"
	oranetwork "github.com/sijms/go-ora/v2/network"
	"github.com/stretchr/testify/require"
)

func TestTargetDriverPreservesWriteCauseAndUnderlyingDiagnostic(t *testing.T) {
	server := &pq.Error{Message: "invalid input syntax", Code: "22P02", Detail: "first line\nsecond line", Where: `COPY items, line 2, column qty: "abc"`, Hint: "check qty", Column: "qty"}
	wrapped := fmt.Errorf("page 7: %w", server)
	require.Nil(t, DriverDiagnostic(wrapped), "source and target drivers use the same error types")
	marked := TargetDriver(wrapped)
	require.Equal(t, wrapped.Error(), marked.Error())
	require.ErrorIs(t, marked, server)
	require.Same(t, marked, TargetDriver(marked))
	join := errors.Join(errors.New("progress update failed"), fmt.Errorf("copy failed: %w", marked))
	require.Equal(t, &DriverError{Message: server.Message, SQLState: "22P02", Detail: server.Detail, Context: server.Where, Hint: server.Hint, Column: server.Column}, DriverDiagnostic(join))
}

func TestTargetDriverUsesVendorMessageAndCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want DriverError
	}{
		{"mysql", &mysql.MySQLError{Number: 1050, SQLState: [5]byte{'4', '2', 'S', '0', '1'}, Message: "Table already exists"}, DriverError{Message: "Table already exists", Code: "1050", SQLState: "42S01"}},
		{"sqlserver", mssql.Error{Number: 547, State: 3, Message: "constraint conflict", All: []mssql.Error{{Message: "insert rejected"}}}, DriverError{Message: "constraint conflict", Code: "547", Detail: "insert rejected"}},
		{"oracle", &oranetwork.OracleError{ErrCode: 942, ErrMsg: "ORA-00942: table or view does not exist"}, DriverError{Message: "ORA-00942: table or view does not exist", Code: "942"}},
		{"dameng", &dm.DmError{ErrCode: -1, ErrText: "constraint failure"}, DriverError{Message: "Error -1: constraint failure", Code: "-1"}},
		{"xugu", &xugu.ServerError{Code: "E5021", SQLState: "23000", Message: "duplicate key"}, DriverError{Message: "duplicate key", Code: "E5021", SQLState: "23000"}},
		{"oscar", &jdbcbridge.BridgeError{Code: 2003, SQLState: "23502", Message: "null value"}, DriverError{Message: "null value", Code: "2003", SQLState: "23502"}},
		{"oscar batch", &jdbcbridge.BridgeError{Message: "batch failed (successful batch entries: 1)", Database: &jdbcbridge.DatabaseDiagnostic{Code: 1001, SQLState: "23505", Message: "duplicate key\nconstraint id"}}, DriverError{Message: "duplicate key\nconstraint id", Code: "1001", SQLState: "23505"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, &tc.want, DriverDiagnostic(TargetDriver(tc.err)))
		})
	}
}

func TestTargetDriverSkipsLocalAndTransportErrors(t *testing.T) {
	for _, err := range []error{
		nil, context.Canceled, context.DeadlineExceeded, driver.ErrBadConn,
		errors.New("不能将含小数的 NUMERIC 写入 INT"), dm.ECGO_DATA_CONVERTION_ERROR,
		&jdbcbridge.BridgeError{Message: "Oscar bridge protocol version mismatch"},
		&jdbcbridge.BridgeError{Message: "Oscar JDBC batch cancelled or closed", SQLState: "57014"},
		&oranetwork.OracleError{ErrCode: 12541},
	} {
		require.Nil(t, DriverDiagnostic(TargetDriver(err)))
	}
}
