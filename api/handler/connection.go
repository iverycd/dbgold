package handler

import (
	"context"
	"database/sql"
	"dbgold/datamigrate/source"
	"dbgold/driver"
	"dbgold/driver/mongodb"
	"dbgold/driver/xugu"
	"dbgold/internal/pgschema"
	"dbgold/middleware"
	"dbgold/store"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	_ "gitee.com/chunanyong/dm"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	goora "github.com/sijms/go-ora/v2"
)

type connectionRequest struct {
	Name            string `json:"name" binding:"required"`
	DBType          string `json:"db_type" binding:"required,oneof=mysql postgres oracle sqlserver gaussdb dameng seabox highgo vastbase gbase gbase8a kingbase oscar xugu mongodb"`
	Host            string `json:"host" binding:"required"`
	Port            int    `json:"port" binding:"omitempty,min=1,max=65535"`
	Database        string `json:"database"`
	Username        string `json:"username" binding:"required_unless=DBType mongodb"`
	Password        string `json:"password" binding:"required_unless=DBType mongodb"`
	MongoSeeds      string `json:"mongo_seeds"`
	MongoAuthSource string `json:"mongo_auth_source"`
	MongoReplicaSet string `json:"mongo_replica_set"`
	MongoTLS        bool   `json:"mongo_tls"`
	Env             string `json:"env"`
}

type updateConnectionRequest struct {
	Name            string `json:"name" binding:"required"`
	DBType          string `json:"db_type" binding:"required,oneof=mysql postgres oracle sqlserver gaussdb dameng seabox highgo vastbase gbase gbase8a kingbase oscar xugu mongodb"`
	Host            string `json:"host" binding:"required"`
	Port            int    `json:"port" binding:"omitempty,min=1,max=65535"`
	Database        string `json:"database"`
	Username        string `json:"username" binding:"required_unless=DBType mongodb"`
	Password        string `json:"password"`
	MongoSeeds      string `json:"mongo_seeds"`
	MongoAuthSource string `json:"mongo_auth_source"`
	MongoReplicaSet string `json:"mongo_replica_set"`
	MongoTLS        bool   `json:"mongo_tls"`
	Env             string `json:"env"`
}

// connectionWithOwner 在连接基础上附带所属用户名，仅 admin 视角返回。
type connectionWithOwner struct {
	store.Connection
	OwnerUsername string `json:"owner_username"`
}

func (body updateConnectionRequest) connection() *store.Connection {
	conn := &store.Connection{
		Name: body.Name, DBType: body.DBType, Host: body.Host, Port: body.Port,
		Database: body.Database, Username: body.Username, Password: body.Password, Env: body.Env,
	}
	if body.DBType == "gbase8a" && conn.Port == 0 {
		conn.Port = 5258
	}
	if body.DBType == "mongodb" {
		if conn.Port == 0 {
			conn.Port = 27017
		}
		conn.MongoSeeds = strings.TrimSpace(body.MongoSeeds)
		conn.MongoReplicaSet = strings.TrimSpace(body.MongoReplicaSet)
		conn.MongoAuthSource = strings.TrimSpace(body.MongoAuthSource)
		conn.MongoTLS = body.MongoTLS
	}
	return conn
}

func connectionOptions(conn *store.Connection) driver.ConnectOptions {
	opts := driver.ConnectOptions{Username: conn.Username, Password: conn.Password}
	if conn.DBType == "mongodb" {
		opts.Host, opts.Port, opts.Database = conn.Host, conn.Port, conn.Database
		opts.MongoSeeds, opts.MongoReplicaSet = conn.MongoSeeds, conn.MongoReplicaSet
		opts.MongoAuthSource, opts.MongoTLS = conn.MongoAuthSource, conn.MongoTLS
	} else {
		opts.DSN = buildDSN(conn)
	}
	return opts
}

func validateConnection(conn *store.Connection) error {
	if conn.DBType == "mongodb" {
		return mongodb.ValidateOptions(connectionOptions(conn))
	}
	if conn.Port == 0 {
		return errors.New("请填写端口号")
	}
	return validateXuguConnection(conn)
}

func mysqlDSN(c *store.Connection, database string, parseTime bool) string {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = c.Username, c.Password, database
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	cfg.ParseTime = parseTime
	cfg.InterpolateParams = c.DBType == "gbase8a"
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	return cfg.FormatDSN()
}

func buildDSN(c *store.Connection) string {
	switch c.DBType {
	case "gbase8a", "mysql":
		return mysqlDSN(c, c.Database, c.DBType == "mysql")
	case "postgres", "gaussdb", "seabox", "highgo", "vastbase", "gbase", "kingbase":
		return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
			pgDSNValue(c.Host), c.Port, pgDSNValue(c.Username), pgDSNValue(c.Password), pgDSNValue(c.Database))
	case "oracle":
		return goora.BuildUrl(c.Host, c.Port, c.Database, c.Username, c.Password, nil)
	case "sqlserver":
		portOption := fmt.Sprintf(";port=%d", c.Port)
		if _, instance, ok := strings.Cut(c.Host, `\`); ok && instance != "" {
			// An explicit port overrides the instance in go-mssqldb. Omit it
			// so SQL Server Browser resolves the named instance instead.
			portOption = ""
		}
		// ODBC braced values preserve semicolons, braces and whitespace without
		// letting a database name or password add connection-string options.
		return fmt.Sprintf("odbc:server=%s%s;database=%s;user id=%s;password=%s;trustservercertificate=true;encrypt=DISABLE",
			odbcDSNValue(c.Host), portOption, odbcDSNValue(c.Database), odbcDSNValue(c.Username), odbcDSNValue(c.Password))
	case "dameng":
		return fmt.Sprintf("dm://%s:%s@%s:%d",
			c.Username, c.Password, c.Host, c.Port)
	case "xugu":
		dsn, _ := xugu.BuildDSN(c.Host, c.Port, c.Database, c.Username, c.Password)
		return dsn
	case "oscar":
		// Credentials travel in the private bridge frame, never in the URL or argv.
		// Oscar's JDBC parser does not URL-decode DBNAME. Preserve Unicode and
		// spaces; the database editor rejects JDBC delimiters before testing.
		return fmt.Sprintf("jdbc:oscar://%s/%s", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), c.Database)
	}
	return ""
}

func pgDSNValue(value string) string {
	if value != "" && !strings.ContainsAny(value, "\\'") && strings.IndexFunc(value, unicode.IsSpace) < 0 {
		return value
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

func odbcDSNValue(value string) string {
	return "{" + strings.ReplaceAll(value, "}", "}}") + "}"
}

// pgCompatibleDriverName 返回各 PostgreSQL 兼容库使用的 database/sql 驱动名。
func pgCompatibleDriverName(dbType string) string {
	switch dbType {
	case "gaussdb":
		return "opengauss"
	case "highgo":
		return "highgo"
	default:
		return "postgres"
	}
}

// getOwnedConnection 取连接并做归属校验：普通用户只能访问自己的连接，admin 可访问任意。
// 非归属或不存在统一返回 404（不暴露存在性）。校验失败时已写入响应，调用方应直接 return。
func getOwnedConnection(c *gin.Context, id uint) (*store.Connection, bool) {
	conn, err := store.GetConnection(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "connection not found"})
		return nil, false
	}
	if !middleware.IsAdmin(c) && conn.OwnerID != middleware.GetCurrentUserID(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "connection not found"})
		return nil, false
	}
	return conn, true
}

func GetConnections(c *gin.Context) {
	isAdmin := middleware.IsAdmin(c)
	list, err := store.ListConnections(middleware.GetCurrentUserID(c), isAdmin)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// admin 视角附带「所属用户」用户名，便于前端展示归属
	if isAdmin {
		users, err := store.ListUsers()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		nameByID := make(map[uint]string, len(users))
		for _, u := range users {
			nameByID[u.ID] = u.Username
		}
		resp := make([]connectionWithOwner, len(list))
		for i := range list {
			resp[i] = connectionWithOwner{Connection: list[i], OwnerUsername: nameByID[list[i].OwnerID]}
		}
		c.JSON(http.StatusOK, resp)
		return
	}
	c.JSON(http.StatusOK, list)
}

func CreateConnection(c *gin.Context) {
	var body connectionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	conn := updateConnectionRequest(body).connection()
	conn.OwnerID = middleware.GetCurrentUserID(c)
	if err := validateConnection(conn); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := store.CreateConnection(conn); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, conn)
}

func UpdateConnection(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	existing, ok := getOwnedConnection(c, uint(id))
	if !ok {
		return
	}
	var body updateConnectionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	conn := body.connection()
	// A blank password preserves the existing login. Clearing both MongoDB
	// fields explicitly switches the connection back to anonymous access.
	anonymous := conn.DBType == "mongodb" && conn.Username == "" && conn.Password == ""
	if conn.Password == "" && !anonymous {
		if (conn.DBType == "mongodb") != (existing.DBType == "mongodb") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "切换 MongoDB 与关系型数据库时请重新输入密码"})
			return
		}
		conn.Password = existing.Password
	}
	if err := validateConnection(conn); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	updates := map[string]any{
		"name": body.Name, "db_type": body.DBType,
		"host": conn.Host, "port": conn.Port,
		"database": body.Database, "username": body.Username,
		"mongo_seeds": conn.MongoSeeds, "mongo_replica_set": conn.MongoReplicaSet,
		"mongo_auth_source": conn.MongoAuthSource, "mongo_tls": conn.MongoTLS,
		"env": body.Env,
	}
	if body.Password != "" || anonymous {
		updates["password"] = body.Password
	}
	// Serialize the final save with CDC's post-preflight snapshot check.
	incrementalStartMu.Lock()
	err = store.UpdateConnection(uint(id), updates)
	incrementalStartMu.Unlock()
	if err != nil {
		if errors.Is(err, store.ErrConnectionInUse) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "updated"})
}

func DeleteConnection(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if _, ok := getOwnedConnection(c, uint(id)); !ok {
		return
	}
	incrementalStartMu.Lock()
	err = store.DeleteConnection(uint(id))
	incrementalStartMu.Unlock()
	if err != nil {
		if errors.Is(err, store.ErrConnectionInUse) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "deleted"})
}

func TestConnection(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	conn, ok := getOwnedConnection(c, uint(id))
	if !ok {
		return
	}
	if err := testDatabaseConnection(c.Request.Context(), conn); err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "connection successful"})
}

func ListConnectionDatabases(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	conn, ok := getOwnedConnection(c, uint(id))
	if !ok {
		return
	}
	if conn.DBType == "mongodb" || conn.DBType == "gbase8a" {
		sendConnectionCatalogs(c, conn, queryConnectionCatalogs)
		return
	}
	if conn.DBType == "oracle" {
		// Source migration units are schemas, not the Oracle service name.
		// Listing them must not initialize a migration reader or inspect every table.
		listOracleSchemas(c, conn)
		return
	}
	if conn.DBType == "dameng" {
		listDaMengSourceSchemas(c, conn)
		return
	}
	if conn.DBType == "oscar" {
		listOscarSchemas(c, conn)
		return
	}
	var reader source.Reader
	switch conn.DBType {
	case "mysql":
		reader, err = source.NewMySQL(buildDSN(conn), conn.Database, source.ConnPoolConfig{})
	case "sqlserver":
		reader, err = source.NewSQLServer(buildDSN(conn), conn.Database, source.ConnPoolConfig{})
	case "postgres", "highgo", "vastbase", "gbase", "seabox", "kingbase":
		// PG 兼容库作为源库时，可迁移的「数据库」即库内的 schema 列表
		reader, err = source.NewPostgresProduct(conn.DBType, pgCompatibleDriverName(conn.DBType), buildDSN(conn), "*", source.ConnPoolConfig{})
	case "gaussdb":
		reader, err = source.NewPostgresProduct(conn.DBType, "opengauss", buildDSN(conn), "*", source.ConnPoolConfig{})
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("不支持列出 %s 类型的数据库", conn.DBType)})
		return
	}
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer reader.Close()
	dbs, err := reader.ListDatabases(c.Request.Context())
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, dbs)
}

func ListConnectionSchemas(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	conn, ok := getOwnedConnection(c, uint(id))
	if !ok {
		return
	}

	if conn.DBType == "gbase8a" {
		sendConnectionCatalogs(c, conn, queryConnectionCatalogs)
		return
	}
	if conn.DBType == "sqlserver" {
		listSQLServerSchemas(c, conn)
		return
	}
	if conn.DBType == "oracle" {
		listOracleSchemas(c, conn)
		return
	}
	if conn.DBType == "xugu" {
		listXuguSchemas(c, conn)
		return
	}
	// 达梦的 schema 即数据库用户,单独走 ALL_USERS 查询
	if conn.DBType == "dameng" {
		listDaMengSchemas(c, conn)
		return
	}

	// MySQL 的 schema 即 database,走 information_schema.schemata 查询
	if conn.DBType == "mysql" {
		listMySQLSchemas(c, conn)
		return
	}

	if conn.DBType == "oscar" {
		listOscarSchemas(c, conn)
		return
	}

	if conn.DBType != "postgres" && conn.DBType != "gaussdb" && conn.DBType != "seabox" && conn.DBType != "highgo" && conn.DBType != "vastbase" && conn.DBType != "gbase" && conn.DBType != "kingbase" {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("不支持列出 %s 类型的 schema", conn.DBType)})
		return
	}

	driverName := pgCompatibleDriverName(conn.DBType)
	db, err := sql.Open(driverName, buildDSN(conn))
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()

	rows, err := db.QueryContext(c.Request.Context(),
		`SELECT nspname FROM pg_namespace WHERE nspname NOT IN (
		   'information_schema','pg_catalog','pg_toast',
		   'cstore','dbe_perf','snapshot','blockchain','db4ai','prvt_ilm','sys',
		   'dbe_ilm_admin','sqladvisor','dbe_pldebugger','dbe_pldeveloper','dbe_sql_util',
		   'pkg_util','dbe_scheduler','pkg_service','dbe_raw','dbe_utility','dbe_output',
		   'dbe_xml','dbe_xmldom','dbe_xmlparser','dbe_describe','dbe_stats','dbe_profiler',
		   'dbe_heat_map','dbe_ilm','dbe_compression','dbe_xmlgen','resource_manager',
		   'dbe_file','dbe_random','dbe_application_info','dbe_sql','dbe_lob','dbe_task',
		   'dbe_match','dbe_session',
		   'pg_aoseg','pg_bitmapindex','sc_toolkit','stat_perf',
		   '_seaboxts_catalog','_seaboxts_internal','seaboxts_information','sdaudit',
		   'pg_temp_1','pg_toast_temp_1',
		   'dbms_pipe','dbms_alert','plvdate','plvstr','plvchr','dbms_output',
		   'plvsubst','dbms_utility','plvlex','utl_file','dbms_assert','dbms_random',
		   'oracle','plunit','wmsys','mysql'
		 )`)
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	var schemas []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			continue
		}
		if pgschema.IsHidden(s) {
			continue
		}
		schemas = append(schemas, s)
	}
	c.JSON(http.StatusOK, schemas)
}

func validateXuguConnection(conn *store.Connection) error {
	if conn.DBType != "xugu" {
		return nil
	}
	_, err := xugu.BuildDSN(conn.Host, conn.Port, conn.Database, conn.Username, conn.Password)
	return err
}

func listXuguSchemas(c *gin.Context, conn *store.Connection) {
	dsn, err := xugu.BuildDSN(conn.Host, conn.Port, conn.Database, conn.Username, conn.Password)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	db, err := sql.Open("xugu", dsn)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()
	schemas, err := readConnectionCatalogs(c.Request.Context(), db, "SELECT schema_name FROM all_schemas WHERE db_id=CURRENT_DB_ID AND (is_sys=FALSE OR schema_name=CURRENT_SCHEMA()) ORDER BY schema_name")
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, schemas)
}

func listOscarSchemas(c *gin.Context, conn *store.Connection) {
	d, err := driver.NewDriver("oscar")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer d.Close()
	ctx := c.Request.Context()
	if err := d.Connect(ctx, driver.ConnectOptions{
		DSN: buildDSN(conn), Username: conn.Username, Password: conn.Password,
	}); err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	lister, ok := d.(interface {
		ListSchemas(context.Context) ([]string, error)
	})
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Oscar 驱动不支持列出 schema"})
		return
	}
	schemas, err := lister.ListSchemas(ctx)
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, schemas)
}

// listDaMengSchemas 列出达梦可作为目标的 schema(即数据库用户),
// 过滤掉达梦内置系统用户。
func listDaMengSchemas(c *gin.Context, conn *store.Connection) {
	db, err := sql.Open("dm", buildDSN(conn))
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()

	rows, err := db.QueryContext(c.Request.Context(),
		`SELECT USERNAME FROM ALL_USERS
		 WHERE USERNAME NOT IN (
		   'SYS','SYSDBA','SYSAUDITOR','SYSSSO','SYSDBO',
		   'CTISYS','SYSUSERS'
		 )
		 ORDER BY USERNAME`)
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	var schemas []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			continue
		}
		schemas = append(schemas, s)
	}
	c.JSON(http.StatusOK, schemas)
}

// listMySQLSchemas 列出 MySQL 可作为目标的 schema(即 database),
// 过滤掉 MySQL 内置系统库。
func listMySQLSchemas(c *gin.Context, conn *store.Connection) {
	db, err := sql.Open("mysql", buildDSN(conn))
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()

	rows, err := db.QueryContext(c.Request.Context(),
		`SELECT SCHEMA_NAME FROM information_schema.SCHEMATA
		 WHERE SCHEMA_NAME NOT IN (
		   'information_schema','mysql','performance_schema','sys'
		 )
		 ORDER BY SCHEMA_NAME`)
	if err != nil {
		c.Error(err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	var schemas []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			continue
		}
		schemas = append(schemas, s)
	}
	c.JSON(http.StatusOK, schemas)
}

// SQL Server database is fixed by the connection; schemas live inside it.
func listSQLServerSchemas(c *gin.Context, conn *store.Connection) {
	db, err := sql.Open("sqlserver", buildDSN(conn))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()
	rows, err := db.QueryContext(c.Request.Context(), `SELECT name FROM sys.schemas WHERE name NOT IN ('sys','INFORMATION_SCHEMA') AND schema_id < 16384 ORDER BY CASE WHEN name='dbo' THEN 0 ELSE 1 END,name`)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	schemas := []string{}
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		schemas = append(schemas, s)
	}
	if err = rows.Err(); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, schemas)
}
