package dm

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
)

// WatchWorksheet covers all I/O on an exclusively held session, including
// result pages fetched after QueryContext has returned. Call stop after closing
// the last rows and before returning the connection to its next caller.
func (dc *DmConnection) WatchWorksheet(ctx context.Context) (stop func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dc.closed.IsSet() || dc.Access == nil || dc.Access.dm_build_3 == nil {
		return nil, driver.ErrBadConn
	}
	if dc.worksheetContext != nil {
		return nil, errors.New("dm: worksheet already active")
	}
	socket := dc.Access.dm_build_3
	dc.worksheetContext = ctx
	done := make(chan struct{})
	disarm := context.AfterFunc(ctx, func() {
		defer close(done)
		dc.cancel(ctx.Err(), socket)
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			if !disarm() {
				<-done
			}
			dc.worksheetContext = nil
		})
	}, nil
}

// A transport EOF while fetching a page is different from reaching the end
// of a successful result set. Nil preserves the driver's legacy EOF behavior
// for callers outside the worksheet.
func (dc *DmConnection) worksheetFetchError(err error) error {
	if dc.worksheetContext == nil {
		return nil
	}
	if canceled := dc.worksheetContext.Err(); canceled != nil {
		return canceled
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// FinishWorksheetTransaction attaches the current request to the transport
// watcher. A worksheet transaction can span several independent HTTP requests.
func (dc *DmConnection) FinishWorksheetTransaction(ctx context.Context, commit bool) error {
	if err := dc.checkClosed(); err != nil {
		return err
	}
	if err := dc.watchCancel(ctx); err != nil {
		return err
	}
	defer dc.finish()
	if commit {
		return dc.Commit()
	}
	return dc.Rollback()
}
