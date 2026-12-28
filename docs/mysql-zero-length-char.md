# MySQL 零长度字符列迁移与验收记录

MySQL 的 `CHAR(0)`、`VARCHAR(0)` 可以保存空字符串 `''`，可空列还可以保存 `NULL`。直接生成 `CHAR(0)` 会导致 Vastbase 等目标建表报错，改成定长 `CHAR(1)` 又可能给空串补空格。异构关系库默认改用长度为 1 的变长类型，并在需要保留空串时检查目标的实际行为。

## 处理规则

- 以 MySQL 的 `COLUMN_TYPE` 和字符长度识别明确的零长度声明。长度缺失但能从 `VARCHAR(64)` 等声明恢复时使用原长度。声明未知时沿用各目标原有规则。保留手动类型设置、适用的长度单位和 `NVARCHAR2` 选项。
- 仅结构任务检查将要创建的空串默认值，不为此扫描源表行。仅数据任务忽略源列默认值，按已有目标列判断，不改表结构。结构和数据一起迁移时，两项都检查。
- 目标会将空串变为 `NULL`、补空格或无法确认可以无损保留时，若需迁移 `DEFAULT ''`，在删除旧表前阻止该表。若仅数据有风险，合并检查同表候选列。只有 `NULL` 的列可继续，发现空串或检查失败时报告表、列和原因。GBase 8a 复用原有值检查流程。
- 手动预检后，启动任务会重新自动预检。写入前再次检查风险列，防止预检后新增的空串被静默转换。普通迁移中，其他可执行表继续，已提交批次不会自动撤销。历史失败任务仍手动修复，不改写原始错误或自动重跑。
- 长度为 1 的目标列以后可接收一个字符。本次未新增限制后续业务写入的 `CHECK` 约束。

## 15 个目标的验证结果

源库为隔离的 MySQL 8.4.13。关系库样表含 `CHAR(0) NOT NULL DEFAULT ''`、可空 `VARCHAR(0)` 和正长度对照列。回读时按主键区分 `''`、`NULL` 和单个空格，再省略默认值列插入一行。另用一张仅含 `NULL` 的表验证部分表被阻止后可以继续。下表中的兼容测试均使用对应的写入器连接 PostgreSQL 16.6，厂商实例仍待验证。

| 目标 | 默认映射 | 验证环境与结果 |
| --- | --- | --- |
| PostgreSQL | `VARCHAR(1)` | 16.6 实库建表、写入、回读、默认值通过。仅数据任务遇到已有 `CHAR(1)` 和源空串时按预期拦截。 |
| GaussDB | `VARCHAR(1)` | 505.2.1.SPC0800 实库 PG 模式通过。A 模式按预期拦截空串默认值及数据。M 模式限制见下文。 |
| Vastbase | `VARCHAR(1)` | 兼容测试通过，未连接原报错实例。 |
| 瀚高 | `VARCHAR(1)` | 兼容测试通过，使用瀚高驱动。 |
| GBase（PG 内核） | `VARCHAR(1)` | 兼容测试通过。 |
| SeaBox | `VARCHAR(1)` | 兼容测试通过。 |
| 金仓 | `VARCHAR(1)` | 兼容测试通过。 |
| 达梦 | `VARCHAR2(1)` | DM8 镜像 20260930-arm64 实库。兼容模式 0 通过，模式 2 按预期拦截空串默认值及数据。 |
| Oracle | `VARCHAR2(1 CHAR)` | 11.2.0.4 实库按预期拦截空串默认值及数据，全为 `NULL` 的表通过。 |
| MySQL | 原始声明 | 8.4.13 实库。结构和数据、仅结构覆盖重建、仅数据均通过。保留原列定义，3 行逐行回读和默认值通过。 |
| MongoDB | BSON 字段 | 8.0.40 实库。3 条文档逐条回读，空字符串、BSON null 和空格保持区别。关系库列默认值不适用。 |
| SQL Server | `NVARCHAR(1)` | 单元及模拟测试通过，覆盖建表、参数绑定、值转换和同名冲突。未实测。 |
| 虚谷 | `VARCHAR(1)` | 单元及模拟测试通过，覆盖建表、参数绑定和写入值检查。未实测。 |
| 神通 | `VARCHAR(1)` | 单元及模拟测试通过，覆盖建表和 JDBC 空串参数回读。未实测。 |
| GBase 8a | `VARCHAR(1)` | 单元及模拟测试通过，覆盖建表容量、追加定长列、空串检查和写入拦截。未实测。 |

Oracle、GaussDB A 模式和达梦模式 2 的旧表均保留了测试值 73，同任务的全 `NULL` 表迁移成功。仅数据预检先通过，在源表新增 `''` 后阻止该表。

另在 GaussDB M 模式单独测试了探测语句和建表语句。该环境拒绝 `CAST('' AS VARCHAR(1))` 和现有带双引号的建表语法。需要保留空串时，预检会因无法确认目标行为而阻止该表。此模式未通过端到端验收。

## 增量快照与事务

- 在 PostgreSQL 16.6、GaussDB PG 模式、达梦模式 0 及上述五条兼容路径上，增量快照通过。GaussDB A 模式和达梦模式 2 验证了严格策略中止、部分可用时暂停审阅、全部受阻时中止。达梦还验证了确认排除后仅保留可执行表。
- 使用真实 MySQL binlog，在同一事务内依次写两张表。第二张表的定长列不能保留空串时，整笔回滚，两表均无残留写入，已提交位点不变。改为变长列后，兼容环境从原位点恢复，两表变更只生效一次，无主键更新和删除均未误匹配空格或 `NULL`。GaussDB A 模式和达梦模式 2 仍阻止空串，位点不变。

## 复测入口

Go 1.27.4 下，`go test -count=1 ./datamigrate/... ./api/handler` 的 24 个测试包、`go test -count=1 ./...` 的 40 个测试包、`go build ./...`、`go vet ./datamigrate/... ./api/handler` 和本次改动相关的四个包的定向竞态检测均通过。

实库用例会创建和清理测试对象，使用隔离连接单独运行。未配置连接时会跳过，复测时使用 `-v` 核对每个子用例。

- [异构关系库](../datamigrate/mysql_empty_check_integration_test.go) 的 `TestMySQLZeroCharIntegration` 使用 `DBGOLD_ZERO_MYSQL` 及用例列出的 `DBGOLD_ZERO_<目标>`。Oracle 使用预建的 `DBGOLD_ZERO` schema。
- [MySQL 同构](../datamigrate/mysql_native_zero_char_integration_test.go) 的 `TestNativeMySQLZeroLengthChar` 和 [MongoDB](../api/handler/mongo_mysql_zero_char_integration_test.go) 的 `TestMongoMySQLZeroLengthChar` 沿用各自测试环境的写入开关。
- [增量事务](../datamigrate/cdc/empty_text_integration_test.go) 的 `TestZeroLengthBinlogIntegration` 需加 `-tags=integration`，使用 `CDC_MYSQL_DSN` 和 `CDC_<目标大写标识>_DSN`。[达梦快照](../api/handler/incremental_dameng_integration_test.go) 的 `TestIncrementalDamengZeroLengthBootstrapIntegration` 还需设置 `CDC_DAMENG_INTEGRATION=1`。
- [PG 系列快照回归](../datamigrate/mysql_empty_check_test.go) 的 `TestMySQLEmptyPreflightPGSnapshot` 使用模拟目标，覆盖无法确认空串语义时的部分表失败。上述 PG 系列快照实库与兼容测试通过一次性集成用例调用 `runIncrementalBootstrap`，未纳入默认测试。
