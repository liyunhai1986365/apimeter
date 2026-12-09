# SandAI MAGI-2 视频生成 API

通过 `POST /v1/videos` 异步生成视频，模型名为 `magi-2`。调用方需要一个有权使用该模型的网关 API Key。通过官方 SandAI 渠道创建任务后，请保存响应的 `id`，使用创建时的网关 API Key 查询任务和下载成片。同一账号下的其他 Key 查询该任务会收到 HTTP 404。

| 操作 | 方法和路径 | 成功结果 |
| --- | --- | --- |
| 创建任务 | `POST /v1/videos` | HTTP 200，返回 JSON 任务对象 |
| 查询任务 | `GET /v1/videos/{id}` | HTTP 200，通过 `status` 判断生成结果 |
| 下载成片 | `GET /v1/videos/{id}/content` | 任务完成后返回视频文件内容 |

三个接口均可使用 `Authorization: Bearer <网关 API Key>`。创建任务使用 `Content-Type: application/json`。以下命令中的 `BASE_URL` 设为网关根地址，`API_KEY` 设为网关令牌。

## 1. 创建任务

**文生视频**。发送提示词即可；下面生成一段 6 秒、16:9 的视频。

```bash
curl --fail-with-body -sS "$BASE_URL/v1/videos" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "magi-2",
    "prompt": "清晨的旧书店，镜头从门口缓慢推进，阳光落在木质书架上。",
    "duration": 6,
    "aspect_ratio": "16:9",
    "generate_audio": false
  }'
```

**首尾帧生成**。同一接口使用以下请求体。首帧 `image_url` 必填，尾帧 `end_image_url` 可省略。将示例地址替换为上游能读取的 HTTPS 素材地址。

```json
{
  "model": "magi-2",
  "mode": "image-to-video",
  "image_url": "https://media.example.com/start.jpg",
  "end_image_url": "https://media.example.com/end.jpg",
  "prompt": "从第一个画面平滑过渡到第二个画面。",
  "duration": 5
}
```

**参考素材生成**。使用 `image_urls`、`video_urls`、`audio_urls` 中的一种或多种，至少提供一个素材。首尾帧字段与这三组参考素材互斥。

```json
{
  "model": "magi-2",
  "mode": "reference-to-video",
  "prompt": "保持参考图的色调，让镜头运动跟随参考音频的节奏。",
  "image_urls": ["https://media.example.com/style.jpg"],
  "audio_urls": ["https://media.example.com/rhythm.mp3"],
  "duration": 8,
  "aspect_ratio": "9:16"
}
```

### 请求参数

| 字段 | 类型 | 规则 |
| --- | --- | --- |
| `model` | string | 填 `magi-2`。 |
| `mode` | string | 可省略。纯文本对应 `text-to-video`，首帧对应 `image-to-video`，素材数组对应 `reference-to-video`。显式填写时，素材必须与模式一致。 |
| `prompt` | string | 文生视频必填，另外两种模式可省略。填写时最多 15,000 个字符，且不能只有空白。 |
| `duration` | integer | 4 至 30 秒，默认 5。也可用字符串 `seconds`（如 `"6"`）；同时提供时数值必须一致。 |
| `aspect_ratio` | string | `21:9`、`16:9`、`4:3`、`1:1`、`3:4`、`9:16`。官方 SandAI 渠道省略时使用 `16:9`。 |
| `resolution` | string | 可省略。显式指定时支持 `1080p`。 |
| `image_url`、`end_image_url` | string | 图生视频的首帧和可选尾帧，均为 HTTPS URL。 |
| `image_urls`、`video_urls`、`audio_urls` | string[] | 参考素材的 HTTPS URL 数组，每次最多 10 张图、5 段视频和 5 段音频。 |
| `generate_audio` | boolean | 控制是否生成音频，显式的 `false` 会传给上游。 |
| `seed` | integer | 可省略。通用范围为 0 至 4294967295，官方 SandAI 渠道额外接受 `-1`。 |
| `enhance_prompt` | boolean | 官方 SandAI 渠道支持，将提示词增强开关传给上游。 |

创建成功响应示例。后续请求使用返回的 `id` 原值，按字符串保存。

```json
{
  "id": "task_example",
  "task_id": "task_example",
  "object": "video",
  "model": "magi-2",
  "status": "queued",
  "progress": 0,
  "created_at": 1793498400
}
```

## 2. 查询任务

```bash
TASK_ID='task_example'
curl --fail-with-body -sS "$BASE_URL/v1/videos/$TASK_ID" \
  -H "Authorization: Bearer $API_KEY"
```

| `status` | 客户端处理 |
| --- | --- |
| `queued`、`NOT_START` | 任务等待执行，稍后用同一 ID 再查询。 |
| `in_progress` | 任务正在生成，继续查询。 |
| `completed` | 生成成功。读取 `video_url` 或下载成片。 |
| `failed` | 任务已失败，停止轮询，读取 `error.message`。 |
| `unknown` | 网关尚未识别状态。保留任务 ID，稍后复查。 |

成功结果示例（节选）：

```json
{
  "id": "task_example",
  "object": "video",
  "model": "magi-2",
  "status": "completed",
  "progress": 100,
  "video_url": "https://media.example.com/result.mp4"
}
```

## 3. 下载成片

查询到 `completed` 后执行：

```bash
curl --fail -sS "$BASE_URL/v1/videos/$TASK_ID/content" \
  -H "Authorization: Bearer $API_KEY" \
  -o magi-2.mp4
```

## 常见错误

| 情况 | 处理 |
| --- | --- |
| 创建时收到 `invalid_request` | 检查时长、HTTPS 素材地址和模式。仅有尾帧、混用首帧与参考素材、文生视频缺少提示词都会被拒绝。 |
| 创建返回错误，但响应带有 `Location` | 用创建时的网关 Key 对该地址发起 `GET`。网关已保存这条任务。`/v1/videos` 的错误正文也会返回 `data.task_id`。 |
| 创建超时或返回 `5xx`，没有可查询的任务号 | 保留网关请求 ID 供管理员核对。自动重发可能再次生成视频并产生费用。 |
| 查询返回 HTTP 200，但 `status` 为 `failed` | HTTP 200 表示任务查询成功。生成失败原因在响应的 `error.message`。 |
| 下载接口提示任务未完成 | 先查询状态，等到 `completed` 后下载。 |
| 创建时收到 `task_persistence_failed` | 上游可能已接受任务。保留此次响应及网关请求 ID 供管理员核查，避免自动重复提交。 |

## 多实例升级与重复回执

从 `v1.0.33-1dfa1ba7f` 直接升级时，网关使用原有表、字段和索引。`tasks.status` 表示任务进度。首次扣费待处理、或已收到视频仍待结算时，任务显示为“进行中”，查询和下载沿用待处理响应。升级时可以保留现有 Redis 数据。

配置了 `LOG_SQL_DSN` 且两个库在同一 MySQL 写实例时，网关用主库连接同时提交消费日志及对应的处理进度。主库账号需要日志库 `logs` 表的 `SELECT` 和 `INSERT` 权限，参与事务的表须使用 InnoDB。启动时会检查实例、表引擎及所需权限。主库和日志库可以使用不同账号。

1. 暂停向旧节点分发视频创建、查询及下载请求，等待在途请求完成。覆盖通用视频、SandAI 原生、Ark 兼容及其他已启用的视频入口。
2. 停止所有旧节点的任务轮询和超时清理，等待已开始的轮询结束。最直接的做法是排空并停止旧进程。
3. 启动新版主节点，等待数据库迁移完成，再让新节点接管视频请求、任务轮询和计费重试。旧版已创建的任务沿用原任务 ID 和渠道。

如需回滚，先暂停新任务创建，让新版处理完仍在途的视频及待入账、待结算、待退款的记录，再恢复旧版任务处理。降至 v1.0.33 时暂停所有节点的新提交并停止写入进程，沿用当前运行目录、数据库、Redis 和密钥，运行当前二进制 `./new-api --prepare-rollback`。它会尝试用原渠道完成 Vertex Omni、TokenStack 任务和待结算收据；尚在上游执行或需人工核对的记录会返回非零退出码。处理完后重试，退出码 0 再切旧版。modelsell 回滚脚本在切换旧程序前自动执行这一步。

**SandAI 重复回执。** 同一上游地址和凭据重复返回同一回执时，新版复用已登记任务，释放本次重复预扣。旧节点排空后，新版主节点按任务主键分批将历史回执登记到已有的 `configurable_resource_states`。登记与批次进度一起提交。后续启动从上次的任务主键接续，可以补上回滚到旧版期间新创建的任务。基线任务未保存上游地址时，登记使用该渠道在升级时的地址并保存到已有任务私有数据，后续查询和轮询沿用该地址。若该渠道在升级前已换过地址，基线任务只能还原到升级时的配置。完整回执区分大小写，以原文摘要和上游账号区分归属。若历史上已有重复，数字回执只返回当前用户和网关 Key 有权访问的唯一匹配，遇到多条时返回 HTTP 409。请等主节点完成登记后，再给新版节点分发视频请求。

旧版在登记前扣费。如果旧进程还需服务其他业务，可以在排空其视频流量后，将同一 SandAI 上游账号的所有渠道切到 `sandai-official-magi-2-receipts` 并重新加载渠道配置。旧进程遇到此标识会拒绝向该渠道提交。切换仍需遵循上述轮询和流量交接顺序。以下 MySQL 示例中的 `123` 替换为实际渠道 ID。

```sql
UPDATE channels
SET setting = JSON_SET(setting, '$.protocol.profile_id', 'sandai-official-magi-2-receipts')
WHERE id IN (123)
  AND JSON_UNQUOTE(JSON_EXTRACT(setting, '$.protocol.profile_id')) = 'sandai-official-magi-2';
```

升级前已经发生的重复扣款，需要按消费日志和上游账单核对。
