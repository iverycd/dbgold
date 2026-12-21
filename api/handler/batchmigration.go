// api/handler/batchmigration.go
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/middleware"
	"dbgold/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"
)

// dbTypeAlias 把 Excel 中常见的库类型写法归一化为系统内部类型名。
// 例如示例模板里目标库写的是 "gauss"，系统类型是 "gaussdb"。
var dbTypeAlias = map[string]string{
	"mysql":      "mysql",
	"mariadb":    "mysql",
	"postgres":   "postgres",
	"postgresql": "postgres",
	"pg":         "postgres",
	"oscar":      "oscar",
	"xugu":       "xugu",
	"虚谷":         "xugu",
	"shentong":   "oscar",
	"oracle":     "oracle",
	"sqlserver":  "sqlserver",
	"mssql":      "sqlserver",
	"gaussdb":    "gaussdb",
	"gauss":      "gaussdb",
	"opengauss":  "gaussdb",
	"dameng":     "dameng",
	"dm":         "dameng",
	"seabox":     "seabox",
	"highgo":     "highgo",
	"vastbase":   "vastbase",
	"gbase":      "gbase",
	"kingbase":   "kingbase",
	"kb":         "kingbase",
}

// normalizeDBType 去空格转小写后查别名表，查不到则原样返回（便于在 reason 中提示原值）。
func normalizeDBType(s string) string {
	k := strings.ToLower(strings.TrimSpace(s))
	if v, ok := dbTypeAlias[k]; ok {
		return v
	}
	return k
}

// batchRow 表示 Excel 中一行的解析与校验结果。出于安全，密码字段不参与 JSON 序列化。
type batchRow struct {
	RowNum int `json:"row_num"` // Excel 中的行号（含表头，从 2 起）

	SrcDBType   string `json:"src_db_type"`
	SrcHost     string `json:"src_host"`
	SrcPort     int    `json:"src_port"`
	SrcDatabase string `json:"src_database"`
	SrcUsername string `json:"src_username"`
	SrcPassword string `json:"-"`
	SrcSchema   string `json:"src_schema,omitempty"`

	DstDBType    string `json:"dst_db_type"`
	DstHost      string `json:"dst_host"`
	DstPort      int    `json:"dst_port"`
	DstDatabase  string `json:"dst_database"`
	DstUsername  string `json:"dst_username"`
	DstPassword  string `json:"-"`
	TargetSchema string `json:"target_schema"`

	Supported bool   `json:"supported"`
	Reason    string `json:"reason"` // 不支持/缺字段的原因
}

type batchValidateResult struct {
	Rows             []batchRow `json:"rows"`
	SupportedCount   int        `json:"supported_count"`
	UnsupportedCount int        `json:"unsupported_count"`
}

// 模板表头（列名），解析时按列名定位，容忍列顺序变化。
var batchHeaders = []string{
	"source_db_type", "source_host", "source_port", "source_database", "source_username", "source_password",
	"target_db_type", "target_host", "target_port", "target_database", "target_username", "target_password",
	"target_schema",
}

// parseBatchExcel 从上传的 Excel 内容解析所有数据行并完成校验。
func parseBatchExcel(f *excelize.File) ([]batchRow, error) {
	sheet := "db_config"
	found := false
	for _, s := range f.GetSheetList() {
		if s == sheet {
			found = true
			break
		}
	}
	if !found {
		list := f.GetSheetList()
		if len(list) == 0 {
			return nil, fmt.Errorf("Excel 中没有工作表")
		}
		sheet = list[0]
	}

	rows, err := f.GetRows(sheet)
	if err != nil {
		return nil, fmt.Errorf("读取工作表失败: %v", err)
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("Excel 没有数据行（至少需要表头 + 一行数据）")
	}

	// 按表头名定位列下标
	header := rows[0]
	colIdx := make(map[string]int)
	for i, h := range header {
		colIdx[strings.ToLower(strings.TrimSpace(h))] = i
	}
	for _, h := range batchHeaders {
		if _, ok := colIdx[h]; !ok {
			return nil, fmt.Errorf("缺少必需列: %s", h)
		}
	}

	cell := func(row []string, name string) string {
		i, ok := colIdx[name]
		if ok && i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}

	var result []batchRow
	for r := 1; r < len(rows); r++ {
		row := rows[r]
		// 整行空白则跳过
		if strings.TrimSpace(strings.Join(row, "")) == "" {
			continue
		}
		br := batchRow{
			RowNum:       r + 1,
			SrcDBType:    normalizeDBType(cell(row, "source_db_type")),
			SrcHost:      cell(row, "source_host"),
			SrcDatabase:  cell(row, "source_database"),
			SrcSchema:    cell(row, "source_schema"),
			SrcUsername:  cell(row, "source_username"),
			SrcPassword:  cell(row, "source_password"),
			DstDBType:    normalizeDBType(cell(row, "target_db_type")),
			DstHost:      cell(row, "target_host"),
			DstDatabase:  cell(row, "target_database"),
			DstUsername:  cell(row, "target_username"),
			DstPassword:  cell(row, "target_password"),
			TargetSchema: cell(row, "target_schema"),
		}
		if br.DstDBType == "xugu" {
			if i, ok := colIdx["target_password"]; ok && i < len(row) {
				br.DstPassword = row[i]
			}
		}
		validateBatchRow(&br, cell(row, "source_port"), cell(row, "target_port"))
		result = append(result, br)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("Excel 没有有效数据行")
	}
	return result, nil
}

// validateBatchRow 完成单行的端口解析、必填校验与迁移对支持性校验，写入 Supported/Reason。
func validateBatchRow(br *batchRow, srcPortStr, dstPortStr string) {
	if br.DstDBType == "sqlserver" && br.TargetSchema == "" {
		br.TargetSchema = "dbo"
	}
	var missing []string

	if br.SrcDBType == "" {
		missing = append(missing, "source_db_type")
	}
	if br.SrcHost == "" {
		missing = append(missing, "source_host")
	}
	if p, err := strconv.Atoi(srcPortStr); err == nil && p > 0 {
		br.SrcPort = p
	} else {
		missing = append(missing, "source_port")
	}
	if br.SrcDatabase == "" {
		missing = append(missing, "source_database")
	}
	if br.SrcUsername == "" {
		missing = append(missing, "source_username")
	}

	if br.DstDBType == "" {
		missing = append(missing, "target_db_type")
	}
	if br.DstHost == "" {
		missing = append(missing, "target_host")
	}
	if p, err := strconv.Atoi(dstPortStr); err == nil && p > 0 {
		br.DstPort = p
	} else {
		missing = append(missing, "target_port")
	}
	if br.DstDatabase == "" {
		missing = append(missing, "target_database")
	}
	if br.DstUsername == "" {
		missing = append(missing, "target_username")
	}
	if br.TargetSchema == "" && br.DstDBType != "oracle" {
		missing = append(missing, "target_schema")
	}

	if len(missing) > 0 {
		br.Supported = false
		br.Reason = "缺少必填字段: " + strings.Join(missing, ", ")
		return
	}

	if err := validateXuguConnection(&store.Connection{DBType: br.DstDBType, Host: br.DstHost, Port: br.DstPort, Database: br.DstDatabase, Username: br.DstUsername, Password: br.DstPassword}); err != nil {
		br.Supported, br.Reason = false, err.Error()
		return
	}
	if !isSQLMigrationPair(br.SrcDBType, br.DstDBType) {
		br.Supported = false
		br.Reason = fmt.Sprintf("不支持 %s → %s 的数据迁移", br.SrcDBType, br.DstDBType)
		return
	}
	br.Supported = true
}

// readUploadedExcel 从 multipart 表单字段 "file" 读取并打开 Excel。
func readUploadedExcel(c *gin.Context) (*excelize.File, string, error) {
	fh, err := c.FormFile("file")
	if err != nil {
		return nil, "", fmt.Errorf("请上传 Excel 文件")
	}
	src, err := fh.Open()
	if err != nil {
		return nil, "", fmt.Errorf("打开上传文件失败: %v", err)
	}
	defer src.Close()
	f, err := excelize.OpenReader(src)
	if err != nil {
		return nil, "", fmt.Errorf("解析 Excel 失败（请确认为 .xlsx 格式）: %v", err)
	}
	return f, fh.Filename, nil
}

// ValidateBatch 解析上传的 Excel 并返回每行的校验结果，不执行任何迁移。
func ValidateBatch(c *gin.Context) {
	f, _, err := readUploadedExcel(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer f.Close()

	rows, err := parseBatchExcel(f)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	res := batchValidateResult{Rows: rows}
	for _, r := range rows {
		if r.Supported {
			res.SupportedCount++
		} else {
			res.UnsupportedCount++
		}
	}
	c.JSON(http.StatusOK, res)
}

// batchOptions 是整批共用的迁移选项，对齐单任务前端默认值（MigrationView.vue）。
// 这些选项应用到批次内所有迁移对。
type batchOptions struct {
	RestrictTableDrop    bool
	restrictTableDropErr error
	CharLengthMultiplier *float64
	ScaleFixedChar       bool
	charLengthErr        error
	MySQLReadStrategy    string
	MySQLNativeOverwrite bool
	MySQLNativeLowerCase bool
	DamengWriteStrategy  string

	OverwriteExisting   bool
	ValidateData        bool
	MigrateTriggers     *bool
	MigrateRoutines     *bool
	PGFamilyOverwrite   *bool
	PGFamilyLowerCase   *bool
	PGFamilyChangeOwner *bool
	PGFamilyTriggers    *bool
	ExcludedObjects     map[int][]datamigrate.ObjectRef
	MigrateContent      string // both / schema_only / data_only
	PageSize            int
	MaxParallel         int
	IntraTableParallel  int
	LowerCaseNames      bool
	CharInLength        bool
	UseNvarchar2        bool
	Distributed         bool
	ChangeOwner         *bool
	OscarChangeOwner    *bool
	StripViewSchemas    string
}

func (o batchOptions) triggersFor(src, dst string) bool {
	return supportsTriggerMigration(src, dst) && resolveTriggerMigration(src, dst, o.MigrateContent, o.MigrateTriggers)
}

func (o batchOptions) changeOwnerFor(targetType string) bool {
	if targetType == "sqlserver" {
		return false
	} // 批量共用 owner 选项仅适用于支持的目标
	if targetType == "oscar" && o.OscarChangeOwner != nil {
		return *o.OscarChangeOwner
	}
	return resolveChangeOwner(targetType, o.ChangeOwner)
}

// parseBatchOptions 从 multipart 表单读取批次迁移选项；字段缺省时回落到单任务默认值。
func parseBatchOptions(c *gin.Context) batchOptions {
	optionalBool := func(key string) *bool {
		v := c.PostForm(key)
		if v == "" {
			return nil
		}
		b := v == "true" || v == "1"
		return &b
	}
	// 布尔字段：表单缺省（空串）时用默认值，否则按 "true" 解析
	boolOr := func(key string, def bool) bool {
		v := c.PostForm(key)
		if v == "" {
			return def
		}
		return v == "true" || v == "1"
	}
	intOr := func(key string, def int) int {
		if n, err := strconv.Atoi(c.PostForm(key)); err == nil && n > 0 {
			return n
		}
		return def
	}
	content := c.PostForm("migrate_content")
	if content == "" {
		content = "both"
	}
	pgLowerCase := optionalBool("pg_family_lower_case_names")
	if pgLowerCase == nil {
		pgLowerCase = optionalBool("lower_case_names")
	}
	// Defer form errors to forPair so only an eligible, included row can
	// reject these settings in a mixed workbook.
	var restrictTableDrop bool
	var restrictTableDropErr error
	if raw, present := c.GetPostForm("restrict_table_drop"); present {
		// A malformed safety option must not silently enable CASCADE.
		restrictTableDrop, restrictTableDropErr = strconv.ParseBool(raw)
	}
	var multiplier *float64
	var fixed bool
	var charLengthErr error
	if raw, present := c.GetPostForm("char_length_multiplier"); present {
		multiplier = new(float64)
		if err := json.Unmarshal([]byte(raw), multiplier); err != nil {
			charLengthErr = fmt.Errorf("字符长度放大倍数必须为数字")
		}
	}
	if raw, present := c.GetPostForm("scale_fixed_char"); present {
		var err error
		if fixed, err = strconv.ParseBool(raw); err != nil {
			charLengthErr = fmt.Errorf("scale_fixed_char 必须为布尔值")
		}
	}
	return batchOptions{
		RestrictTableDrop:    restrictTableDrop,
		restrictTableDropErr: restrictTableDropErr,
		CharLengthMultiplier: multiplier,
		ScaleFixedChar:       fixed,
		charLengthErr:        charLengthErr,
		MySQLReadStrategy:    c.PostForm("mysql_read_strategy"),
		MySQLNativeOverwrite: boolOr("mysql_native_overwrite_existing", false),
		MySQLNativeLowerCase: boolOr("mysql_native_lower_case_names", false),
		DamengWriteStrategy:  c.PostForm("dameng_write_strategy"),

		OverwriteExisting:   boolOr("overwrite_existing", false),
		ValidateData:        boolOr("validate_data", false),
		MigrateTriggers:     optionalBool("migrate_triggers"),
		MigrateRoutines:     optionalBool("migrate_routines"),
		PGFamilyOverwrite:   optionalBool("pg_family_overwrite_existing"),
		PGFamilyLowerCase:   pgLowerCase,
		PGFamilyChangeOwner: optionalBool("pg_family_change_owner"),
		PGFamilyTriggers:    optionalBool("pg_family_migrate_triggers"),
		MigrateContent:      content,
		PageSize:            intOr("page_size", 20000),
		MaxParallel:         intOr("max_parallel", 10),
		IntraTableParallel:  intOr("intra_table_parallel", 8),
		LowerCaseNames:      boolOr("lower_case_names", true),
		CharInLength:        boolOr("char_in_length", false),
		UseNvarchar2:        boolOr("use_nvarchar2", false),
		Distributed:         boolOr("distributed", false),
		ChangeOwner:         optionalBool("change_owner"),
		OscarChangeOwner:    optionalBool("oscar_change_owner"),
		StripViewSchemas:    c.PostForm("strip_view_schemas"),
	}
}

// PG rows have independent defaults in mixed batches. Explicit family options
// win over shared fields, so a DM overwrite choice cannot affect PG rows.
func (o batchOptions) forPGFamily(src, dst string) (batchOptions, error) {
	if !isPGFamilyPair(src, dst) {
		return o, nil
	}
	if o.PGFamilyOverwrite != nil {
		o.OverwriteExisting = *o.PGFamilyOverwrite
	}
	if o.PGFamilyTriggers != nil {
		o.MigrateTriggers = o.PGFamilyTriggers
	}
	if o.PGFamilyChangeOwner != nil {
		o.ChangeOwner = o.PGFamilyChangeOwner
	}
	o.LowerCaseNames = o.PGFamilyLowerCase != nil && *o.PGFamilyLowerCase
	req := startDataMigrationRequest{
		MigrateContent: o.MigrateContent, MigrateTriggers: o.MigrateTriggers, MigrateRoutines: o.MigrateRoutines,
		OverwriteExisting: o.OverwriteExisting, ChangeOwner: o.ChangeOwner, Distributed: o.Distributed,
	}
	if err := req.resolvePGFamilyOptions(src, dst, false); err != nil {
		return o, err
	}
	owner := migrationChangeOwner(src, dst, req.ChangeOwner)
	o.ChangeOwner, o.Distributed = &owner, req.Distributed
	o.IntraTableParallel = req.IntraTableParallel
	o.CharInLength, o.UseNvarchar2, o.StripViewSchemas = false, false, ""
	return o, nil
}

// The shared overwrite switch belongs to native DM jobs. In a mixed upload
// neither that switch nor the generic lower-case default may affect MySQL.
func (o batchOptions) forPair(src, dst string) (batchOptions, error) {
	if !datamigrate.SupportsRestrictTableDrop(src, dst, "all", o.MigrateContent) {
		o.RestrictTableDrop, o.restrictTableDropErr = false, nil
	} else if o.restrictTableDropErr != nil {
		return o, fmt.Errorf("restrict_table_drop 必须为布尔值")
	}
	if !supportsCharLengthScaling(src, dst, o.MigrateContent) {
		o.CharLengthMultiplier, o.ScaleFixedChar, o.charLengthErr = nil, false, nil
	} else if o.charLengthErr != nil {
		return o, o.charLengthErr
	} else if err := datamigrate.ValidateCharLengthOptions(effectiveCharLengthMultiplier(o.CharLengthMultiplier), o.ScaleFixedChar, o.CharInLength, o.UseNvarchar2); err != nil {
		return o, err
	}
	if !isMySQLNativePair(src, dst) {
		o.MySQLReadStrategy = ""
		return o.forPGFamily(src, dst)
	}
	req := startDataMigrationRequest{
		MigrateMode: "all", MigrateContent: o.MigrateContent, MigrateTriggers: o.MigrateTriggers,
		OverwriteExisting: o.MySQLNativeOverwrite, MySQLReadStrategy: o.MySQLReadStrategy,
		ValidateData: o.ValidateData,
	}
	if err := req.resolveMigrationOptions(src, dst, false); err != nil {
		return o, err
	}
	if err := req.resolveCopyStrategies(src, dst, req.MigrateContent); err != nil {
		return o, err
	}
	o.OverwriteExisting, o.LowerCaseNames = o.MySQLNativeOverwrite, o.MySQLNativeLowerCase
	o.MySQLReadStrategy, o.MigrateContent = req.MySQLReadStrategy, req.MigrateContent
	o.ChangeOwner, o.Distributed, o.CharInLength, o.UseNvarchar2, o.StripViewSchemas = nil, false, false, false, ""
	return o, nil
}

// StartBatch 重新解析上传的 Excel，过滤掉不支持行与被排除行号，创建批次并启动串行 worker 执行。
func StartBatch(c *gin.Context) {
	f, fileName, err := readUploadedExcel(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer f.Close()

	rows, err := parseBatchExcel(f)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 解析被用户排除的行号
	excluded := make(map[int]bool)
	if s := c.PostForm("exclude_rows"); s != "" {
		for _, part := range strings.Split(s, ",") {
			if n, e := strconv.Atoi(strings.TrimSpace(part)); e == nil {
				excluded[n] = true
			}
		}
	}

	var valid []batchRow
	for _, r := range rows {
		if r.Supported && !excluded[r.RowNum] {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可执行的迁移对（受支持且未被排除）"})
		return
	}

	var excludedObjects map[int][]datamigrate.ObjectRef
	if raw := c.PostForm("excluded_objects_by_row"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &excludedObjects); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "excluded_objects_by_row 必须是行号到对象排除列表的 JSON"})
			return
		}
	}
	opts := parseBatchOptions(c)
	if opts.DamengWriteStrategy != "" && opts.DamengWriteStrategy != "row" && opts.DamengWriteStrategy != "batch" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "dameng_write_strategy 只支持 row 或 batch"})
		return
	}
	if err := validateDataValidationMode(opts.MigrateContent, opts.ValidateData); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if opts.MigrateTriggers != nil && *opts.MigrateTriggers && opts.MigrateContent == "data_only" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅迁移数据时不能启用触发器迁移"})
		return
	}
	for _, row := range valid {
		if _, err := opts.forPair(row.SrcDBType, row.DstDBType); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Excel 第 %d 行: %v", row.RowNum, err)})
			return
		}
		if err := validatePGXuguContent(row.SrcDBType, row.DstDBType, opts.MigrateContent); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Excel 第 %d 行: %v", row.RowNum, err)})
			return
		}
		if err := validateXuguContentScan(row.DstDBType, opts.ValidateData); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Excel 第 %d 行: %v", row.RowNum, err)})
			return
		}
		if isDamengNativePair(row.SrcDBType, row.DstDBType) {
			nativeRequest := startDataMigrationRequest{MigrateMode: "all", MigrateContent: opts.MigrateContent, ExcludedObjects: excludedObjects[row.RowNum]}
			if err := normalizeDamengNativeRequest(&nativeRequest); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Excel 第 %d 行: %v", row.RowNum, err)})
				return
			}
		}
	}
	ownerID := middleware.GetCurrentUserID(c)
	batchID := uuid.New().String()
	batch := &store.BatchMigration{
		OwnerID:  ownerID,
		BatchID:  batchID,
		FileName: fileName,
		Total:    len(valid),
		Status:   "running",
	}
	if err := store.CreateBatchMigration(batch); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建批次记录失败"})
		return
	}

	opts.ExcludedObjects = excludedObjects
	go runBatch(batchID, ownerID, valid, opts)

	c.JSON(http.StatusOK, gin.H{"batch_id": batchID, "total": len(valid)})
}

// runBatch 串行执行一个批次内的所有迁移对，一个完成后再执行下一个。
func runBatch(batchID string, ownerID uint, rows []batchRow, opts batchOptions) {
	for _, r := range rows {
		rowOpts, _ := opts.forPair(r.SrcDBType, r.DstDBType) // validated before creating the batch
		if isPGXuguPair(r.SrcDBType, r.DstDBType) {
			rowOpts.IntraTableParallel, rowOpts.StripViewSchemas = 1, ""
		}
		if r.DstDBType == "xugu" {
			rowOpts.CharInLength, rowOpts.UseNvarchar2 = false, false
		}
		rowOpts.DamengWriteStrategy = resolveDamengWriteStrategy(opts.DamengWriteStrategy, r.SrcDBType, r.DstDBType, opts.MigrateContent)
		if isDamengNativePair(r.SrcDBType, r.DstDBType) {
			rowOpts.LowerCaseNames, rowOpts.CharInLength, rowOpts.UseNvarchar2, rowOpts.Distributed = false, false, false, false
			disabled := false
			rowOpts.ChangeOwner = &disabled
			rowOpts.StripViewSchemas = ""
			enabled := true
			rowOpts.MigrateTriggers = &enabled
		}
		if isOscarDamengPair(r.SrcDBType, r.DstDBType) {
			rowOpts.LowerCaseNames, rowOpts.CharInLength, rowOpts.UseNvarchar2 = false, true, false
			rowOpts.StripViewSchemas = ""
			rowOpts.IntraTableParallel = 1
		}
		// 批次被取消时，剩余子任务直接标记为 cancelled，不再执行
		if b, err := store.GetBatchMigration(batchID); err == nil && b.Status == "cancelled" {
			break
		}

		// 构造临时连接对象（ID=0，不入 Connection 表，与连接管理隔离）
		srcConn := &store.Connection{
			DBType: r.SrcDBType, Host: r.SrcHost, Port: r.SrcPort,
			Database: r.SrcDatabase, Username: r.SrcUsername, Password: r.SrcPassword,
		}
		dstConn := &store.Connection{
			DBType: r.DstDBType, Host: r.DstHost, Port: r.DstPort,
			Database: r.DstDatabase, Username: r.DstUsername, Password: r.DstPassword,
		}

		jobID := uuid.New().String()
		ctx, cancel := context.WithCancel(context.Background())
		job := datamigrate.Registry.Register(jobID, cancel)

		migrateTriggers := rowOpts.triggersFor(r.SrcDBType, r.DstDBType)
		migrateRoutines := resolveRoutineMigration(r.SrcDBType, r.DstDBType, rowOpts.MigrateContent, rowOpts.MigrateRoutines)
		changeOwner, distributed := resolveOwnerAndDistribution(r.SrcDBType, r.DstDBType, rowOpts.changeOwnerFor(r.DstDBType), rowOpts.Distributed)
		dbJob := &store.DataMigrationJob{
			CharLengthMultiplier: effectiveCharLengthMultiplier(rowOpts.CharLengthMultiplier),
			ScaleFixedChar:       rowOpts.ScaleFixedChar,
			MySQLNative:          isMySQLNativePair(r.SrcDBType, r.DstDBType),
			MySQLReadStrategy:    rowOpts.MySQLReadStrategy,
			DamengWriteStrategy:  rowOpts.DamengWriteStrategy,

			ValidateData:       rowOpts.ValidateData,
			MigrateTriggers:    migrateTriggers,
			MigrateRoutines:    migrateRoutines,
			OverwriteExisting:  rowOpts.OverwriteExisting,
			RestrictTableDrop:  rowOpts.RestrictTableDrop,
			ExcludedObjects:    encodeExcludedObjects(rowOpts.ExcludedObjects[r.RowNum]),
			OwnerID:            ownerID,
			JobID:              jobID,
			BatchID:            batchID,
			SrcDBType:          r.SrcDBType,
			DstDBType:          r.DstDBType,
			MigrateMode:        "all",
			MigrateContent:     rowOpts.MigrateContent,
			PageSize:           rowOpts.PageSize,
			MaxParallel:        rowOpts.MaxParallel,
			IntraTableParallel: rowOpts.IntraTableParallel,
			LowerCaseNames:     rowOpts.LowerCaseNames && r.DstDBType != "oracle",
			CharInLength:       (rowOpts.CharInLength || r.DstDBType == "oracle") && r.DstDBType != "sqlserver",
			UseNvarchar2:       rowOpts.UseNvarchar2 && r.DstDBType != "sqlserver",
			ChangeOwner:        changeOwner,
			DstSchema:          r.TargetSchema,
			Status:             "running",
			SrcConnName:        fmt.Sprintf("%s:%d/%s", r.SrcHost, r.SrcPort, r.SrcDatabase),
			SrcConnHost:        r.SrcHost,
			SrcConnPort:        r.SrcPort,
			SrcConnDatabase:    r.SrcDatabase,
			SrcConnUsername:    r.SrcUsername,
			DstConnName:        fmt.Sprintf("%s:%d/%s", r.DstHost, r.DstPort, r.DstDatabase),
			DstConnHost:        r.DstHost,
			DstConnPort:        r.DstPort,
			DstConnDatabase:    r.DstDatabase,
			DstConnUsername:    r.DstUsername,
		}
		if r.SrcDBType == "oscar" || isPGFamilyPair(r.SrcDBType, r.DstDBType) || isOraclePGSQLServerPair(r.SrcDBType, r.DstDBType) {
			migrationSourceLocation(dbJob, srcConn, r.SrcSchema)
		}
		if err := store.CreateDataMigrationJob(dbJob); err != nil {
			cancel()
			datamigrate.Registry.Remove(jobID)
			continue
		}

		sourceSchema := ""
		if source.IsPGFamily(r.SrcDBType) || r.SrcDBType == "oscar" || isOraclePGSQLServerPair(r.SrcDBType, r.DstDBType) {
			sourceSchema = r.SrcSchema
		}
		p := migrationParams{
			CharLengthMultiplier: dbJob.CharLengthMultiplier,
			ScaleFixedChar:       dbJob.ScaleFixedChar,
			MySQLReadStrategy:    rowOpts.MySQLReadStrategy,
			DamengWriteStrategy:  rowOpts.DamengWriteStrategy,

			OverwriteExisting:  rowOpts.OverwriteExisting,
			RestrictTableDrop:  dbJob.RestrictTableDrop,
			ValidateData:       rowOpts.ValidateData,
			MigrateTriggers:    migrateTriggers,
			MigrateRoutines:    migrateRoutines,
			ExcludedObjects:    rowOpts.ExcludedObjects[r.RowNum],
			SrcDatabase:        sourceSchema,
			MigrateMode:        "all",
			MigrateContent:     rowOpts.MigrateContent,
			TargetSchema:       r.TargetSchema,
			StripViewSchemas:   rowOpts.StripViewSchemas,
			PageSize:           rowOpts.PageSize,
			MaxParallel:        rowOpts.MaxParallel,
			IntraTableParallel: rowOpts.IntraTableParallel,
			LowerCaseNames:     rowOpts.LowerCaseNames && r.DstDBType != "oracle",
			CharInLength:       (rowOpts.CharInLength || r.DstDBType == "oracle") && r.DstDBType != "sqlserver",
			UseNvarchar2:       rowOpts.UseNvarchar2 && r.DstDBType != "sqlserver",
			Distributed:        distributed && r.DstDBType != "oracle" && r.DstDBType != "sqlserver",
			ChangeOwner:        changeOwner,
		}

		// 后台 drain 日志，避免 LogCh 满后阻塞迁移（无 SSE 订阅者时仍能推进）
		func() {
			defer func() {
				close(job.LogCh)
				datamigrate.Registry.Remove(jobID)
				cancel()
			}()
			runDataMigration(ctx, job, dbJob, srcConn, dstConn, p)
		}()
	}

	// 批次收尾：未被取消则标记 done
	if b, err := store.GetBatchMigration(batchID); err == nil {
		now := time.Now()
		if b.Status != "cancelled" {
			b.Status = "done"
		}
		b.FinishedAt = &now
		_ = store.UpdateBatchMigration(b)
	}
}

// CancelBatch 取消整个批次：标记批次为 cancelled，并取消当前运行中的子任务。
func CancelBatch(c *gin.Context) {
	batchID := c.Param("batchID")
	b, err := store.GetBatchMigration(batchID)
	if err != nil || b == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "批次不存在"})
		return
	}
	if !middleware.IsAdmin(c) && b.OwnerID != middleware.GetCurrentUserID(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "批次不存在"})
		return
	}
	if b.Status == "running" {
		b.Status = "cancelled"
		_ = store.UpdateBatchMigration(b)
	}
	// 取消当前正在运行的子任务（串行执行，至多一个）
	jobs, _ := store.ListJobsByBatch(batchID)
	for _, j := range jobs {
		if j.Status == "running" {
			if job := datamigrate.Registry.Get(j.JobID); job != nil {
				job.Cancel()
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"message": "已发送取消信号"})
}

// ListBatches 返回当前用户（admin 为全部）的批量迁移批次列表。
func ListBatches(c *gin.Context) {
	list, err := store.ListBatchMigrations(middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// ListBatchJobs 返回指定批次下的全部子任务（含连接快照）。
func ListBatchJobs(c *gin.Context) {
	batchID := c.Param("batchID")
	b, err := store.GetBatchMigration(batchID)
	if err != nil || b == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "批次不存在"})
		return
	}
	if !middleware.IsAdmin(c) && b.OwnerID != middleware.GetCurrentUserID(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "批次不存在"})
		return
	}
	jobs, err := store.ListJobsByBatch(batchID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, jobs)
}

// DownloadBatchTemplate 生成并返回一个空的批量迁移 Excel 模板（含表头与一行示例）。
func DownloadBatchTemplate(c *gin.Context) {
	f := excelize.NewFile()
	defer f.Close()

	const sheet = "db_config"
	f.SetSheetName(f.GetSheetName(0), sheet)

	// Keep source_schema optional when reading existing templates.
	for i, h := range append(slices.Clone(batchHeaders), "source_schema") {
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetCellValue(sheet, fmt.Sprintf("%s1", col), h)
	}
	// 一行示例值，提示填写格式
	example := []any{
		"mysql", "192.168.1.10", 3306, "src_db", "root", "password",
		"gaussdb", "192.168.1.20", 5432, "dst_db", "gaussuser", "password", "public",
	}
	for i, v := range example {
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetCellValue(sheet, fmt.Sprintf("%s2", col), v)
	}

	c.Header("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	c.Header("Content-Disposition", "attachment; filename=batch_migration_template.xlsx")
	if err := f.Write(c.Writer); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成模板失败"})
	}
}
