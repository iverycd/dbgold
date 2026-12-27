# 兼容性评估切库与迁移验证记录

本次验证覆盖 145 个独立评估方向的配置往返和复评准备。三个以 GBase 8a 为目标的方向继续使用表迁移预检。下表按验收计划的编号区分配置检查、模拟接口和真实数据库读写。

## 验证环境

- Go 1.27.4、Node.js 26.14.0、Chrome 159。神通 JDBC 桥测试使用本地 JDK 25。浏览器连接隔离的模拟接口。
- 后端集成测试使用独立的 SQLite 文件和一次性 PostgreSQL 16.6、MySQL 8.4.13、MySQL 8.0.46、MongoDB 8.0.40 容器。未使用业务连接。
- `go test -count=1 ./...` 中 40 个有测试的包通过，`go vet ./...` 通过。需要专用连接的集成测试默认跳过，另行启用的项目见下表。
- 前端 `npm test` 通过 857 项，无跳过。`npm run build` 通过，Vite 提示 CJS 接口已弃用、部分产物超过 500 kB。

## 结果与证据

| 编号 | 验证方式 | 结果与边界 |
| --- | --- | --- |
| A01 | 注册表配置测试 | `TestAssessmentSupportsEveryRegisteredMigrationDirection` 核对旧请求与新请求、实际库与默认库、重新加载的两端连接。实际读写仅覆盖下列方向。 |
| A02–A03 | Chrome、前端自动化、PostgreSQL 实库 | 同一条连接可分别选库和同名 Schema。连续换库、搜索、输入后提交值正确。模拟乱序返回时保留最后选择。 |
| A04–A05 | 前端自动化、Chrome 模拟接口、后端校验 | 覆盖单项、多项、空列表、加载失败和重试。浏览器验证 PostgreSQL 互迁、SQL Server → MySQL、Oracle → 达梦、MySQL → MongoDB。神通、虚谷等方向未做实库切换。 |
| A06、B03 | 后端接口与临时 SQLite | `TestAssessmentSelectionChecksOriginalConnectionBeforeHandoff` 验证端点、账号、默认库变化会阻止带入和复评。原报告仍可读取。密码轮换不改变范围。另测访问权、缺少 Schema、冲突库名和错误的 MongoDB 目标确认。 |
| B01–B02 | PostgreSQL 实库、Excel 回读、前端自动化 | `TestAssessmentScopeIntegration` 验证评估、显式视图、带入及复评。`TestAssessmentExportsAndComparesExactScope` 核对库名与 Schema 同名时的 Excel，以及换库或换 Schema 时的比较边界。打印内容采用组件测试，未验证实际打印机。 |
| S01–S03 | SQL 模拟、Chrome 模拟接口 | `TestSQLServerSchema*` 验证表、分页、主键、计数、同名对象缓存隔离、达梦和 Oracle 旧请求默认值、MySQL 和 MongoDB 读取器。已新增 `TestSQLServerMySQLSelectedSchemaIntegration`，因没有隔离 SQL Server 实例跳过。 |
| S04–S05 | SQL 模拟及转换测试 | 按所选 Schema、显式视图名称查询。跨 Schema 外键或视图依赖标记为需人工处理，测试覆盖含右方括号的标识符。未验证真实 SQL Server 目录权限、排序规则及各目标的 DDL 执行。 |
| M01–M02 | Chrome 模拟接口、PostgreSQL 实库 | 连接默认库 `postgres`，源库 `dbgold_source`，评估目标 `dbgold_assessed`，最终目标 `dbgold_final`。四库建同名 Schema 和表。默认库与评估目标各保留 1 行，最终目标由 1 行变为 4 行，新增标记与源端 3 行逐一吻合。 |
| M03–M04 | 前端自动化 | `migration-database-editing.test.mjs` 覆盖换源清理失效对象、换目标保留源端筛选、撤销旧确认、清除覆盖及预检排除项。条件为空时禁止启动指定或排除模式。 |
| M05–M06 | 前端自动化、Chrome、PostgreSQL 实库 | 手动预检后迁移任务数为 0，启动后为 1，报告含自动预检。另提视图任务后为 2，目标只新增 `chosen`。浏览器未发出保存连接的 PATCH 请求。离开带入页面后普通迁移入口仍使用原编辑器。 |
| M07 | Chrome、MySQL 和 PostgreSQL → MongoDB 实库 | `TestMongoRoundTripIntegration` 的 `temporary_catalogs` 子测试确认预检与实际目标一致。每个方向所选库写入 2 条文档，默认库未创建对应集合。另测锁、取消和原始约束错误。 |
| R01–R04 | 单元测试、PostgreSQL → PostgreSQL 和 MySQL → MySQL 实库 | `TestPGFamilyIntegration`、`TestNativeMySQLMigrationAPIIntegration` 和既有部分成功、指定视图测试覆盖受阻表、子表优先、约束错误、无关触发器隔离。未穷举所有方向和内容的实库约束组合。 |
| P01–P02 | 模拟分区、MySQL 互迁及 PostgreSQL → MySQL 实库 | `TestPartitionsDataOnlyCountsAppendRelativeToFrozenBaseline` 验证两分区从 [5, 3] 变为 [6, 4]。另测缺失基线、总量相同但分布变化、已提交数不一致。MySQL 8.4 目标被既有异构分区版本检查阻止。改用支持的 8.0 后 RANGE 和 LIST 的迁移、追加与内容校验均通过。 |
| P03 | SQL 模拟，实库跳过 | `TestSQLServerSchemaPartitionAndValidation` 验证限定 Schema 的分区元数据、空分区计数和内容校验。缺少隔离 SQL Server，未验证七分区边界数据和同名干扰表的联合场景。 |
| H01 | PostgreSQL、MySQL 实库及存储层测试 | PostgreSQL 迁移报告校验本次新增 3 行，独立迁后比对读到源表 3 行、最终目标 4 行，正确报告差异。修复绑定通过临时 SQLite 测试，PG 另测分区恢复及视图重试。 |
| H02–H03 | 存储升级、接口与前端自动化 | `TestRepairRestoresSeparateCatalogsOnSharedConnection`、`TestDataMigrationScopeUpgradeKeepsLegacySnapshots` 核对换密重绑及旧数据。旧 SQL Server 任务未记录源 Schema 时，比对页要求手动选择，即使清单只返回一项。 |

## 重跑重点场景

只在专用测试实例中启用写入开关。各测试会创建隔离对象并在完成后清理。

- PostgreSQL 跨库测试需要同一临时实例中的 `postgres`、`dbgold_source`、`dbgold_assessed`、`dbgold_final`。设置 `DBGOLD_PGFAMILY_API_PORT`、`DBGOLD_PGFAMILY_API_PASSWORD`、`DBGOLD_PGFAMILY_ALLOW_DDL=1` 和 `DBGOLD_ASSESSMENT_SCOPE_INTEGRATION=1`，运行 `go test -v -count=1 ./api/handler -run '^TestAssessmentScopeIntegration$'`。
- SQL Server 非默认 Schema 夹具需要专用的 SQL Server 和 MySQL 库。按 `datamigrate/sqlserver_mysql_integration_test.go` 的安全检查配置 `DBGOLD_SQLSERVER_MYSQL_SOURCE_DSN`、`DBGOLD_SQLSERVER_MYSQL_TARGET_DSN` 与 `DBGOLD_SQLSERVER_MYSQL_ALLOW_DDL=1` 后运行 `go test -v -count=1 ./datamigrate -run '^TestSQLServerMySQLSelectedSchemaIntegration$'`。
