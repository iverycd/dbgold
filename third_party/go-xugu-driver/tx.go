package xugu

import "database/sql/driver"

// Tx implements driver.Tx (SQLGO-CON-03/04).
type Tx struct {
	conn   *Conn
	closed bool
}

func (t *Tx) Commit() error {
	return t.end("Commit;")
}

func (t *Tx) Rollback() error {
	return t.end("Rollback;")
}

func (t *Tx) end(sql string) error {
	if t.closed {
		return errNotInTx
	}
	if t.conn == nil || t.conn.closed() {
		return driver.ErrBadConn
	}
	b, err := t.conn.sess.ExecSQL(sql, nil)
	t.closed = true
	t.conn.inTx = false
	if err != nil {
		return badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return wrapServer(err)
	}
	return nil
}
