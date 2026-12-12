package mongodb

import (
	"context"
	"strings"
	"testing"

	"dbgold/driver/driverconfig"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
)

func TestClientOptionsSeparateCredentialsAndDatabase(t *testing.T) {
	opts := driverconfig.ConnectOptions{Host: "2001:db8::1", Port: 27017, Database: "订单",
		MongoSeeds: "mongo2:27018, [2001:db8::3]:27019", MongoReplicaSet: "rs0", MongoTLS: true,
		Username: "user@local", Password: "p#@/;?&=%"}
	cfg, err := clientOptions(opts)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	require.Equal(t, []string{"[2001:db8::1]:27017", "mongo2:27018", "[2001:db8::3]:27019"}, cfg.Hosts)
	require.Equal(t, opts.Username, cfg.Auth.Username)
	require.Equal(t, opts.Password, cfg.Auth.Password)
	require.Equal(t, "admin", cfg.Auth.AuthSource)
	require.Equal(t, "rs0", *cfg.ReplicaSet)
	require.NotNil(t, cfg.TLSConfig)
	require.False(t, cfg.TLSConfig.InsecureSkipVerify)

	opts.MongoAuthSource, opts.Database = "permissions", ""
	cfg, err = clientOptions(opts)
	require.NoError(t, err)
	require.Equal(t, "permissions", cfg.Auth.AuthSource)

	cfg, err = clientOptions(driverconfig.ConnectOptions{Host: "localhost", Port: 27017})
	require.NoError(t, err)
	require.Nil(t, cfg.Auth)
	require.Nil(t, cfg.ReplicaSet)
	require.Nil(t, cfg.TLSConfig)
}

func TestMongoConnectionValidation(t *testing.T) {
	for _, alter := range []func(*driverconfig.ConnectOptions){
		func(o *driverconfig.ConnectOptions) { o.Host = "mongodb://user:secret@server" },
		func(o *driverconfig.ConnectOptions) { o.Host = "user:secret@server" },
		func(o *driverconfig.ConnectOptions) { o.Host = "host:27017" },
		func(o *driverconfig.ConnectOptions) { o.Host = "bad/server" },
		func(o *driverconfig.ConnectOptions) { o.Host = "host,other" },
		func(o *driverconfig.ConnectOptions) { o.Port = 0 },
		func(o *driverconfig.ConnectOptions) { o.MongoSeeds = "user:secret@server:27017" },
		func(o *driverconfig.ConnectOptions) { o.MongoSeeds = "db2:27018,db3" },
		func(o *driverconfig.ConnectOptions) { o.MongoSeeds = "db2:27017," },
		func(o *driverconfig.ConnectOptions) { o.MongoSeeds = "db2:65536" },
		func(o *driverconfig.ConnectOptions) { o.MongoSeeds = "db2:0" },
		func(o *driverconfig.ConnectOptions) { o.MongoSeeds = ":27017" },
		func(o *driverconfig.ConnectOptions) { o.MongoAuthSource = "bad/auth" },
		func(o *driverconfig.ConnectOptions) { o.MongoReplicaSet = "rs0?tls=false" },
		func(o *driverconfig.ConnectOptions) { o.Database = "local" },
		func(o *driverconfig.ConnectOptions) { o.Username = "user" },
		func(o *driverconfig.ConnectOptions) { o.Password = "secret" },
	} {
		opts := driverconfig.ConnectOptions{Host: "mongo1", Port: 27017}
		alter(&opts)
		err := ValidateOptions(opts)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
	for _, name := range []string{"", "admin", "Local", "CONFIG", "a.b", "a b", "a/b", "a\\b", "a$b", "a:b", "a\x00b", strings.Repeat("库", 22)} {
		require.Error(t, ValidateDatabase(name), "name %q", name)
	}
	require.NoError(t, ValidateDatabase(strings.Repeat("库", 21)))
}

func TestMongoOpenPingsAndListsOnlyApplicationDatabases(t *testing.T) {
	var commands []string
	cfg := options.Client().SetMonitor(&event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		commands = append(commands, e.CommandName)
		if e.CommandName == "listDatabases" {
			require.True(t, e.Command.Lookup("nameOnly").Boolean())
			require.True(t, e.Command.Lookup("authorizedDatabases").Boolean())
		}
	}})
	cfg.Deployment = drivertest.NewMockDeployment(
		bson.D{{Key: "ok", Value: 1}},
		bson.D{{Key: "ok", Value: 1}, {Key: "databases", Value: bson.A{
			bson.M{"name": "beta"}, bson.M{"name": "admin"}, bson.M{"name": "config"},
			bson.M{"name": "local"}, bson.M{"name": "Alpha"},
		}}},
		bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 13}, {Key: "errmsg", Value: "secret"}},
	)
	client, err := openClient(t.Context(), cfg)
	require.NoError(t, err)
	defer Close(client)
	names, err := ListDatabases(t.Context(), client)
	require.NoError(t, err)
	require.Equal(t, []string{"Alpha", "beta"}, names)
	require.Equal(t, []string{"ping", "listDatabases"}, commands)
	_, err = ListDatabases(t.Context(), client)
	require.ErrorContains(t, err, "列库权限")
	require.NotContains(t, err.Error(), "secret")
}

func TestMongoOpenFailsClosedAndRedactsDriverAuthErrors(t *testing.T) {
	cfg := options.Client()
	cfg.Deployment = drivertest.NewMockDeployment(bson.D{
		{Key: "ok", Value: 0}, {Key: "code", Value: 18}, {Key: "errmsg", Value: "mongodb://user:secret@host"},
	})
	client, err := openClient(t.Context(), cfg)
	require.Nil(t, client)
	require.ErrorContains(t, err, "认证失败")
	require.NotContains(t, err.Error(), "secret")
	require.NotContains(t, err.Error(), "mongodb://")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := New()
	require.ErrorIs(t, d.Connect(ctx, driverconfig.ConnectOptions{Host: "localhost", Port: 27017}), context.Canceled)
	require.Error(t, d.Ping(t.Context()))
	require.NoError(t, d.Close())
}
