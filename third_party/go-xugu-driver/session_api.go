package xugu

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

// SelectDB switches the current database (XG-CONN-M04). Illegal names are rejected client-side.
func (c *Conn) SelectDB(name string) error {
	if c.closed() {
		return errConnClosed
	}
	name = strings.TrimSpace(name)
	if err := validateDBName(name); err != nil {
		return err
	}
	b, err := c.sess.ExecSQL("USE "+name, nil)
	if err != nil {
		return badConn(err)
	}
	if err := b.ServerError(); err != nil {
		// Connection remains usable per XG-CONN-M04.
		return wrapServer(err)
	}
	return nil
}

// SetAutoCommit toggles auto-commit at runtime (XG-CONN-M01).
func (c *Conn) SetAutoCommit(on bool) error {
	if c.closed() {
		return errConnClosed
	}
	sql := "set auto commit off"
	if on {
		sql = "set auto commit on"
	}
	b, err := c.sess.ExecSQL(sql, nil)
	if err != nil {
		return badConn(err)
	}
	if err := b.ServerError(); err != nil {
		return wrapServer(err)
	}
	if c.opt != nil {
		c.opt.AutoCommit = on
	}
	return nil
}

// SetDateType sets DATE/TIME/DATETIME result presentation: char | date (XG-CONN-M05).
func (c *Conn) SetDateType(v string) error {
	if c.closed() {
		return errConnClosed
	}
	return c.sess.SetDateType(v)
}

// DateType returns the current datetype setting.
func (c *Conn) DateType() string {
	if c == nil || c.sess == nil {
		return "date"
	}
	return c.sess.DateType()
}

// SetLocation sets LOC for naive DATE/DATETIME (wall tag / pack). nil clears to UTC absolute.
func (c *Conn) SetLocation(loc *time.Location) error {
	if c.closed() {
		return errConnClosed
	}
	c.sess.SetLocation(loc)
	if c.opt != nil {
		c.opt.Loc = loc
	}
	return nil
}

// Location returns the current LOC (nil means UTC absolute for naive types).
func (c *Conn) Location() *time.Location {
	if c == nil || c.sess == nil {
		return nil
	}
	return c.sess.Location()
}

func validateDBName(name string) error {
	if name == "" {
		return fmt.Errorf("xugu: empty database name")
	}
	for i, r := range name {
		ok := r == '_' || unicode.IsLetter(r) || (i > 0 && (unicode.IsDigit(r) || r == '$'))
		if !ok {
			return fmt.Errorf("xugu: illegal database name %q", name)
		}
	}
	return nil
}
