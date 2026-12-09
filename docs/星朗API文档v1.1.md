# 星朗API文档v1.1

## 前置说明

- **Base URL**：`https://ai.drawstar.tech/sand`
- **认证方式**：Bearer Token（在控制台「API 令牌」页面创建并复制，即示例中的 `sk-xxx`）；示例中 `{task_id}`、`{asset_id}` 等占位符请替换为实际值
- **计费**：按请求视频秒数计价，预扣即最终结算；单价以控制台定价为准，生成失败全额退回。离线批量（见下文）按成功行结算、失败行退回
- **令牌分组**：令牌分组可选 `auto`（自动分组）或固定分组。`auto` 按请求自动路由到第一个拥有该模型可用渠道的分组，并享受分组定价折扣；固定分组即指定的单一折扣分组，按该分组的定价计费

## 可用模型

| 模型 | 说明 | 分辨率 | 时长（秒） |
|---|---|---|---|
| xinglang3.5 | 星朗视频模型，支持参考素材生视频及 Ark 兼容模式下的首尾帧生视频 | 1080p | 4-30 |
| xinglang3.5-batch | 离线批量模式专用，单次提交多个生成请求，参数与 xinglang3.5 一致 | 1080p | 4-30 |
| magi-2 | 与 xinglang3.5 等价，参数与计费完全一致 | 1080p | 4-30 |
| magi-2-batch | 与 xinglang3.5-batch 等价，参数与计费完全一致 | 1080p | 4-30 |

## 创建任务

创建视频生成任务的接口为：

```text
POST https://ai.drawstar.tech/sand/compatible/ark/api/v3/contents/generations/tasks
```

调用示例：

```bash
curl -X POST https://ai.drawstar.tech/sand/compatible/ark/api/v3/contents/generations/tasks \
  -H "Authorization: Bearer sk-xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "xinglang3.5",
    "content": [
      {"type": "text", "text": "一只橘猫在窗台上晒太阳，镜头缓慢推近"}
    ],
    "duration": 4,
    "ratio": "16:9",
    "resolution": "1080p",
    "generate_audio": true
  }'
```

创建成功后返回**平台任务 ID**，保存该字符串用于查询：

```json
{"id": "task_xxxxxxxx"}
```

| 参数 | 必填 | 说明 |
|---|---|---|
| model | 是 | `xinglang3.5` 或 `magi-2`（二者等价） |
| content | 是 | 1–21 个内容项。纯文本请求须有一个非空 `text` 项；含媒体时文本可省略，最多一个文本项，最多 15,000 个 Unicode 字符 |
| duration | 否 | 输出时长，4–30 的整数，默认 5 秒；不支持 `-1` 智能时长 |
| ratio | 否 | `21:9` / `16:9` / `4:3` / `1:1` / `3:4` / `9:16`，默认 `16:9`；不支持 `adaptive` |
| resolution | 否 | 仅支持 `1080p`，默认 `1080p` |
| generate_audio | 否 | 布尔值，默认 `true`；控制输出音轨 |
| enhance_prompt | 否 | 布尔值；省略时采用模型默认的提示词增强配置 |
| seed | 否 | 整数；省略或 `-1` 为随机，0–4294967295 为固定种子 |

不要发送 `watermark`（包括 `false`）、`draft`、`return_last_frame`、`callback_url` 等未支持的生成参数。星朗的比例和时长规则与豆包不同，不能直接套用豆包的智能时长或首帧比例规则。

## 查询任务

查询视频生成任务的接口为：

```text
GET https://ai.drawstar.tech/sand/compatible/ark/api/v3/contents/generations/tasks/{task_id}
```

调用示例：

```bash
curl https://ai.drawstar.tech/sand/compatible/ark/api/v3/contents/generations/tasks/task_xxxxxxxx \
  -H "Authorization: Bearer sk-xxx"
```

成功响应示例：

```json
{
  "id": "task_xxxxxxxx",
  "status": "succeeded",
  "created_at": 1795478400,
  "content": {
    "video_url": "https://example.com/result.mp4?signature=example",
    "urlExpiresAt": "2026-12-02T05:00:00.000Z"
  },
  "usage": { "seconds": 28 }
}
```

- `queued` / `running`：继续查询，建议间隔 10 秒
- `succeeded`：读取 `content.video_url` 下载视频；签名链接有时效，`content.urlExpiresAt`（ISO 8601）为链接失效时间，链接过期后再次查询会自动返回刷新后的新链接。`usage.seconds` 为本次生成的实际用量秒数（上游实际交付时长优先，缺省时为请求声明的时长），仅成功态返回
- `failed`：停止查询，读取 `error.message`

**响应丢失时不要盲目重新提交**：504（网关超时）表示请求未抵达任务创建环节，任务未创建、未扣费，可直接重试；其余情形（请求已受理但响应丢失，如客户端超时）重复提交会创建多个收费任务，已拿到平台任务 ID 时继续查询，没有拿到 ID 时先联系管理员核对任务记录。

## 参考素材与首尾帧

`content` 内容项格式：

| type | 素材字段 | role | 数量限制 |
|---|---|---|---|
| text | `text` 字符串 | 不填写 | 最多 1 项 |
| image_url | `image_url.url` | `reference_image` / `first_frame` / `last_frame` | 普通参考图最多 10 张；首尾帧各最多 1 张 |
| video_url | `video_url.url` | `reference_video` | 最多 5 个视频，单个 2–30 秒，合计不超过 30 秒 |
| audio_url | `audio_url.url` | `reference_audio` | 最多 5 个音频，单个 2–30 秒，合计不超过 30 秒 |

素材 `url` 支持公网素材链接（公开可下载即可）、Base64 编码的图片和音频，以及 `asset://素材ID` 引用，详见下方「素材引用方式」。

普通多模态参考示例：

```json
{
  "model": "xinglang3.5",
  "duration": 5,
  "ratio": "16:9",
  "resolution": "1080p",
  "content": [
    {"type": "text", "text": "参考图片中的人物，在参考视频的场景中行走，背景使用参考音频"},
    {"type": "image_url", "role": "reference_image", "image_url": {"url": "https://example.com/person.png"}},
    {"type": "video_url", "role": "reference_video", "video_url": {"url": "https://example.com/scene.mp4"}},
    {"type": "audio_url", "role": "reference_audio", "audio_url": {"url": "https://example.com/music.mp3"}}
  ]
}
```

首尾帧示例（需要平台渠道启用 Ark 兼容模式）：

```json
{
  "model": "xinglang3.5",
  "duration": 5,
  "ratio": "16:9",
  "content": [
    {"type": "text", "text": "从清晨海岸平滑过渡到傍晚海岸"},
    {"type": "image_url", "role": "first_frame", "image_url": {"url": "https://example.com/first.png"}},
    {"type": "image_url", "role": "last_frame", "image_url": {"url": "https://example.com/last.png"}}
  ]
}
```

可以仅传首帧，也可以首尾帧同时传入；不能仅传尾帧。首尾帧不能与普通参考图、参考视频、参考音频混用。普通参考图建议始终显式填写 `role: "reference_image"`。

## 素材引用方式

参考素材支持三种引用方式，按素材情况任选：

| 方式 | 写法 | 说明 |
|---|---|---|
| HTTPS 直链 | `"url": "https://..."` | 上游原生支持，三种素材类型均可。要求公开可下载：最长 8192 字符，允许签名参数，不依赖 Cookie 或额外请求头 |
| Base64 | `"url": "data:<MIME>;base64,<...>"` | 仅创建任务接口（Ark 兼容路径）的图片和音频支持；整个请求 JSON 不超过 64,000,000 字节，其中非媒体部分不超过 2 MiB |
| 素材 ID | `"url": "asset://<id>"` | 先通过下方「手动上传素材」上传获得 ID；素材必须属于提交任务渠道的同一厂商组织，不同渠道的素材 ID 不能假定通用 |

Base64 图片示例（替换为真实内容）：

```json
{"type": "image_url", "role": "reference_image", "image_url": {"url": "data:image/png;base64,<图片Base64内容>"}}
```

格式与大小限制由上游执行：图片小于 30,000,000 字节，视频不超过 200,000,000 字节且单个 2–30 秒，音频不超过 15,000,000 字节且单个 2–30 秒；图片单边 16–10,000 像素。

## 手动上传素材（可选）

HTTPS 直链和 Base64 素材可直接在任务中引用，无需预先上传。若需要固定素材跨任务复用、或素材只有本地文件没有公网下载地址，也可以先把文件手动上传为素材，再在任务中以 `asset://素材ID` 引用；同一素材只需上传一次。

上传素材的接口为（`multipart/form-data` 单文件字段 `file`）：

```text
POST https://ai.drawstar.tech/sand/v1/assets?model=xinglang3.5
```

调用示例：

```bash
curl -X POST "https://ai.drawstar.tech/sand/v1/assets?model=xinglang3.5" \
  -H "Authorization: Bearer sk-xxx" \
  -F "file=@./reference.png"
```

成功返回上游素材 ID：

```json
{"id": 123456}
```

也可以查询与删除本账号上传的素材（`model` 查询参数同样必填）：

```bash
# 查询素材下载地址（url 为签名地址，有效期 60 分钟；为空串表示暂无可用地址）
curl "https://ai.drawstar.tech/sand/v1/assets/{asset_id}?model=xinglang3.5" \
  -H "Authorization: Bearer sk-xxx"

# 删除素材（删除后不能再用于新任务，且不可恢复）
curl -X DELETE "https://ai.drawstar.tech/sand/v1/assets/{asset_id}?model=xinglang3.5" \
  -H "Authorization: Bearer sk-xxx"
```

- `model` 查询参数必填，用于选择渠道，与提交任务使用的模型一致即可
- 格式、大小与时长限制由上游执行：图片小于 30,000,000 字节，视频上游上限 200,000,000 字节（本站代理默认 100 MB，以较小者为准），音频不超过 15,000,000 字节，视频/音频单个 2–30 秒
- 上传为同步完成，返回即已入库；素材归属记录到当前账号，`asset://<素材ID>` 引用必须属于提交任务渠道的同一厂商组织
- 查询与删除仅限本账号手动上传的素材，他人素材返回 403

## Ark Python SDK

使用火山方舟官方 SDK（`pip install arkruntime`），base_url 换成本站地址、api_key 换成平台令牌即可：

```python
import os
from arkruntime import Ark

client = Ark(
    base_url="https://ai.drawstar.tech/sand/compatible/ark/api/v3",
    api_key=os.environ["XINGXING_API_KEY"],  # 平台令牌
    max_retries=0,
)
job = client.content_generation.tasks.create(
    model="xinglang3.5",
    content=[{"type": "text", "text": "一只橘猫在窗台上晒太阳"}],
    duration=4,
    ratio="16:9",
    resolution="1080p",
)
print(job.id)
# 间隔约 5-10 秒查询，直至 succeeded 或 failed。
result = client.content_generation.tasks.get(task_id=job.id)
print(result.status)
```

## Sand 原生格式

Sand 官方原生格式（字段为驼峰命名）。已有 Sand 官方接口接入的调用方可选用原生格式。

### 创建任务

创建任务的接口为：

```text
POST https://ai.drawstar.tech/sand/v2/generations
```

调用示例：

```bash
curl -X POST https://ai.drawstar.tech/sand/v2/generations \
  -H "Authorization: Bearer sk-xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "xinglang3.5",
    "parts": [
      {"type": "text", "text": "海浪拍打礁石，镜头缓慢推进"},
      {"type": "reference_image", "image": {"url": "https://example.com/coast.png"}}
    ],
    "duration": 5,
    "aspectRatio": "16:9",
    "resolution": "1080p",
    "generateAudio": true
  }'
```

成功返回任务 ID：

```json
{"id": "task_xxxxxxxx"}
```

| 参数 | 必填 | 说明 |
|---|---|---|
| model | 是 | `xinglang3.5` 或 `magi-2`（二者等价） |
| parts | 是 | 1–21 个内容项，恰好一个非空 `text` 项（≤15,000 字符）；不接受 `role` 字段 |
| duration | 否 | 输出时长，4–30 的整数，默认 5 秒 |
| aspectRatio | 否 | `21:9` / `16:9` / `4:3` / `1:1` / `3:4` / `9:16`，默认 `16:9` |
| resolution | 否 | 仅支持 `1080p`，默认 `1080p` |
| generateAudio | 否 | 布尔值，默认 `true`；控制输出音轨 |
| enhancePrompt | 否 | 布尔值；省略时采用模型默认的提示词增强配置 |
| seed | 否 | 整数；省略或 `-1` 为随机，0–4294967295 为固定种子 |

`parts` 内容项四类（原生格式不支持首尾帧）：

| type | 素材字段 | 数量限制 |
|---|---|---|
| text | `text` 字符串 | 恰好 1 项 |
| reference_image | `image.url` 或 `image.assetId` | 最多 10 张 |
| reference_video | `video.url` 或 `video.assetId` | 最多 5 个，单个 2–30 秒，合计不超过 30 秒 |
| reference_audio | `audio.url` 或 `audio.assetId` | 最多 5 个，合计不超过 30 秒 |

每个媒体项恰好设置 `url`（HTTPS 直链或 `asset://素材ID`）或 `assetId`（纯数字字符串）之一，两者不可同时出现。同样不要发送 `watermark` 等未支持的生成参数。响应丢失时，不要自动重新提交。

### 查询任务

查询任务的接口为：

```text
GET https://ai.drawstar.tech/sand/v2/generations/{task_id}
```

调用示例：

```bash
curl https://ai.drawstar.tech/sand/v2/generations/task_xxxxxxxx \
  -H "Authorization: Bearer sk-xxx"
```

成功响应示例：

```json
{
  "id": "task_xxxxxxxx",
  "status": "succeeded",
  "createdAt": "2026-12-02T04:00:00.000Z",
  "output": {"videoUrl": "https://example.com/result.mp4?signature=example", "urlExpiresAt": "2026-12-02T05:00:00.000Z"},
  "usage": {"seconds": 5}
}
```

- `queued` / `processing`：继续查询，建议间隔 10 秒
- `succeeded`：读取 `output.videoUrl` 下载视频，签名链接有时效，`output.urlExpiresAt`（ISO 8601）为链接失效时间，链接过期后再次查询会自动返回刷新后的新链接；`usage.seconds` 为本次生成的实际用量秒数，仅成功态返回
- `failed`：停止查询，读取 `error.message`。官方的取消/过期任务在本站统一以 `failed` 呈现

## 离线批量

离线批量用于一次性提交多个生成请求（最多 10000 行），由上游排队离线完成，适合大批量素材生产。批量接口与 Sand 官方 `/v2/batches` 形态一致，使用 `xinglang3.5-batch`（或等价的 `magi-2-batch`）模型。

**计费**：提交时按所有行 `duration` 之和预扣；批次完成后按成功行结算，失败行自动退回，全部行失败则全额退回。批次超过完成窗口仍未完成时视为失败，全额退款。批次本身不支持取消。

### 创建批量任务

创建批量任务的接口为（`multipart/form-data`）：

```text
POST https://ai.drawstar.tech/sand/v2/batches
```

| 表单字段 | 必填 | 说明 |
|---|---|---|
| file | 是 | JSONL 请求清单文件（UTF-8 文本），1–10000 行，单文件不超过 16 MB |
| model | 是 | `xinglang3.5-batch` 或 `magi-2-batch`（二者等价） |
| completion_window | 否 | 完成窗口，1–168 的整数（小时），默认 `72` |

JSONL 清单即 curl 示例中的 `batch.jsonl`，每行一个请求，将下方内容保存为文件后上传：

```json
{"custom_id": "job-0001", "body": {"prompt": "海浪拍打礁石，镜头缓慢推进", "duration": 5}}
{"custom_id": "job-0002", "body": {"prompt": "城市夜景延时", "duration": 8, "ratio": "21:9"}}
```

- `custom_id`：必填，1–64 个字符，批内唯一，用于在结果中回溯对应请求
- `body`：必填，与单次生成请求参数一致（`prompt`、`duration`、`ratio`、`resolution`、`generateAudio` 等），无需再写 `model`

调用示例（`file` 字段指向上面保存的 JSONL 文件）：

```bash
curl -X POST https://ai.drawstar.tech/sand/v2/batches \
  -H "Authorization: Bearer sk-xxx" \
  -F "model=xinglang3.5-batch" \
  -F "completion_window=72" \
  -F "file=@./batch.jsonl;type=application/x-ndjson"
```

创建成功后返回**平台任务 ID**（同时是批次 ID），保存该字符串用于查询与下载：

```json
{"id": "task_xxxxxxxx"}
```

提交阶段校验失败（JSONL 格式错误、`custom_id` 重复或超长、行数超限等）任务未创建、不产生扣费。

### 查询批量任务

```text
GET https://ai.drawstar.tech/sand/v2/batches/{task_id}
```

调用示例：

```bash
curl https://ai.drawstar.tech/sand/v2/batches/task_xxxxxxxx \
  -H "Authorization: Bearer sk-xxx"
```

响应示例（运行中）：

```json
{
  "id": "task_xxxxxxxx",
  "status": "running",
  "createdAt": "2026-12-08T04:00:00.000Z",
  "progress": {"total": 1000, "completed": 300, "running": 50, "pending": 650, "succeeded": 280, "failed": 20}
}
```

响应示例（已完成）：

```json
{
  "id": "task_xxxxxxxx",
  "status": "finished",
  "createdAt": "2026-12-08T04:00:00.000Z",
  "finishReason": "completed",
  "progress": {"total": 1000, "completed": 1000, "running": 0, "pending": 0, "succeeded": 980, "failed": 20},
  "result": {"lineCount": 1000, "totalSeconds": 5200, "succeeded": 980, "failed": 20, "succeededSeconds": 5096}
}
```

- `running`：继续查询，建议间隔 30–60 秒
- `finished`：读取 `finishReason`；`completed` 可下载结果清单，`expired` 表示超过完成窗口未完成。`result.succeededSeconds` 为实际结算的成功行秒数
- 批次失败（如上游额度暂停）时返回 `finished` 并附 `error.message`

### 下载批量结果

```text
GET https://ai.drawstar.tech/sand/v2/batches/{task_id}/result
```

返回 `application/x-ndjson` 流，每行对应一个请求（仅批次完成后可下载，可重复下载）：

```json
{"custom_id": "job-0001", "task_id": "7001", "status": "succeeded", "output": {"videoUrl": "https://example.com/a.mp4?signature=example"}, "error": null, "completedAt": "2026-12-08T05:00:00.000Z"}
{"custom_id": "job-0002", "task_id": null, "status": "failed", "output": null, "error": {"code": "content_policy", "message": "内容不符合政策"}, "completedAt": "2026-12-08T05:00:01.000Z"}
```

- `status: succeeded`：读取 `output.videoUrl` 下载视频，链接 30 天有效
- `status: failed`：读取 `error.code` / `error.message`，该行费用已自动退回
- 也可在控制台「任务记录」中直接下载结果文件

## 错误响应

错误使用以下结构：

```json
{"error":{"code":"server_error","message":"错误原因"}}
```

- 任务提交阶段失败（400/401/422/429/451/502/504）时任务均**未创建、不产生扣费**
- 触发限流（429）时 `message` 固定为「当前分组上游负载已饱和，请稍后再试」
