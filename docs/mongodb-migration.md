# 关系型数据库到 MongoDB 的全量迁移

在「单次迁移」中选择 MongoDB 作为目标。每张源表对应一个同名集合，每行对应一个文档，保留表名、字段名和大小写。空表也会创建集合。

**请先备份目标数据，从自动预检开始到核对结束，暂停源表与目标集合的业务写入和结构变更。** 迁移锁只能协调使用同一 DBGold 任务库的迁移。外部客户端仍可能更改数据或删除、替换集合。任务没有跨库一致性快照、增量追赶、断点续传或整库回滚。

## 支持范围

- 源端支持 MySQL、Oracle、SQL Server、达梦、神通、PostgreSQL、GaussDB、HighGo、Vastbase、GBase、SeaBox 和 Kingbase。虚谷暂时不能作为源库。
- 目标端支持 MongoDB 单机及副本集的普通可写集合。分片集群、视图、固定大小集合、时序集合及启用可查询加密的集合不在支持范围内。
- MongoDB 只用于单次全量迁移的目标端。不能用作迁移源端，也不用于结构比对、SQL 查询、Excel 批量迁移、增量同步、视图或对象迁移、SQL 修复。
- 新集合只有默认的 `_id` 索引。源端普通索引、唯一索引、外键、CHECK、序列、触发器等不会迁移。业务需要的索引和校验规则请在迁移后单独配置。

## 连接与权限

1. 在「连接管理」中添加 MongoDB。主机只填主机名或 IP，端口默认 `27017`。副本集可以填写副本集名称和附加节点，如 `db2.example.org:27017,db3.example.org:27017`。请确保 DBGold 所在主机能访问副本集公布的节点地址。
2. 分别填写用户名、密码和认证库 `authSource`，认证库默认 `admin`。无认证的测试环境可同时留空用户名和密码。不要在地址中填写密码或连接 URI。启用 TLS 时使用系统信任的 CA 验证服务器证书和主机名，最低 TLS 1.2。
3. 选择或手填**业务数据库**并保存。数据库名为 1 到 63 字节，不能用 `admin`、`local`、`config`。连接可先不填业务库，启动任务前必须保存。可以指定尚不存在的库，创建首个集合时才会建库。
4. 点击「测试」。连接成功后仍需检查下表中的权限。手动预检不会试写数据，无法证明账号拥有全部写入权限。

| 阶段 | 所需访问能力 |
| --- | --- |
| 源端 | 读取选定数据库或 Schema 的表、列、主键及原生分区目录，执行行数统计和流式 SELECT。神通还需配置 Java，参见 [README](../README.md)。 |
| 连接与预检 | 能执行 `ping`、`hello`，并在目标库执行 `listCollections` 以读取集合 UUID 与选项。列库受限时可手填业务库名。 |
| 创建、写入和校验 | 目标库中的 `createCollection`、`insert` 和 `find`。全库及排除模式向已有集合追加时还需 `listIndexes`。 |
| 覆盖重建 | 同库重命名所需的 `renameCollectionSameDB`、替换旧集合和清理临时集合所需的 `dropCollection`，以及临时集合上的创建、写入和读权限。预留容纳新旧两份数据的磁盘空间。 |

## 执行步骤

1. 选择源连接和范围。MySQL 按数据库选择，Oracle、达梦、神通和 PostgreSQL 系列按源端 Schema 或所有者选择。SQL Server 从兼容性评估带入时按所选数据库和单个 Schema 读取。直接进入普通迁移且未指定 Schema 时，仍按数据库读取，跨 Schema 同名且无法唯一定位的表会被阻止。
2. 选择「全库迁移」「仅迁移指定表」或「排除指定表」。可以使用逗号分隔的表名或通配符。分区表选择逻辑根表，所有叶分区合入同一个集合。
3. 选择 MongoDB 连接、核对目标业务库并选择写入策略。默认每批 1000 行、表间并发 4，每个表或叶分区使用单个游标。批次还受约 8 MiB 的 BSON 大小限制，超过批次大小的合法文档单独发送。每批行数可设 1 到 100000，并发数可设 1 到 32。
4. 可先执行只读的「预检」。点击「开始」并确认只提交一次任务，后端在取得目标库迁移锁后重新预检。页面确认的地址、端口、节点、副本集、TLS 或库名与已保存连接不同会被拒绝，请刷新后重新核对。
5. 在任务中心查看实时日志和报告，必要时取消任务。部分表受阻时其余表继续，最终任务标明失败。全部受阻或没有匹配表时直接失败。确认报告、核对关键数据并完成必要的索引配置后再恢复业务。

| 写入策略 | 已有同名集合 | 失败或取消时 |
| --- | --- | --- |
| 默认保护 `protect` | 预检阻止该表 | 已创建的集合和已提交文档保留 |
| 追加数据 `append` | 记录并复核原文档数，按顺序插入，不更新已有文档 | 首条错误后停止该表，保留此前成功写入的数据 |
| 覆盖重建 `overwrite` | 二次确认后先写入同库临时集合，核对数量和集合 UUID 后再切换 | 切换前失败或取消时保留旧集合。切换成功后旧数据、全部旧索引和集合配置都会被替换 |

三种策略均可创建不存在的集合。覆盖只处理选定表对应的集合，逐表切换。某张表出错不会撤回其他已经成功切换的集合。

仅迁移指定表时跳过目标唯一索引及文档约束比对，由 MongoDB 写入时检查。全库及排除模式追加时，预检会标记已有唯一索引和文档校验规则。能确定冲突的情况会阻止该表，例如源表有数据却没有校验器要求的必填字段，或多行都缺失某个非稀疏、无条件唯一索引的所有顶层字段。依赖字段值的约束仍以数据库执行结果为准。

## 文档和字段映射

单列主键同时写入 `_id` 和原字段。联合主键会按主键顺序构建有序 BSON 子文档，原字段照常保留。没有主键时每行生成新的 ObjectId，重复追加会产生重复数据。若源表已有 `_id`，它必须是唯一的主键列。

预检按列元数据确定转换方式，整列和所有批次保持一致。转为无损文本的列会显示在告警中。

| 关系型字段 | BSON 表示 |
| --- | --- |
| 整数 | 按列范围使用 Int32 或 Int64，可能超过 Int64 的无符号大整数使用 Decimal128 |
| DECIMAL、NUMERIC、NUMBER | Decimal128。未限定精度、超过 34 位有效数字或超出可表示指数范围的列按精确文本保存 |
| FLOAT、REAL、DOUBLE | Double |
| 字符、文本、CLOB、UUID | UTF-8 字符串 |
| 布尔 | Boolean |
| JSON、JSONB | 嵌套文档、数组或标量。数字直接按文本解析成整数或 Decimal128，不能精确表示时报告错误 |
| BLOB、BYTEA、RAW 等 | Binary |
| 明确时区且不超过毫秒精度的时间戳 | BSON Date |
| 其他日期、时间和时间戳 | 保留原语义及精度的标准化文本 |
| SQL NULL | BSON Null，保留字段 |

单文档大小包括 `_id` 和字段名，最多 16 MiB，嵌套最多 100 层。不能可靠读取的类型、命名冲突、非法编码或超限文档会使对应表失败，不截断或静默忽略字段。详见 MongoDB 的 [BSON 类型](https://www.mongodb.com/docs/manual/reference/bson-types/)及[文档与命名限制](https://www.mongodb.com/docs/manual/reference/limits/)。

## 核对结果与处理失败

- 普通表核对源行数、已确认写入数和目标新增文档数。分区表逐个叶分区核对并按表汇总一次。追加新增数按当前总量减去追加前基线计算。核对数量无法证明每个字段的内容相同。
- 报告中的已提交数包括临时集合已确认的写入。覆盖是否生效要结合任务状态和正式集合的新增数判断。切换使用同库 [renameCollection](https://www.mongodb.com/docs/manual/reference/command/renameCollection/)，切换结果不确定时会按 UUID 复核。身份复核与重命名是两次操作，因此停写期间也要暂停外部 DDL。
- 重复键、文档校验失败或网络中断时，查看失败批次、原始错误和数量。写入可能只成功了一部分，丢失确认时实际新增数也可能多于已确认数。请先核对正式集合，再决定清理、恢复备份或重新迁移受影响的表，避免直接重跑追加。
- 若报告列出 `dbgold_tmp_...` 临时集合，请先检查正式集合和临时集合的身份及内容，确认没有其他任务使用且不需要恢复后再处理。请勿按前缀批量删除。进程异常退出时也应检查临时集合。
- 若报告显示目标库被锁定，等待同一实例或副本集上该业务库的任务结束。连接异常时核对认证库、节点可达性、证书信任和副本集主节点。

## 测试与复现

常规回归在仓库根目录运行 `go test ./...`，在 `frontend` 目录运行 `npm test` 和 `npm run build`。JDBC 桥接测试需要可用的 JDK。缺少环境变量时，实库测试会跳过。

仅在独立的测试实例上启用实库测试。推荐分别使用 Docker MongoDB 单机和已初始化副本集运行以下测试。请通过本地环境或密钥管理工具注入密码，避免提交密钥。

| 环境变量 | 用途 |
| --- | --- |
| `DBGOLD_MONGO_TEST_HOST`、`DBGOLD_MONGO_TEST_PORT` | 必填的独立 MongoDB 测试实例地址 |
| `DBGOLD_MONGO_TEST_USERNAME`、`DBGOLD_MONGO_TEST_PASSWORD`、`DBGOLD_MONGO_TEST_AUTH_SOURCE` | 认证设置 |
| `DBGOLD_MONGO_TEST_REPLICA_SET`、`DBGOLD_MONGO_TEST_SEEDS`、`DBGOLD_MONGO_TEST_TLS` | 按环境设置副本集、附加节点和 TLS，TLS 使用值 `1` 启用 |
| `DBGOLD_MONGO_TEST_ALLOW_WRITE=1` | 允许在目标端创建、验证和清理带随机名称及标记集合的 `dbgold_...` 测试库 |
| `DBGOLD_MONGO_TEST_SOURCE_<源类型大写>` | 只读源端测试连接的 JSON，字段为 `host`、`port`、`database`、`username`、`password`、`schema` 和 `table`。指定一张已有数据的普通表，MySQL 和 SQL Server 留空 schema |
| `DBGOLD_MONGO_TEST_MYSQL_PORT`、`DBGOLD_MONGO_TEST_POSTGRES_PORT`、`DBGOLD_MONGO_TEST_SQL_PASSWORD` | 完整流程测试使用本机回环端口、`dbgold_mongotest` 库、root 或 postgres 账号和测试密码。会在该库创建并清理随机命名的源表 |

源类型后缀可用 `MYSQL`、`ORACLE`、`SQLSERVER`、`DAMENG`、`OSCAR`、`POSTGRES`、`GAUSSDB`、`HIGHGO`、`VASTBASE`、`GBASE`、`SEABOX` 和 `KINGBASE`。连接测试只读，后两项测试需要允许目标写入。完整流程测试还会修改专用 SQL 测试库。

```sh
go test ./api/handler -run '^TestMongoConnectionIntegration$' -count=1 -v
go test ./api/handler -run '^TestMongoSourcesIntegration$' -count=1 -v
go test ./api/handler -run '^TestMongoRoundTripIntegration$' -count=1 -v
```
