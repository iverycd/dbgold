package source

import "context"

// ColumnInfo 表示一列的元数据，用于 DDL 生成
// IdentityInfo preserves SQL Server identity state independently of target names.
type IdentityInfo struct {
	Seed      int64
	Increment int64
	Last      *int64
}

type ColumnInfo struct {
	// RepairTargetType is a reviewed target-only declaration for runtime binding.
	RepairTargetType string `json:"-"`
	// Exact next MySQL AUTO_INCREMENT value for the target IDENTITY seed.
	XuguIdentityNext string `json:",omitempty"`
	// PG generators may advance by a positive step greater than one.
	XuguIdentityIncrement int64 `json:",omitempty"`
	// Marks numeric precision derived from values, for FK endpoint reconciliation.
	PGXuguInferredNumeric bool `json:"-"`
	PGXuguEmptyNumeric    bool `json:"-"`
	// A single-column key makes an AUTO_INCREMENT duplicate probe unnecessary.
	XuguIdentityUnique bool `json:"-"`
	// Xugu creates a single-column AUTO_INCREMENT primary key with the column.
	XuguIdentityPrimaryKey bool `json:",omitempty"`
	// Original PG name of the key emitted together with the target identity.
	XuguIdentityKeyName string `json:",omitempty"`
	// Target-specific annotation; the original Oracle type/default remain intact.
	OracleMySQLAutoType string `json:",omitempty"`
	// PGMySQLLongText is a private migration-plan override. Readers leave it false;
	// the original VARCHAR length remains authoritative for conversion and CHECK.
	PGMySQLLongText bool `json:"-"`
	// PGMySQLDomainCast requests a trusted base-type projection for an
	// Oracle-compatibility domain verified in the Kingbase catalog.
	PGMySQLDomainCast string `json:"-"`
	// PGMySQLNumericType records the inferred, explicit or existing target type.
	PGMySQLNumericType string `json:",omitempty"`
	// SQL Server planning may resolve an unconstrained decimal from source data
	// and arrange a generator/default after the initial table has been loaded.
	SQLServerPrecision         int64  `json:",omitempty"`
	SQLServerScale             int64  `json:",omitempty"`
	SQLServerIdentitySeed      string `json:",omitempty"`
	SQLServerIdentityIncrement string `json:",omitempty"`
	SQLServerDeferredDefault   bool   `json:",omitempty"`
	IdentityInfo               *IdentityInfo
	Name                       string
	DataType                   string // 原始数据库类型（如 "varchar"、"int"）
	Length                     int64
	DataLength                 int64  // Original byte capacity, independent of character length.
	CharUsed                   string // Oracle character length semantics: B or C.
	Precision                  int64
	Scale                      int64
	IsNullable                 bool
	Default                    *string
	DefaultOnNull              bool   `json:",omitempty"`
	Extra                      string // 如 "auto_increment"
	Ordinal                    int
	TypeKind                   string
	TypeSchema                 string
	FormattedType              string
	DateTimePrecision          int64
	// SpatialSRID preserves MySQL's optional column SRID restriction. A nil
	// value means unrestricted; an explicit zero is a distinct constraint.
	SpatialSRID *uint32 `json:"SpatialSRID,omitempty"`
	Identity    string
	Generated   string
	Comment     string

	// DamengFloatStorage is refreshed from actual DM descriptors; persisted
	// recovery plans must re-read it before choosing the target floating type.
	DamengFloatStorage string `json:"-"`
}

// TableDDLInfo 包含建表所需的完整元数据
type TableDDLInfo struct {
	TableName string
	Columns   []ColumnInfo
	Comment   string
	Partition *PartitionSpec `json:"partition,omitempty"`
}

// SequenceInfo 表示一个自增序列（来自 AUTO_INCREMENT 列）
type SequenceInfo struct {
	SQLServerCalibrationOnly bool                      `json:",omitempty"`
	OracleMySQL              *OracleMySQLAutoIncrement `json:",omitempty"`
	OracleGauss              *OracleGaussSequence      `json:",omitempty"`
	Native                   *NativeSequenceInfo       `json:"Native,omitempty"`
	Unsupported              string                    // Metadata that cannot be represented by the selected target.
	FailureStage             string                    `json:"FailureStage,omitempty"` // Optional provenance for object-level failures.
	IdentityInfo             *IdentityInfo
	TableName                string
	ColumnName               string
	StartValue               int64
	// StartValueText preserves MySQL unsigned AUTO_INCREMENT values beyond int64.
	// Existing targets continue using StartValue; Oracle uses the exact text.
	StartValueText string
}

// OracleGaussSequence distinguishes a missing Oracle sequence position from
// a real LAST_NUMBER of 1. Distributed describes the target deployment.
type OracleGaussSequence struct {
	Name        string
	ReadError   string `json:",omitempty"`
	Distributed bool   `json:",omitempty"`
	ChangeOwner bool   `json:",omitempty"`
}

// NativeSequenceInfo retains a named Oracle sequence and its table-scoped uses.
// Decimal text preserves sequence values before target-specific range checks.
type NativeSequenceInfo struct {
	SeedValue                                        string `json:"seed_value,omitempty"`
	OracleCross                                      bool   `json:"oracle_cross,omitempty"`
	OracleObjectID                                   int64  `json:"oracle_object_id,omitempty"`
	Name, IncrementBy, MinValue, MaxValue, CacheSize string
	Schema                                           string `json:",omitempty"`
	SourceName                                       string `json:",omitempty"`
	Cycle, Ordered                                   bool
	Bindings                                         []SequenceBinding
}

type SequenceBinding struct {
	// TriggerBody is the untouched source definition for diagnostics only.
	// It must never be executed as target SQL.
	TriggerBody string `json:",omitempty"`
	// SourceColumnName is retained by the migrator when a target column is
	// renamed, so a shared sequence can be regenerated for any bound table.
	SourceColumnName                         string `json:",omitempty"`
	Schema                                   string `json:",omitempty"`
	Identity                                 string `json:",omitempty"`
	Default                                  string `json:",omitempty"`
	TableName, ColumnName, Kind, TriggerName string
	OnlyWhenNull                             bool
}

// IndexInfo 表示一个索引或唯一约束
type IndexInfo struct {
	GaussDB *GaussDBIndexPlan `json:"gaussdb,omitempty"`
	PG      *PGIndexMetadata  `json:"pg,omitempty"`
	// PGMySQLNullFilteredUnique marks a partial unique index that is
	// enforced equivalently by a full unique index with standard NULL handling.
	PGMySQLNullFilteredUnique bool `json:"-"`
	// The source predicate was checked against the original first key before
	// mapping identifiers. Keep this with the target index in repair plans.
	PGXuguNullFilteredUnique bool `json:",omitempty"`
	// Locality is LOCAL or GLOBAL when the source catalog establishes it.
	// Derived indexes belong to an already represented logical parent index.
	Locality    string `json:"locality,omitempty"`
	Derived     bool   `json:"derived,omitempty"`
	ParentIndex string `json:"parent_index,omitempty"`
	Descending  []bool // Optional direction per key column; omitted means ascending.
	// SQL Server covering columns are payload, never part of a UNIQUE key.
	SQLServerIncludedColumns []string `json:",omitempty"`
	TableName                string
	IndexName                string
	Columns                  []string
	// PrefixLengths is positional with Columns; omitted or zero means full length.
	// Only ordinary, non-unique indexes may receive an automatically shortened key.
	PrefixLengths []int `json:"prefix_lengths,omitempty"`
	// MySQLPrefixLengths records source BTREE key parts (including UNIQUE).
	// MySQL targets replay them; other dialects index the complete columns.
	MySQLPrefixLengths []int `json:"mysql_prefix_lengths,omitempty"`
	// MySQLExpression retains an eligible raw functional key for PG planning.
	// It is source SQL and is never persisted as executable target metadata.
	MySQLExpression string `json:"-"`
	// TargetIndexName disambiguates table-scoped MySQL names in a PG schema.
	TargetIndexName string `json:"target_index_name,omitempty"`
	IsUnique        bool
	IsPrimary       bool
	Attnums         []int
	Method          string
	// PG spatial plans resolve the GiST operator class against its actual schema.
	PGSpatialSchema  string `json:"PGSpatialSchema,omitempty"`
	PGSpatialOpClass string `json:"PGSpatialOpClass,omitempty"`
	// PGUniqueConstraint adds a table-level UNIQUE constraint on the mapped Columns.
	PGUniqueConstraint bool `json:"pg_unique_constraint,omitempty"`
	// PGFulltext indexes the mapped Columns as one PostgreSQL GIN expression.
	PGFulltext  bool `json:"pg_fulltext,omitempty"`
	Definition  string
	Unsupported string
}

// MySQLTargetPrefix distinguishes replaying a source key from automatically
// shortening a target key. Only the former is allowed on a UNIQUE index.
func (idx IndexInfo) MySQLTargetPrefix(i int) int {
	if idx.IsPrimary {
		return 0
	}
	lengths := idx.MySQLPrefixLengths
	if len(lengths) == 0 && !idx.IsUnique {
		lengths = idx.PrefixLengths
	}
	if i < len(lengths) {
		return max(lengths[i], 0)
	}
	return 0
}

// FKInfo 表示一个外键约束
type FKInfo struct {
	PG             *PGConstraintMetadata `json:"pg,omitempty"`
	TableName      string
	ConstraintName string
	Columns        []string
	RefTable       string
	RefColumns     []string
	OnDelete       string
	OnUpdate       string
	RefSchema      string
	Unsupported    string
}

// ViewInfo 表示一个视图
type ViewInfo struct {
	Columns     []ColumnInfo
	ViewName    string
	Definition  string // 已转换为目标库语法的 SQL
	Unsupported string
}

// CommentInfo 表示一条表注释或列注释
type CommentInfo struct {
	TableName  string
	ColumnName string // 为空表示表注释,非空表示列注释
	Comment    string
}

// TableCommentReader 按源表原名读取表和列注释。空列表（含 nil）不查询任何表。
type TableCommentReader interface {
	GetCommentsForTables(ctx context.Context, tables []string) ([]CommentInfo, error)
}

// TableIndexReader 按源表原名批量读取非主键索引。空列表不查询任何表。
type TableIndexReader interface {
	GetIndexesForTables(ctx context.Context, tables []string) ([]IndexInfo, error)
}

// Reader 是源库抽象接口，新增源库只需实现此接口
type Reader interface {
	// DBType 返回数据库类型标识，如 "mysql"
	DBType() string
	// Close 关闭源库连接，释放资源
	Close() error
	// ListTables 返回过滤后的表名列表
	ListTables(ctx context.Context) ([]string, error)
	// GetTableDDLInfo 返回指定表的列定义
	GetTableDDLInfo(ctx context.Context, table string) (*TableDDLInfo, error)
	// GetPrimaryKey 返回主键列名列表，无主键返回空切片
	GetPrimaryKey(ctx context.Context, table string) ([]string, error)
	// GetPrimaryKeys 返回所有表的主键信息（IsPrimary=true），用于数据写入完毕后统一创建主键
	GetPrimaryKeys(ctx context.Context) ([]IndexInfo, error)
	// ReadPage 分页读取数据：pkCols 为主键列名列表，空则用 LIMIT/OFFSET。
	// colTypes 为每列的 DatabaseTypeName（大写），供目标侧 ValueConverter 落地中立值使用。
	ReadPage(ctx context.Context, table string, pkCols []string, offset, limit int64) (cols []string, colTypes []string, rows [][]interface{}, err error)
	// GetSequences 返回所有 AUTO_INCREMENT 列信息
	GetSequences(ctx context.Context) ([]SequenceInfo, error)
	// GetIndexes 返回所有索引信息（不含主键）
	GetIndexes(ctx context.Context) ([]IndexInfo, error)
	// GetForeignKeys 返回所有外键信息
	GetForeignKeys(ctx context.Context) ([]FKInfo, error)
	// GetViews 返回所有视图信息
	GetViews(ctx context.Context) ([]ViewInfo, error)
	// GetComments 返回所有表注释和列注释信息(原始大小写)
	GetComments(ctx context.Context) ([]CommentInfo, error)
	// GetTriggerCount 返回源库触发器总数，失败时返回 0 和 error
	GetTriggerCount(ctx context.Context) (int, error)
	// CountRows 返回指定表的行数
	CountRows(ctx context.Context, table string) (int64, error)
	// ListDatabases 返回该连接下所有可迁移的数据库/schema 名称列表（排除系统库）
	ListDatabases(ctx context.Context) ([]string, error)
}
