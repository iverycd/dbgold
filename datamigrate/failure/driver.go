package failure

import (
	"errors"
	"strconv"
	"strings"

	"dbgold/internal/jdbcbridge"
	xugu "gitee.com/XuguDB/go-xugu-driver"
	"gitee.com/chunanyong/dm"
	mysql "github.com/go-sql-driver/mysql"
	mssql "github.com/microsoft/go-mssqldb"
	oranetwork "github.com/sijms/go-ora/v2/network"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// DriverError is the target's diagnostic, independent of migration context.
type DriverError struct {
	Message  string `json:"message"`
	Code     string `json:"code,omitempty"`
	SQLState string `json:"sql_state,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Context  string `json:"context,omitempty"`
	Hint     string `json:"hint,omitempty"`
	Column   string `json:"column,omitempty"`
}

type targetDriverError struct {
	cause      error
	diagnostic *DriverError
}

func (e *targetDriverError) Error() string { return e.cause.Error() }
func (e *targetDriverError) Unwrap() error { return e.cause }

// TargetDriver attaches the diagnostic at a target write call. Calling it
// around source reads, planning, or the repair ledger would misstate provenance.
func TargetDriver(err error) error {
	if err == nil || DriverDiagnostic(err) != nil {
		return err
	}
	diagnostic := driverDiagnosticFromCause(err)
	if diagnostic == nil {
		return err
	}
	return &targetDriverError{cause: err, diagnostic: diagnostic}
}

// DriverDiagnostic finds the first explicitly attributed target write error in
// wrapping order. It ignores unmarked errors even when they use the same driver.
func DriverDiagnostic(err error) *DriverError {
	var marked *targetDriverError
	if errors.As(err, &marked) {
		return marked.diagnostic
	}
	return nil
}

func driverDiagnosticFromCause(err error) *DriverError {
	switch e := err.(type) {
	case mongo.ServerError:
		var code string
		if codes := e.ErrorCodes(); len(codes) > 0 {
			code = driverNumber(int64(codes[0]))
		}
		return &DriverError{Message: e.Error(), Code: code}
	case *mysql.MySQLError:
		var state string
		if e.SQLState != [5]byte{} {
			state = string(e.SQLState[:])
		}
		return &DriverError{Message: e.Message, Code: driverNumber(int64(e.Number)), SQLState: state}
	case mssql.Error:
		return mssqlDiagnostic(e)
	case *mssql.Error:
		return mssqlDiagnostic(*e)
	case *oranetwork.OracleError:
		if e.ErrCode != 1013 && !oracleTaskConnectionError(e) {
			// go-ora may append a client-side parse position to Error().
			// Keep the original vendor diagnostic when the server supplied it.
			message := e.ErrMsg
			if message == "" {
				message = e.Error()
			}
			return &DriverError{Message: message, Code: driverNumber(int64(e.ErrCode))}
		}
	case *dm.DmError:
		// DM reports server errors with negative codes and has two batch
		// aggregates that keep the server's row errors in the rendered detail.
		if e.ErrCode < 0 || e.ErrCode == dm.ECGO_BATCH_ERROR.ErrCode || e.ErrCode == dm.EC_BP_WITH_ERROR.ErrCode {
			return &DriverError{Message: e.Error(), Code: driverNumber(int64(e.ErrCode))}
		}
	case *xugu.ServerError:
		return &DriverError{Message: e.Message, Code: e.Code, SQLState: e.SQLState}
	case *jdbcbridge.BridgeError:
		if diagnostic := e.Database; diagnostic != nil {
			return &DriverError{Message: diagnostic.Message, Code: driverNumber(int64(diagnostic.Code)), SQLState: diagnostic.SQLState}
		}
		// The bridge also uses this envelope for its own protocol and batch
		// lifecycle errors. Those replies have no database vendor code.
		if e.Code != 0 || e.SQLState != "" && !strings.HasPrefix(e.SQLState, "08") && e.SQLState != "25000" && e.SQLState != "57014" {
			return &DriverError{Message: e.Message, Code: driverNumber(int64(e.Code)), SQLState: e.SQLState}
		}
	case interface{ Get(byte) string }:
		// lib/pq, openGauss and HighGo expose the PostgreSQL protocol fields.
		if code, message := e.Get('C'), e.Get('M'); code != "" && message != "" {
			return &DriverError{Message: message, SQLState: code, Detail: e.Get('D'), Context: e.Get('W'), Hint: e.Get('H'), Column: e.Get('c')}
		}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if diagnostic := driverDiagnosticFromCause(cause); diagnostic != nil {
				return diagnostic
			}
		}
		return nil
	}
	if cause := errors.Unwrap(err); cause != nil {
		return driverDiagnosticFromCause(cause)
	}
	return nil
}

func mssqlDiagnostic(e mssql.Error) *DriverError {
	var details []string
	for _, item := range e.All {
		if item.Message != "" && item.Message != e.Message {
			details = append(details, item.Message)
		}
	}
	return &DriverError{Message: e.Message, Code: driverNumber(int64(e.Number)), Detail: strings.Join(details, "\n")}
}

func driverNumber(code int64) string {
	if code == 0 {
		return ""
	}
	return strconv.FormatInt(code, 10)
}
