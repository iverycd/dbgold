package session

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Options is the parsed key=value; DSN (SQLGO-DRV-04, XG-CONN-P*).
type Options struct {
	Hosts            []string
	Port             int
	Database         string
	User             string
	Password         string
	Charset          string
	UseSSL           bool
	AutoCommit       bool
	LoginTimeout     time.Duration
	IsoLevel         string
	CurrentSchema    string
	CompatibleMode   string
	KeywordFilter    string
	LockTimeout      int
	ReturnCursorID   bool
	LobRetDescriptor bool
	Version          string
	DateType         string
	// Loc tags naive DATE/DATETIME wall clocks (old-driver LOC). Default time.Local.
	// nil only if caller clears via SetLocation(nil) → UTC absolute / no attach.
	// DATETIME_TZ ignores Loc on read (wire offset). DSN: LOC=UTC|Local|Asia/Shanghai|…
	Loc         *time.Location
	IPSCooldown time.Duration // host:port fail cooldown; default 30s (XG-CONN-P08)
	UseUDS      bool          // optional localhost Unix socket (non-Windows)
	UDSPath     string        // default /tmp/.xugu.sock when UseUDS
}

// ParseDSN parses a Xugu key=value; connection string.
func ParseDSN(dsn string) (*Options, error) {
	kv := make(map[string]string)
	parts := strings.Split(dsn, ";")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("invalid DSN segment %q", p)
		}
		key := strings.TrimSpace(p[:eq])
		val := strings.TrimSpace(p[eq+1:])
		kv[strings.ToUpper(key)] = val
	}

	var hosts []string
	for _, hk := range []string{"IP", "HOST", "IPS"} {
		if v, ok := kv[hk]; ok && v != "" {
			for _, h := range strings.Split(v, ",") {
				h = strings.TrimSpace(h)
				if h != "" {
					hosts = append(hosts, h)
				}
			}
			break
		}
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("DSN missing host/IP")
	}

	port := 5138
	if v, ok := kv["PORT"]; ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("invalid Port: %s", v)
		}
		port = n
	}

	database := first(kv, "DB", "DATABASE")
	user := kv["USER"]
	password := first(kv, "PWD", "PASSWORD")
	if database == "" || user == "" {
		return nil, fmt.Errorf("DSN requires DB and User")
	}

	charset := first(kv, "CHAR_SET", "CHARSET")
	if charset == "" {
		charset = "utf8"
	}

	o := &Options{
		Hosts:          hosts,
		Port:           port,
		Database:       database,
		User:           user,
		Password:       password,
		Charset:        charset,
		UseSSL:         isTruthy(first(kv, "USE_SSL", "USESSL")),
		AutoCommit:     true,
		LoginTimeout:   1800 * time.Second,
		ReturnCursorID: true,
		Version:        "301",
		DateType:       "date",     // Go/GORM 默认原生 time.Time；DATETYPE=char 可改字符串
		Loc:            time.Local, // 对齐旧驱动；可用 LOC=UTC / IANA 覆盖
		IPSCooldown:    DefaultIPSCooldown,
		UseUDS:         isTruthy(first(kv, "USE_UDS", "USEUDS")),
		UDSPath:        first(kv, "UDS_PATH", "UDSPATH"),
	}
	if v, ok := kv["AUTO_COMMIT"]; ok {
		o.AutoCommit = isTruthy(v)
	}
	if v := kv["VERSION"]; v != "" {
		o.Version = v
	}
	if v := kv["DATETYPE"]; v != "" {
		o.DateType = strings.ToLower(v)
	}
	if v := first(kv, "LOC", "LOCATION", "TIMEZONE", "TIME_ZONE"); v != "" {
		loc, err := ParseLocation(v)
		if err != nil {
			return nil, err
		}
		o.Loc = loc
	}
	if v := first(kv, "LOGIN_TIMEOUT", "DIALTIMEOUT", "CONNECT_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			o.LoginTimeout = time.Duration(n) * time.Second
		}
	}
	if v := kv["ISO_LEVEL"]; v != "" {
		o.IsoLevel = v
	}
	if v := first(kv, "CURRENT_SCHEMA", "SCHEMA"); v != "" {
		o.CurrentSchema = v
	}
	if v := kv["COMPATIBLE_MODE"]; v != "" {
		o.CompatibleMode = v
	}
	if v := kv["KEYWORD_FILTER"]; v != "" {
		o.KeywordFilter = v
	}
	if v := kv["LOCK_TIMEOUT"]; v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			o.LockTimeout = n
		}
	}
	if v, ok := kv["RETURN_CURSOR_ID"]; ok {
		o.ReturnCursorID = isTruthy(v)
	}
	if v := first(kv, "LOB_RET", "LOBRET"); v != "" {
		o.LobRetDescriptor = strings.EqualFold(v, "descriptor") || isTruthy(v)
	}
	if v := first(kv, "IPS_COOLDOWN", "IPS_COOLDOWN_SEC", "IPSCOOLDOWN"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			o.IPSCooldown = time.Duration(n) * time.Second
		}
	}
	return o, nil
}

func first(kv map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := kv[k]; ok && v != "" {
			return v
		}
	}
	return ""
}

func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "on", "true", "yes":
		return true
	default:
		return false
	}
}

// ParseLocation resolves LOC DSN values: UTC, Local/Auto, or IANA names.
func ParseLocation(v string) (*time.Location, error) {
	v = strings.TrimSpace(v)
	switch strings.ToLower(v) {
	case "", "utc", "gmt", "z":
		return time.UTC, nil
	case "local", "auto":
		return time.Local, nil
	default:
		loc, err := time.LoadLocation(v)
		if err != nil {
			return nil, fmt.Errorf("invalid LOC=%q: %w", v, err)
		}
		return loc, nil
	}
}
