# Sand 官方和星朗 v1.1 验收记录

2026-12-09，基于 `3305dcb6063d98c5a499ff92e7996bdfa7c8be19` 的工作区构建。含两个主题的 Linux 网关二进制 SHA-256 为 `24a6fa064108247147dfb7ab0d6d0c19c272fede95c5d67ede0a2f3fa7e9d68e`。下表使用本地模拟上游，实际运行了网关、Ark Python SDK、SQLite、MySQL 5.7.44、PostgreSQL 16.15 和 Redis。

| 网关入口 | 官方预设实测 | 星朗预设实测 |
| --- | --- | --- |
| POST、GET `/v2/generations[/{id}]` | 202、十进制回执及 Location 恢复，读取 `output.videoUrl` | 不透明字符串保持大小写，读取 `output.videoUrl`。省略参数时转发 5 秒、16:9 |
| POST、GET `/compatible/ark/api/v3/contents/generations/tasks[/{id}]` | 真实 Ark SDK 创建和查询，读取 `content.video_url` | 显式启用 Ark 后同一 SDK 通过，省略字段的 null 和显式 false/0 均已覆盖 |
| POST、GET `/v1/videos[/{id}]` | 创建、查状态、下载 | 仅原生模式下，带提示词的参考素材使用原生，首尾帧被拒绝 |
| POST、GET `/v1/video/generations[/{id}]` | 创建、查状态、持公开 ID 从 content 下载 | 创建、查状态、持公开 ID 从 content 下载 |
| GET `/v1/videos/{id}/content` | 签名刷新、权限及下载处理 | A 回包前切 B，提交进程退出后，由新进程向 A 刷新签名。比对成片字节和 CDN 请求头，B 的新任务仅创建一次 |
| POST、GET、DELETE `/v1/assets[/{id}]` | 单 file 无上游 model。数字 `9007199254740993` 无损往返 | 三种操作附带映射后的 model。覆盖两账号同素材号、异用户/令牌、删除、原生及 Ark 引用 |
| POST、GET `/v2/batches[/{id}]`、GET `/{id}/result` | 行模型、幂等重试、余额 pause、运行中空/部分清单、下载重放和部分成功后过期 | 表单模型、完成后下载、部分成功、整批过期和重复结算 |
| 共享与旧入口 | 共享 Ark 路由回归 Seedance。Higgsfield 与 ModelSell 分别通过 `/sand/magi-2/*` 三种创建及 `/requests/{id}/status` 查询 | 同一公开模型可由两个 Sand 渠道分别承载 |

## 星朗真实联调

在 MySQL 5.7.44 和 Redis 隔离实例上，通过仅原生模式的星朗渠道向 `POST /v1/videos` 提交一次 `magi-2` 文生视频请求。按网关公开 ID 查询 10 次，依次观察到 `queued`、`in_progress` 和 `completed`。星朗终态为 `succeeded`。网关下载接口返回 HTTP 200，成片完整解码为 1920×1080、25 帧/秒、130 帧，播放时长 5.20 秒。

请求时长和星朗返回的 `usage.seconds` 均为 5。按本次令牌单价 0.50 元/秒计算，预期 2.50 元。按上游任务号匹配到一条 1,250,000 额度单位的星朗消费流水，网关钱包和令牌也各减少 1,250,000 单位，折合 2.50 元，对账差额为 0。同一渠道的素材上传、查询、删除均返回 HTTP 200。本机脱敏证据分别保存在 `/var/tmp/sand-sp5-current/live-video/evidence.json`、`provider-ledger.json`、`upstream-finish.json` 和 `/var/tmp/sand-sp5-current/live/evidence.json`。

## 资金与进程重启

单视频用例在真实 MySQL 上执行 `SELECT VERSION()` 得到 `5.7.44`。三次启动网关，按公开 ID 从消费日志逐笔计算。9 个任务每笔净扣 250,000 quota，与各自的 task.quota 相等；钱包 50,000,000 → 47,750,000，令牌 40,000,000 → 37,750,000。跨地址重复回执复用原公开 ID。逐笔金额、请求 ID 和 A/B 收到的 HTTP 路径见运行目录 `final-dist-video/video-evidence.json`。

批量运行分别在 MySQL 和 PostgreSQL 创建隔离数据库。通过网关提交，预留后强制停止进程，更改渠道现址，从原数据库启动网关。在第一次客户端查询之前由后台结算。下表金额单位为 quota，固定费率为每秒 500。

| 场景 | 请求秒数 | 预留 | 净扣 | 退回 | 实测 |
| --- | ---: | ---: | ---: | ---: | --- |
| 星朗正常完成，仅第二行成功 | 5 + 8 | 6,500 | 8 × 500 = 4,000 | 2,500 | 在 MySQL 上公开 ID 为 `task_Uq3XXSfShPcJ46LrMH4md1Fg7YWp4xKL`，钱包及令牌分别从 100,000 到 93,500 再到 96,000 |
| 官方批次过期，第二行此前已成功 | 5 + 8 | 6,500 | 8 × 500 = 4,000 | 2,500 | MySQL 公开 ID 为 `4209730038054208456`。成功行保留，重复下载两次后余额一致 |
| 星朗整批过期 | 5 + 8 | 6,500 | 0 | 6,500 | 三库路由回归通过 |

上述两个跨进程批次各产生一次上游创建。上游乱序返回时按 custom_id 关联。冲突或重复 JSON 字段的响应保留待核对资金。签名下载使用受控 CDN transport 比较字节；原样运行的生产二进制对 loopback CDN 的下载返回 403。

换址演练还复现了全局超时清理误退：旧查询端点返回 503 时，已保存原查询路径的 Sand 单视频现在继续保留预留。迁移后每组两笔成功、一笔失败，净扣 1,000，三库逐任务复核通过。

## 运行与证据

- Go 根模块 `go test -count=1 -json ./...`、relaykit 模块 `go test -count=1 ./...`，完整结果在本机 `/var/tmp/sand-dual-acceptance`。外部供应商及单独环境开关控制的测试按各自条件跳过。
- 协议、错误回执和交叉账户检查在 `controller/sand_supplier_video_test.go`、`controller/sand_create_receipt_test.go`、`relay/channel/configurable/sand_contract_test.go`。三库路由可用 `go test -count=1 -v ./router -run 'Test(Sand|MagiLegacySharedGatewayRoutes)'`，默认 SQLite，MySQL 或 PostgreSQL 分别传 `ASSET_TEST_MYSQL_DSN` 或 `ASSET_TEST_POSTGRES_DSN` 指向允许创建隔离测试库或 schema 的测试服务。
- 独立进程签名下载 `go test -count=3 -v ./router -run '^TestSandProcessRestartDownload$'`。官方跨实例限速通过 `SAND_TEST_REDIS_ADDR` 指定隔离 Redis，运行 `go test ./service -count=1 -v -run '^TestSandOrganizationQueryBackoff$'`。
- 独立网关与 SDK 用例为 `python3 scripts/sand_acceptance.py <网关二进制> <空输出目录>`。需要 Docker、Go、requests 和 volcengine-python-sdk 的 Ark 依赖。使用临时 MySQL 和 Redis。批量强制中断证据存于本机运行目录下的 `final-batch/mysql-ui.log` 和 `final-batch/postgres-ui.log`。
- 默认和经典主题 `bun run build` 通过，默认主题 `bun run typecheck` 通过。默认主题逐文件运行 470/470，经典主题 9/9。默认主题单进程执行 `bun test src` 有 46 项失败，同一组失败也出现在原始 HEAD。两主题的渠道保存、路径编辑、迁移控制和设置保留另经 Chromium 操作验证。

后台逐项填写值、curl、Ark SDK 和换址步骤见[配置与调用手册](../guides/sand_multi_provider.md)。
