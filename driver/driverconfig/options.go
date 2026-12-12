package driverconfig

// ConnectOptions keeps credentials separate from protocol URLs. MongoDB uses
// the structured endpoint fields directly, without assembling a connection URI.
type ConnectOptions struct {
	DSN      string
	Username string
	Password string

	Host            string
	Port            int
	Database        string
	MongoSeeds      string
	MongoAuthSource string
	MongoReplicaSet string
	MongoTLS        bool
}
