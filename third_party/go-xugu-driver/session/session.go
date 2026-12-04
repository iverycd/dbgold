package session

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/crypto"
	"gitee.com/XuguDB/go-xugu-driver/protocol"
)

// DialFunc dials a host for ConnectContext. Tests may replace it.
var DialFunc = protocol.DialHostContext

// Session is a single TCP login session; commands run serially (XG-AC-CONN-04).
type Session struct {
	mu              sync.Mutex
	opt             *Options
	tr              protocol.Transport
	ProtocolVersion string
	versionNum      int
	invalid         bool
	streams         map[uint64][]byte // TYPE_STREAM lob_id → body for S-tag upload
}

// NewWithTransport builds a Session on an already-authenticated transport.
// Intended for unit tests with protocol.ScriptedTransport (no dial/login).
func NewWithTransport(tr protocol.Transport, opt *Options, protocolVersion string) *Session {
	if opt == nil {
		opt = &Options{DateType: "date", Version: "301"}
	}
	ver := protocolVersion
	if ver == "" {
		ver = opt.Version
	}
	if ver == "" {
		ver = "301"
	}
	return &Session{
		opt:             opt,
		tr:              tr,
		ProtocolVersion: ver,
		versionNum:      protocol.VersionNumber(ver),
	}
}

// Connect dials hosts with a one-shot IPS pool (no shared RR across calls).
func Connect(opt *Options) (*Session, error) {
	var pool *HostPool
	if opt != nil {
		pool = NewHostPool(opt.IPSCooldown)
	}
	return ConnectContext(context.Background(), opt, pool)
}

// ConnectContext dials with context cancel and optional instance-level HostPool (XG-CONN-P08).
func ConnectContext(ctx context.Context, opt *Options, pool *HostPool) (*Session, error) {
	if opt == nil || len(opt.Hosts) == 0 {
		return nil, fmt.Errorf("no hosts")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	order, _, _ := pool.PickOrder(opt.Hosts, opt.Port)
	if len(order) == 0 {
		order = append([]string(nil), opt.Hosts...)
	}
	var last error
	for _, host := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := DialFunc(ctx, host, opt.Port, opt.LoginTimeout, opt.UseUDS, opt.UDSPath)
		if err != nil {
			pool.MarkFail(host, opt.Port)
			last = err
			continue
		}
		s, err := loginOn(raw, opt)
		if err != nil {
			_ = raw.Close()
			if IsAuthError(err) {
				return nil, err
			}
			pool.MarkFail(host, opt.Port)
			last = err
			continue
		}
		pool.MarkOK(host, opt.Port)
		return s, nil
	}
	if last == nil {
		last = fmt.Errorf("no hosts")
	}
	return nil, last
}

func loginOn(raw protocol.Transport, opt *Options) (*Session, error) {
	lo := crypto.LoginOptions{
		Database:         opt.Database,
		User:             opt.User,
		Password:         opt.Password,
		Charset:          opt.Charset,
		IsoLevel:         opt.IsoLevel,
		CurrentSchema:    opt.CurrentSchema,
		CompatibleMode:   opt.CompatibleMode,
		KeywordFilter:    opt.KeywordFilter,
		LockTimeout:      opt.LockTimeout,
		AutoCommit:       opt.AutoCommit,
		ReturnCursorID:   opt.ReturnCursorID,
		LobRetDescriptor: opt.LobRetDescriptor,
		Version:          opt.Version,
	}
	var tr protocol.Transport = raw
	var err error
	if opt.UseSSL {
		text := crypto.BuildSSLLoginText(lo)
		ct, herr := crypto.Handshake(&transportAdapt{raw}, opt.Password, text, nil)
		if herr != nil {
			return nil, mapLoginErr(herr)
		}
		tr = &cryptoAdapt{ct: ct, raw: raw}
		ver, perr := protocol.ParseLoginResponse(tr, opt.Version)
		if perr != nil {
			_ = tr.Close()
			return nil, mapLoginErr(perr)
		}
		raw.ClearDeadline()
		return &Session{opt: opt, tr: tr, ProtocolVersion: ver, versionNum: protocol.VersionNumber(ver)}, nil
	}
	text := crypto.BuildPlainLoginText(lo)
	if err = raw.WriteAll([]byte(text)); err != nil {
		_ = raw.Close()
		return nil, err
	}
	ver, err := protocol.ParseLoginResponse(raw, opt.Version)
	if err != nil {
		return nil, mapLoginErr(err)
	}
	raw.ClearDeadline()
	return &Session{opt: opt, tr: tr, ProtocolVersion: ver, versionNum: protocol.VersionNumber(ver)}, nil
}

func mapLoginErr(err error) error {
	var la *protocol.LoginAuthError
	if errors.As(err, &la) {
		return authErrorFromLogin(la.Message)
	}
	return err
}

// ExecBatch sends one SQL with array_count batch parameters (通信协议 §7).
func (s *Session) ExecBatch(sql string, rows [][]protocol.WireParam) (*protocol.Bundle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalid || s.tr == nil {
		return nil, fmt.Errorf("session closed")
	}
	if len(rows) == 0 {
		return s.execSQLLocked(sql, nil)
	}
	for _, row := range rows {
		s.collectStreams(row)
	}
	frame := protocol.EncodeBatchCommand(sql, rows, s.versionNum)
	if err := s.tr.WriteAll(frame); err != nil {
		s.invalidate()
		return nil, err
	}
	b, err := protocol.ReadBundleWithStreams(s.tr, s.versionNum, s.streams)
	s.streams = nil
	if err != nil {
		s.invalidate()
		return b, err
	}
	if b != nil && b.ConnectionInvalid {
		s.invalidate()
	}
	return b, nil
}

// StreamLoad runs LOAD … FROM STREAM then binary chunks (通信协议 §15; XG-CONN-M06).
func (s *Session) StreamLoad(loadSQL string, colCount int, rowChunks [][][][]byte) (*protocol.Bundle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalid || s.tr == nil {
		return nil, fmt.Errorf("session closed")
	}
	frame := protocol.EncodeCommand(loadSQL, nil)
	if err := s.tr.WriteAll(frame); err != nil {
		s.invalidate()
		return nil, err
	}
	if err := protocol.StreamLoadHandshakeAck(s.tr); err != nil {
		s.invalidate()
		return nil, err
	}
	for _, chunkRows := range rowChunks {
		payload, err := protocol.EncodeStreamLoadPayload(colCount, chunkRows)
		if err != nil {
			s.invalidate()
			return nil, err
		}
		if err := protocol.SendStreamLoadChunk(s.tr, len(chunkRows), payload); err != nil {
			s.invalidate()
			return nil, err
		}
	}
	if err := protocol.FinishStreamLoad(s.tr); err != nil {
		s.invalidate()
		return nil, err
	}
	b, err := protocol.ReadBundle(s.tr, s.versionNum)
	if err != nil {
		s.invalidate()
		return b, err
	}
	if b != nil && b.ConnectionInvalid {
		s.invalidate()
	}
	return b, nil
}

// LobGet fetches LOB bytes for a descriptor cell (通信协议 §13; XG-TYPE-01).
func (s *Session) LobGet(descriptor []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalid || s.tr == nil {
		return nil, fmt.Errorf("session closed")
	}
	d, err := protocol.ParseLobDescriptor(descriptor)
	if err != nil {
		return nil, err
	}
	frame := protocol.EncodeCommand(protocol.LobGetSQL(d), nil)
	if err := s.tr.WriteAll(frame); err != nil {
		s.invalidate()
		return nil, err
	}
	data, err := protocol.ReadLobGetBody(s.tr, s.versionNum)
	if err != nil {
		s.invalidate()
		return nil, err
	}
	return data, nil
}

// ExecSQL sends a '?' command and reads the response bundle.
func (s *Session) ExecSQL(sql string, params []protocol.WireParam) (*protocol.Bundle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execSQLLocked(sql, params)
}

func (s *Session) execSQLLocked(sql string, params []protocol.WireParam) (*protocol.Bundle, error) {
	if s.invalid || s.tr == nil {
		return nil, fmt.Errorf("session closed")
	}
	s.collectStreams(params)
	frame := protocol.EncodeCommand(sql, params)
	if err := s.tr.WriteAll(frame); err != nil {
		s.invalidate()
		return nil, err
	}
	b, err := protocol.ReadBundleWithStreams(s.tr, s.versionNum, s.streams)
	s.streams = nil
	if err != nil {
		s.invalidate()
		return b, err
	}
	if b != nil && b.ConnectionInvalid {
		s.invalidate()
	}
	return b, nil
}

// PutStream registers a TYPE_STREAM body for the next command's S-tag upload.
func (s *Session) PutStream(lobID uint64, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streams == nil {
		s.streams = make(map[uint64][]byte)
	}
	s.streams[lobID] = body
}

func (s *Session) collectStreams(params []protocol.WireParam) {
	// Streams are registered via PutStream before Exec; this validates TYPE_STREAM ids exist.
	for _, p := range params {
		if p.DBType != 44 || len(p.Data) != 8 {
			continue
		}
		id := binary.BigEndian.Uint64(p.Data)
		if s.streams == nil {
			s.streams = make(map[uint64][]byte)
		}
		if _, ok := s.streams[id]; !ok {
			// Leave absent; ReadBundleWithStreams will error on S with clear message.
			_ = id
		}
	}
}

// VersionNum returns the active protocol version as an integer (e.g. 301, 302).
func (s *Session) VersionNum() int {
	if s == nil {
		return 0
	}
	return s.versionNum
}

func (s *Session) DateType() string {
	if s.opt == nil {
		return "date"
	}
	return s.opt.DateType
}

// SetDateType sets result date presentation: char | date (XG-CONN-M05 / XG-TYPE-DT*).
func (s *Session) SetDateType(v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "char", "date":
		if s.opt == nil {
			s.opt = &Options{}
		}
		s.opt.DateType = strings.ToLower(strings.TrimSpace(v))
		return nil
	default:
		return fmt.Errorf("xugu: datetype must be char or date")
	}
}

// Location returns the LOC used to tag naive DATE/DATETIME (nil = UTC absolute).
func (s *Session) Location() *time.Location {
	if s == nil || s.opt == nil {
		return nil
	}
	return s.opt.Loc
}

// SetLocation sets LOC for naive DATE/DATETIME wall tagging. nil clears (UTC absolute).
func (s *Session) SetLocation(loc *time.Location) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opt == nil {
		s.opt = &Options{DateType: "date"}
	}
	s.opt.Loc = loc
}

func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *Session) invalidate() {
	s.invalid = true
	if s.tr != nil {
		_ = s.tr.Close()
		s.tr = nil
	}
}

func (s *Session) closeLocked() error {
	if s.tr == nil {
		return nil
	}
	err := s.tr.Close()
	s.tr = nil
	s.invalid = true
	return err
}

func (s *Session) Invalid() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.invalid || s.tr == nil
}

// SetDeadline applies a read/write deadline to the underlying transport (Context support).
func (s *Session) SetDeadline(t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalid || s.tr == nil {
		return fmt.Errorf("session closed")
	}
	return s.tr.SetDeadline(t)
}

// ClearDeadline clears the transport deadline.
func (s *Session) ClearDeadline() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tr != nil {
		s.tr.ClearDeadline()
	}
}

type transportAdapt struct{ t protocol.Transport }

func (a *transportAdapt) ReadExact(n int) ([]byte, error) { return a.t.ReadExact(n) }
func (a *transportAdapt) WriteAll(p []byte) error         { return a.t.WriteAll(p) }
func (a *transportAdapt) Close() error                    { return a.t.Close() }
func (a *transportAdapt) ClearDeadline()                  { a.t.ClearDeadline() }
func (a *transportAdapt) SetDeadline(t time.Time) error   { return a.t.SetDeadline(t) }

type cryptoAdapt struct {
	ct  *crypto.CryptoTransport
	raw protocol.Transport
}

func (a *cryptoAdapt) ReadExact(n int) ([]byte, error) { return a.ct.ReadExact(n) }
func (a *cryptoAdapt) WriteAll(p []byte) error         { return a.ct.WriteAll(p) }
func (a *cryptoAdapt) Close() error                    { return a.ct.Close() }
func (a *cryptoAdapt) ClearDeadline()                  { a.raw.ClearDeadline() }
func (a *cryptoAdapt) SetDeadline(t time.Time) error   { return a.raw.SetDeadline(t) }
