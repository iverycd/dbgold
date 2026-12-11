package session

import (
	"context"
	"fmt"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
)

// worksheetIO holds the physical session across one complete wire operation.
// Interrupt the borrowed transport directly: SetDeadline on Session itself
// waits behind the same mutex as the blocked read. Always join the callback
// before releasing the mutex, so it cannot interrupt a later statement.
func (s *Session) worksheetIO(ctx context.Context, fn func(protocol.Transport) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.invalid || s.tr == nil {
		return fmt.Errorf("xugu: worksheet connection closed")
	}
	tr := s.tr
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = tr.SetDeadline(time.Now()); close(stopped) })
	err := fn(tr)
	if !stop() {
		<-stopped
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		s.invalidate()
	}
	return err
}

func (s *Session) StreamWorksheet(ctx context.Context, sql string, params []protocol.WireParam, sink *protocol.ResultConsumer) (*protocol.Bundle, error) {
	var bundle *protocol.Bundle
	err := s.worksheetIO(ctx, func(tr protocol.Transport) error {
		s.collectStreams(params)
		defer func() { s.streams = nil }()
		if err := tr.WriteAll(protocol.EncodeCommand(sql, params)); err != nil {
			return err
		}
		var err error
		bundle, err = protocol.ReadBundleResults(tr, s.versionNum, s.streams, sink)
		return err
	})
	return bundle, err
}

func (s *Session) WorksheetLOB(ctx context.Context, desc []byte, maxBytes int) ([]byte, error) {
	d, err := protocol.ParseLobDescriptor(desc)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 || d.Limit > int64(maxBytes) {
		return nil, fmt.Errorf("xugu: LOB exceeds worksheet row budget")
	}
	var data []byte
	err = s.worksheetIO(ctx, func(tr protocol.Transport) error {
		if err := tr.WriteAll(protocol.EncodeCommand(protocol.LobGetSQL(d), nil)); err != nil {
			return err
		}
		var err error
		data, err = protocol.ReadLobGetBodyLimited(tr, s.versionNum, maxBytes)
		return err
	})
	return data, err
}
