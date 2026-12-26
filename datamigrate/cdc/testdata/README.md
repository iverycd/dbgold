# CDC integration test

Start the repeatable MySQL/PostgreSQL environment:

Use an exclusive MySQL instance for these tests and run other write tests
sequentially. Separate databases still share the instance-wide binlog, so
concurrent writes can advance the cutover boundary and correctly cause a 409.
Use `-p 1` when testing multiple packages, and do not run another test process
that writes to the same MySQL instance.

```bash
docker compose -f datamigrate/cdc/testdata/docker-compose.yml up -d --wait
CDC_INTEGRATION=1 go test -p 1 -tags=integration ./datamigrate/cdc -run TestCDCIntegration -v
CDC_INTEGRATION=1 go test -p 1 -tags=integration ./api/handler -run TestIncrementalBootstrapJournalIntegration -v
docker compose -f datamigrate/cdc/testdata/docker-compose.yml down -v
```

The test covers transactional INSERT/UPDATE/DELETE, rollback, full-row matching for tables without a primary key, target checkpoint resume, cutover-boundary drain, DDL pause, acknowledgement, and metadata refresh.
The handler integration test additionally covers durable full-snapshot logs for 100+ tables, a two-page COPY, row-count validation, and bootstrap review after an incompatible table DDL.

MySQL → Dameng also has disposable-instance tests covering its target SQL,
identity handling, LOB row matching, bootstrap recovery and API lifecycle.
See [MySQL → 达梦增量迁移](../../../docs/mysql-dameng-cdc.md) for environment
variables, supported behavior and the test command.

## MySQL 到达梦、PostgreSQL 和集中式 GaussDB 的实库回归

从仓库根目录执行。需要 Go 1.27.4、Bash、OpenSSL 和本机 Docker。脚本只使用本地镜像，给两个 MySQL 实例和三种目标分配随机回环端口，各实例使用自己的数据目录。GaussDB 容器的内存上限是 10 GiB，实测 Docker 虚拟机可用约 16 GiB。当前固定了 ARM64 达梦和 GaussDB 镜像，其他架构需要相应的测试镜像和启动参数。不要将测试变量指向业务实例。测试包含清空测试表、创建数据库、刷新日志和故障注入。

```bash
# 运行定向回归和全部 24 组切换
bash datamigrate/cdc/testdata/run-matrix.sh

# 在同一轮中追加短负载和竞态检测
CDC_PERF_INTEGRATION=1 CDC_RACE_INTEGRATION=1 bash datamigrate/cdc/testdata/run-matrix.sh
```

脚本启动的容器 ID 存放在独立临时目录中，退出时只删除本轮容器和它们的匿名卷。每个矩阵用例创建独立源库、目标 schema 和 SQLite 文件。必须串行执行使用同一 MySQL 的测试，其他库的提交也会推进实例位点。脚本里包含完整的测试选择表达式。已持有同等隔离环境时，可以按下列方式定向复测。

```bash
go test -p 1 -tags=integration ./datamigrate/cdc -count=1 -v \
  -run '^Test(ManagedCommitFault|PGSequenceScope|TargetValueGuards|UpsertCascadeScope|SourceGuardsMatrix)Integration$'
go test -p 1 -tags=integration ./api/handler -count=1 -v \
  -run '^Test(CDCMatrix|CDCStoreRecovery|CDCTransactionLimit|CDCReconnect|ManagedCDCFullCopyAndSameSecondRecovery)Integration$'
go test -race -p 1 -tags=integration ./api/handler -count=1 -v -run '^TestCDCMatrixIntegration$'
CDC_PERF_INTEGRATION=1 go test -p 1 -tags=integration ./api/handler -count=1 -v -run '^TestCDCMixedLoadIntegration$'
```

定向复测需要设置 `CDC_MATRIX_INTEGRATION=1`，其他套件分别使用 `CDC_INTEGRATION=1`、`CDC_DAMENG_INTEGRATION=1`、`CDC_GAUSSDB_INTEGRATION=1`。端口由 `CDC_MYSQL_PORT`、`CDC_MYSQL_FILE_PORT`、`CDC_POSTGRES_PORT`、`CDC_GAUSSDB_PORT` 传入。达梦使用 `CDC_DAMENG_DSN`，GaussDB 使用 `CDC_GAUSSDB_PASSWORD`。旧达梦用例还需要 `CDC_MYSQL_DSN`、`DBGOLD_CDC_MYSQL_DSN`、`DBGOLD_CDC_DM_DSN` 对应相同的专用测试实例。密码仅用于本地临时环境。缺失开关时部分 Go 测试会跳过，应检查子测试结果。

### 实测范围

| 本次镜像 | 连接和环境 |
| --- | --- |
| `mysql:8.4` | 8.4.13，InnoDB，ROW/FULL，utf8mb4，SYSTEM/UTC。GTID ON、OFF 各一台，使用 root 创建测试库，低层复制测试使用 mysql-init.sql 中的 cdc 账号 |
| `dameng/dm8:20260930-arm64` | DM8，COMPATIBLE_MODE=4，SF_GET_UNICODE_FLAG()=1，+08:00，SYSDBA |
| `postgres:16.6` | PostgreSQL 16.6，UTF8，Etc/UTC，postgres，另建 NOLOGIN 角色验证受限序列权限 |
| `gaussdb/gaussdb:505.2.1-spc0800-arm64` | 集中式 505.2.1.SPC0800，sql_compatibility=A，UTF8，Asia/Shanghai，slave 用户及同名数据库 |

2026-12-26 的工作树上，`run-matrix.sh` 选中的 40 个顶层测试均通过，无跳过。`TestCDCMatrixIntegration` 普通运行和 `-race` 运行均通过以下 24 组。每个编号代表一条从任务创建到切换完成的实库流程。

| 目标 | 全量转增量 GTID | 全量转增量文件 | 仅增量 GTID | 仅增量文件 |
| --- | --- | --- | --- | --- |
| 达梦 | 01 / 02 | 03 / 04 | 05 / 06 | 07 / 08 |
| PostgreSQL | 09 / 10 | 11 / 12 | 13 / 14 | 15 / 16 |
| 集中式 GaussDB | 17 / 18 | 19 / 20 | 21 / 22 | 23 / 24 |

每格依次为实例级与指定表级。样本包括自增主键、外键及复合主键、重复无键行和未选表。每轮先预览有效表，带范围摘要准备切换，再补交一笔同时写入未选表和选中表的事务，验证拒绝完成且检查点不动。取消后继续追平，旧轮次的完成和取消均被拒绝。单独写未选表时实例级仍拒绝，表级允许最终确认并单独记录核验位置。每轮独立核对三表行数和内容，删除源自增值 500 对应行后，切换完成时在专用目标表隐式插入得到 501。

其他专项回归包括以下场景。

- `TestManagedCommitFaultIntegration` 通过末行和检查点 CHECK 约束制造真实写入失败，再于驱动提交前关闭连接、提交成功后关闭连接并返回错误。独立连接读取订单金额、无键流水行数和检查点。另在 PostgreSQL 批量插入第 36 行触发失败，首批 32 行随事务一起回滚。两种约束失败和提交前断线均保留 10 / 0 / 4，重放一次变为 20 / 1 / 200。提交成功丢回执时读到 30 / 2 / 300，未重放，过期位点也无法重复插入。
- `TestUpsertCascadeScopeIntegration` 在 PostgreSQL 和集中式 GaussDB 上验证同键覆盖写入。若目标额外唯一键被范围外子表通过 ON UPDATE CASCADE 引用，检查不得越界修改子表，失败时保留检查点。
- `TestTargetValueGuardsIntegration` 对照真实 COPY 和 CDC 绑定，核对 BIT(64)、BIGINT UNSIGNED、TIME(6)、空串及异常回滚。集中式 GaussDB 的 A 模式将空串写成 NULL，两个通道均须显式报错并保留旧位点。
- `TestPGSequenceScopeIntegration` 校验共享序列时两张表的序列都不变。PostgreSQL 还覆盖第一条序列成功、第二条权限不足后的重试，以及不同分区存在相同 ctid 的无键行更新和删除。
- `TestCDCStoreRecoveryIntegration` 等待工作线程退出，关闭并重开 SQLite，执行启动恢复逻辑。验证仍在追赶时取消切换、表级和显式实例级待确认轮次被阻断、历史记录和目标占用保留、取消后继续同步、手动暂停后重开恢复、普通恢复清除遗留切换边界，以及未带轮次的旧式实例级确认。此用例未模拟操作系统强杀进程。
- `TestCDCReconnectIntegration` 覆盖三库各两种起点。为每组创建单独的复制用户，仅在其名下唯一的 Binlog Dump 连接上执行断线。确认重连换用新的线程，目标提交检查点继续推进，断线期间提交的订单和无键流水无重复。
- `TestCDCTransactionLimitIntegration` 将单事务估算上限设为 2 KiB，跨表更新和 128 条无键插入超限失败，确认目标数据和位点不变。上调为 1 MiB 后恢复，全部行仅写入一次。

### PostgreSQL 空间值专项

空间值另用已安装 PostGIS 的专用环境验证，在独立 MySQL 测试库设置 `DBGOLD_MYSQLPG_SPATIAL_SOURCE_DSN`，在独立 PostgreSQL 测试库设置 `DBGOLD_MYSQLPG_SPATIAL_TARGET_DSN`。测试需要创建表和 schema 的权限，若尚未启用扩展，还需具备启用已安装 PostGIS 的权限。自动矩阵脚本不安装服务器软件包。

```bash
go test -p 1 -tags=integration ./datamigrate/cdc -count=1 -v -run '^TestPostgresSpatialCDCIntegration$'
```

本轮 PostgreSQL 16.6 加载 Debian PGDG 的 PostGIS 3.7.1 报 `undefined symbol: heap_datum_check`。仅将临时容器内的服务升级为 PostgreSQL 16.16 后，同一 PostGIS 3.7.1 扩展加载成功，空间值专项通过。表中的 24 组切换与短负载在 16.6 上完成。升级后另跑了 16.16 的回归。

### 可选的源端元数据规模测试

以下命令会另建并回收独立的 MySQL 8.4 容器。它不使用默认矩阵的连接。表数、元数据访问范围及持锁时间见[源端规模测试记录](source-scale.md)。

```bash
CDC_SOURCE_SCALE=1 go test -tags=integration -p 1 ./datamigrate/cdc -run '^TestSourceScopeScaleIntegration$' -count=1 -v -timeout=10m
```

### 短负载结果

每种模式先预热 8 笔，再独立统计 3 轮。每轮 64 笔事务连续更新同一订单，其中每 8 笔有 1 笔额外向无键流水表写入 64 条重复记录，共 576 行变更。所有模式最终内容校验通过，峰值事务估算为 5,520 字节。下表列出三轮范围和中位数。观察延迟从源 COMMIT 调用前算到独立连接首次读到目标新值，约每毫秒采样，可能合并多笔提交。追平时间从最后一笔源提交返回计算。Go 分配量采用单轮 TotalAlloc 差值，包含测试客户端和处理器。

| 目标及模式 | 事务/秒范围 | 事务/秒 | 行/秒 | 观察 P95 / P99 毫秒 | 追平毫秒 | Go 分配 MiB |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| PostgreSQL 逐行 | 126.0–150.8 | 141.9 | 1277.5 | 300 / 308 | 307 | 2.9 |
| PostgreSQL 预编译 | 178.1–180.1 | 179.3 | 1613.9 | 210 / 213 | 212 | 2.7 |
| PostgreSQL 批量 | 153.4–213.1 | 205.5 | 1849.3 | 157 / 161 | 155 | 2.5 |
| GaussDB 逐行 | 59.1–63.6 | 61.3 | 551.6 | 698 / 726 | 723 | 3.7 |
| GaussDB 预编译 | 66.2–76.3 | 75.3 | 677.6 | 624 / 644 | 641 | 3.2 |
| 达梦逐行 | 64.9–67.9 | 67.3 | 606.1 | 770 / 796 | 794 | 6.4 |
| 达梦预编译 | 76.7–78.7 | 78.2 | 704.2 | 644 / 677 | 676 | 5.7 |

控制变量分别为 `DBGOLD_CDC_PG_PREPARE`、`DBGOLD_CDC_PG_BATCH` 和 `DBGOLD_CDC_DM_PREPARE`。逐行对照将其设为 0，其余组一次只打开对应变量。结果只适用于该本地样本，未做长期运行、磁盘耗尽、生产网络中断、SQL 次数、锁等待和进程 RSS 峰值测量，不能据此外推生产吞吐或决定默认开关。此轮不覆盖分布式 GaussDB、其他兼容模式、其他版本、低权限账户的完整矩阵或旧二进制直接降级。切换回旧客户端前，须由当前版本取消未完成的指定表级轮次并核对检查点。
