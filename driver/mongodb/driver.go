package mongodb

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"dbgold/driver/driverconfig"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Driver struct {
	client *mongo.Client
}

func New() *Driver { return &Driver{} }

func (d *Driver) Connect(ctx context.Context, opts driverconfig.ConnectOptions) error {
	if err := d.Close(); err != nil {
		return err
	}
	client, err := Open(ctx, opts)
	if err == nil {
		d.client = client
	}
	return err
}

func (d *Driver) Ping(ctx context.Context) error {
	if d.client == nil {
		return errors.New("MongoDB 尚未连接")
	}
	return connectionError(ctx, d.client.Ping(ctx, nil))
}

func (d *Driver) Close() error {
	client := d.client
	d.client = nil
	return Close(client)
}

// Close also releases resources when the request or migration was cancelled.
func Close(client *mongo.Client) error {
	if client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return client.Disconnect(ctx)
}

// Open verifies connectivity and authentication. mongo.Connect alone only
// constructs a client and starts background monitoring.
func Open(ctx context.Context, opts driverconfig.ConnectOptions) (*mongo.Client, error) {
	cfg, err := clientOptions(opts)
	if err != nil {
		return nil, err
	}
	return openClient(ctx, cfg)
}

func openClient(ctx context.Context, cfg *options.ClientOptions) (*mongo.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, err := mongo.Connect(cfg)
	if err != nil {
		return nil, connectionError(ctx, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err = client.Ping(ctx, nil); err != nil {
		_ = Close(client)
		return nil, connectionError(ctx, err)
	}
	return client, nil
}

// Handshake errors can contain server-supplied text. Only expose the reason
// category to the HTTP logger and the migration report.
func connectionError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var serverErr mongo.ServerError
	if errors.As(err, &serverErr) && (serverErr.HasErrorCode(18) || serverErr.HasErrorCode(13)) {
		return errors.New("MongoDB 认证失败，请检查用户名、密码和认证库")
	}
	if mongo.IsTimeout(err) {
		return errors.New("MongoDB 连接超时，请检查地址、端口、TLS 和副本集配置")
	}
	return errors.New("MongoDB 连接失败，请检查地址、端口、TLS、副本集和认证配置")
}

// ValidateOptions checks saved connection fields without making a network request.
func ValidateOptions(opts driverconfig.ConnectOptions) error {
	_, err := clientOptions(opts)
	return err
}

func clientOptions(opts driverconfig.ConnectOptions) (*options.ClientOptions, error) {
	if !validHost(opts.Host) || opts.Port < 1 || opts.Port > 65535 {
		return nil, errors.New("MongoDB 主机或端口无效，主机仅接受主机名或 IP 地址")
	}
	hosts := []string{net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))}
	if strings.TrimSpace(opts.MongoSeeds) != "" {
		for seed := range strings.SplitSeq(opts.MongoSeeds, ",") {
			host, port, err := net.SplitHostPort(strings.TrimSpace(seed))
			n, parseErr := strconv.ParseUint(port, 10, 16)
			if err != nil || !validHost(host) || parseErr != nil || n == 0 {
				return nil, errors.New("MongoDB 附加节点须为以逗号分隔的 host:port，IPv6 请使用 [地址]:端口")
			}
			hosts = append(hosts, net.JoinHostPort(host, strconv.Itoa(int(n))))
		}
	}
	if opts.Database != "" {
		if err := ValidateDatabase(opts.Database); err != nil {
			return nil, err
		}
	}
	if (opts.Username == "") != (opts.Password == "") || (opts.Username != "" && strings.TrimSpace(opts.Username) == "") {
		return nil, errors.New("MongoDB 用户名和密码须同时填写或同时留空")
	}
	authSource := opts.MongoAuthSource
	if authSource == "" {
		authSource = "admin"
	}
	if !validDatabaseName(authSource) {
		return nil, errors.New("MongoDB 认证库名称无效")
	}

	cfg := options.Client().SetHosts(hosts).SetConnectTimeout(10 * time.Second).SetServerSelectionTimeout(15 * time.Second)
	if opts.Username != "" {
		cfg.SetAuth(options.Credential{Username: opts.Username, Password: opts.Password, AuthSource: authSource})
	}
	if name := opts.MongoReplicaSet; name != "" {
		if strings.ContainsAny(name, "/\\?@,=&") || strings.IndexFunc(name, spaceOrControl) >= 0 {
			return nil, errors.New("MongoDB 副本集名称无效")
		}
		cfg.SetReplicaSet(name)
	}
	if opts.MongoTLS {
		cfg.SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	return cfg, nil
}

func validHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if host == "" || strings.Trim(host, ".") == "" {
		return false
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func spaceOrControl(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }

func validDatabaseName(name string) bool {
	return len(name) > 0 && len(name) < 64 && strings.IndexFunc(name, spaceOrControl) < 0 &&
		!strings.ContainsAny(name, "/\\.\"$*<>:|?")
}

// ValidateDatabase is for migration scopes. A system database such as admin
// may still be used as the separate authentication database.
func ValidateDatabase(name string) error {
	if !validDatabaseName(name) {
		return errors.New("MongoDB 数据库名称须为 1 到 63 字节，不能包含空白、控制字符或 / \\ . \" $ * < > : | ?")
	}
	switch strings.ToLower(name) {
	case "admin", "config", "local":
		return errors.New("不支持迁移 MongoDB 系统库 admin、config、local")
	}
	return nil
}

// ListDatabases returns only authorized application databases.
func ListDatabases(ctx context.Context, client *mongo.Client) ([]string, error) {
	names, err := client.ListDatabaseNames(ctx, bson.D{}, options.ListDatabases().SetAuthorizedDatabases(true))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("MongoDB 读取数据库列表失败，请检查列库权限或手动输入业务库名称")
	}
	names = slices.DeleteFunc(names, func(name string) bool { return ValidateDatabase(name) != nil })
	slices.Sort(names)
	return names, nil
}
