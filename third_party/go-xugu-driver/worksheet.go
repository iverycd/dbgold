package xugu

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

type worksheetDirKey struct{}

// WithWorksheetTempDir places deferred LOB events in the execution's private
// result directory, so application startup cleanup also covers a hard crash.
func WithWorksheetTempDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, worksheetDirKey{}, dir)
}

type worksheetEvent struct {
	Kind   byte
	Fields []protocol.FieldMeta
	Row    [][]byte
	Count  int64
}

// worksheetDisconnected keeps the original failure available to the caller
// without signalling database/sql to replay a command with ambiguous commit.
type worksheetDisconnected struct{ cause error }

func (e *worksheetDisconnected) Error() string {
	return "xugu: worksheet disconnected: " + e.cause.Error()
}
func (e *worksheetDisconnected) Unwrap() error { return e.cause }
func WorksheetLost(err error) bool             { var e *worksheetDisconnected; return errors.As(err, &e) }

// ExecuteWorksheet consumes all shapes of a single execution without guessing
// its kind or replaying the SQL. Rows are delivered before the next is read.
func (c *Conn) ExecuteWorksheet(ctx context.Context, query string, args []any, columns func([]string, []string) error, row func([]any) error, command func(int64) error) (resultErr error) {
	if columns == nil || row == nil || command == nil {
		return errors.New("xugu: missing worksheet result callback")
	}
	if c.closed() {
		return &worksheetDisconnected{errConnClosed}
	}
	defer func() {
		if resultErr != nil && c.sess.Invalid() {
			resultErr = &worksheetDisconnected{resultErr}
		}
	}()
	var params []protocol.WireParam
	if len(args) > 0 {
		nv := make([]driver.NamedValue, len(args))
		for i, arg := range args {
			nv[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
			if v, ok := arg.(sql.NamedArg); ok {
				nv[i].Name = v.Name
				nv[i].Value = v.Value
			}
		}
		var err error
		params, err = types.BindNamedValuesLoc(query, nv, c.bindLoc())
		if err != nil {
			return err
		}
		c.applyPresets(params)
	}
	var fields []protocol.FieldMeta
	var spool *os.File
	var pendingPath string
	var writer *bufio.Writer
	var encoder *gob.Encoder
	defer func() {
		if spool != nil {
			_ = spool.Close()
			if pendingPath != "" {
				_ = os.Remove(pendingPath)
			}
		}
	}()
	emit := func(event worksheetEvent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch event.Kind {
		case 'A':
			fields = event.Fields
			names, dbTypes := make([]string, len(fields)), make([]string, len(fields))
			for i, f := range fields {
				names[i], dbTypes[i] = f.Name, types.TypeName(f.TypeID)
			}
			return columns(names, dbTypes)
		case 'U':
			return command(event.Count)
		case 'R':
			if len(fields) != len(event.Row) {
				return fmt.Errorf("xugu: worksheet row width changed")
			}
			values := make([]any, len(fields))
			remaining := protocol.MaxWorksheetRowBytes
			for i, cell := range event.Row {
				v, err := types.DecodeCellLoc(fields[i].TypeID, cell, c.sess.DateType(), c.sess.Location())
				if err != nil {
					return err
				}
				if ref, ok := v.(types.LobRef); ok {
					data, err := c.sess.WorksheetLOB(ctx, ref.Data, remaining)
					if err != nil {
						return err
					}
					remaining -= len(data)
					if int16(fields[i].TypeID) == types.TypeClob {
						v = string(data)
					} else {
						v = data
					}
				} else {
					remaining -= len(cell)
				}
				if remaining < 0 {
					return fmt.Errorf("xugu: worksheet row exceeds %d bytes", protocol.MaxWorksheetRowBytes)
				}
				values[i] = v
			}
			return row(values)
		}
		return fmt.Errorf("xugu: invalid worksheet event")
	}
	// A descriptor can only be fetched after the current command's terminating
	// K tag. Preserve later events on disk in order; never issue nested commands
	// on the response stream or buffer the remainder in memory.
	send := func(e worksheetEvent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if encoder == nil && e.Kind == 'R' {
			for i, cell := range e.Row {
				t := int16(fields[i].TypeID)
				if (t == types.TypeClob || t == types.TypeBlob) && len(cell) > 0 && protocol.IsDescriptorLobFlag(cell[0]) {
					var err error
					dir, _ := ctx.Value(worksheetDirKey{}).(string)
					spool, err = os.CreateTemp(dir, "dbgold-xugu-worksheet-*")
					if err != nil {
						return err
					}
					// POSIX can unlink a still-open spool, including on process death.
					// Windows removes it in the deferred close path.
					if err := os.Remove(spool.Name()); err != nil {
						pendingPath = spool.Name()
					}
					writer = bufio.NewWriter(spool)
					encoder = gob.NewEncoder(writer)
					break
				}
			}
		}
		if encoder != nil {
			return encoder.Encode(e)
		}
		return emit(e)
	}
	events := false
	sink := &protocol.ResultConsumer{
		Columns:  func(f []protocol.FieldMeta) error { events = true; return send(worksheetEvent{Kind: 'A', Fields: f}) },
		Row:      func(v [][]byte) error { return send(worksheetEvent{Kind: 'R', Row: v}) },
		Affected: func(n int64) error { events = true; return send(worksheetEvent{Kind: 'U', Count: n}) },
		Output: func(v protocol.OutputValue) error {
			events = true
			name := "return_value"
			if v.Tag == 'P' {
				name = fmt.Sprintf("out_%d", v.Index)
			}
			if err := send(worksheetEvent{Kind: 'A', Fields: []protocol.FieldMeta{{Name: name, TypeID: v.TypeID}}}); err != nil {
				return err
			}
			return send(worksheetEvent{Kind: 'R', Row: [][]byte{v.Data}})
		},
	}
	b, err := c.sess.StreamWorksheet(ctx, query, params, sink)
	if err != nil {
		return err
	}
	if encoder != nil {
		if err = writer.Flush(); err != nil {
			return err
		}
		if _, err = spool.Seek(0, io.SeekStart); err != nil {
			return err
		}
		decoder := gob.NewDecoder(bufio.NewReader(spool))
		for {
			var e worksheetEvent
			err = decoder.Decode(&e)
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if err = emit(e); err != nil {
				return err
			}
		}
	}
	if err = b.ServerError(); err != nil {
		return wrapServer(err)
	}
	if !events {
		return command(0)
	}
	return nil
}
