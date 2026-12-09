# Sand 官方与星朗渠道配置和调用

## 在后台创建两条渠道

在默认主题的「渠道」新建平台渠道，类型选「可配置协议」（999）。两套协议都支持客户端模型名 `magi-2`。希望分别验收时，为两个渠道和测试令牌分别指定可用分组，例如 `sand-official` 和 `xinglang`。生产共用分组时，使用现有渠道优先级和模型映射分配流量。下面的分组、账号标签、别名和价格都是配置示例。

| 后台字段 | Sand AI 官方 | 星朗 v1.1 |
| --- | --- | --- |
| 名称 | Sand AI | 星朗 Sand |
| 协议预设 | `sandai-official-magi-2` | `sand-xinglang-v1` |
| Base URL | `https://api.sandai.cn` | `https://ai.drawstar.tech/sand` |
| 密钥 | 已开通相应服务的官方组织 Key | 星朗分配的 Key |
| Sand 上游账号 ID | 例 `sand-prod-org-1` | 例 `xinglang-prod-1` |
| 启用 Sand Ark 操作 | 默认开启 | 默认关闭。需要 Ark SDK 或首尾帧时开启 |
| 模型 | `magi-2,sand-offline` | `magi-2,xinglang3.5,magi-2-batch,xinglang3.5-batch`，按已开通模型填写 |
| 模型映射 | 本例填 `{"sand-offline":"magi-2"}` | 与上游同名时留空 |
| 分组 | `sand-official` | `xinglang` |
| 素材后端 | 跟随视频渠道 | 跟随视频渠道 |
| 各操作路径 | 全部留空继承预设 | 全部留空继承预设 |

同一供应商组织的渠道和 Key 填相同的账号 ID。独立账号使用不同值。该标识用于回执去重、素材归属及官方组织的查询退避，填错可能把独立账号当作同一账号。省略时按凭据摘要划分，轮换 Key 的场景应预先配置稳定标识。上游 Key 仅填在渠道服务端。下面所有客户端示例均使用网关令牌。

经典主题可在可配置协议渠道的协议 JSON 字段直接填写同样的设置，例如 `{"profile_id":"sand-xinglang-v1","sand":{"account_id":"xinglang-prod-1","ark_enabled":false,"paths":{"native_query":"/jobs/{id}"}}}`。沿用星朗默认查询路径时将 `paths` 填为 `{}`。默认主题提供独立字段和历史读取迁移面板。

在模型定价中为每个公开模型配置价格。在线视频可以沿用现有计价或配置时长表达式，例如 `tier("seconds", float(param("duration") ?? 5) * 100000)`。批量模型在「模型固定价格」中填写每秒的单价，按每行的时长、组倍率与额度换算率预留。按秒单价示例为 `0.001`，并非供应商报价。本例为官方批量单独建了 `sand-offline` 别名，以便在线和离线分别定价。星朗两种批量别名都开放时，应分别配置价格。官方批量还需供应商为该组织开通离线服务。

### 操作路径

Base URL 可以带公共前缀。每个覆盖值以 `/` 开头，查询、删除、结果路径各含一个独立的 `{id}` 路径段。星朗的 `?model=...` 由协议适配器按模型映射生成。覆盖只影响向上游发送的路径，客户端入口保持下表的网关路径。

| 后台操作字段 | 默认相对路径 |
| --- | --- |
| `native_create` | `/v2/generations` |
| `native_query` | `/v2/generations/{id}` |
| `ark_create` | `/compatible/ark/api/v3/contents/generations/tasks` |
| `ark_query` | `/compatible/ark/api/v3/contents/generations/tasks/{id}` |
| `asset_upload` | `/v1/assets` |
| `asset_query` | `/v1/assets/{id}` |
| `asset_delete` | `/v1/assets/{id}` |
| `batch_create` | `/v2/batches` |
| `batch_query` | `/v2/batches/{id}` |
| `batch_result` | `/v2/batches/{id}/result` |

## 从客户端调用

以下命令使用 Bash、curl 和 jq，`GATEWAY` 为网关根地址，`GATEWAY_KEY` 为目标分组的网关令牌。查询、引用和下载使用创建时的网关令牌及返回的公开 ID。把 `reference.png` 换成实际文件。单视频的网络超时或损坏回包可能发生在上游已经创建任务之后，请保存网关请求 ID 和已返回的 Location 供查询和核对。

```bash
export GATEWAY='https://gateway.example.com'
export GATEWAY_KEY='替换为网关令牌'
auth=(-H "Authorization: Bearer $GATEWAY_KEY")
json=(-H 'Content-Type: application/json')
```

### 原生、Ark 和通用视频

```bash
# 两个预设都可使用该原生请求。官方要求 duration 和 aspectRatio。
id=$(curl -fsS "${auth[@]}" "${json[@]}" "$GATEWAY/v2/generations" \
  -d '{"model":"magi-2","parts":[{"type":"text","text":"海边日出"}],"duration":5,"aspectRatio":"16:9","seed":0,"generateAudio":false}' | jq -er .id)
curl -fsS "${auth[@]}" "$GATEWAY/v2/generations/$id" | jq '{status,output}'

# 开启 Ark 的渠道。查询成功时读取 content.video_url。
ark='/compatible/ark/api/v3/contents/generations/tasks'
id=$(curl -fsS "${auth[@]}" "${json[@]}" "$GATEWAY$ark" \
  -d '{"model":"magi-2","content":[{"type":"text","text":"海边日出"}],"duration":5,"ratio":"16:9","generate_audio":false,"seed":0}' | jq -er .id)
curl -fsS "${auth[@]}" "$GATEWAY$ark/$id" | jq '{status,content}'

# 每次循环各创建一个任务。下载命令在查询显示完成后执行。
for route in /v1/videos /v1/video/generations; do
  id=$(curl -fsS "${auth[@]}" "${json[@]}" "$GATEWAY$route" \
    -d '{"model":"magi-2","prompt":"海边日出","seconds":"5","seed":0,"generate_audio":false}' | jq -er '.id // .data.task_id')
  curl -fsS "${auth[@]}" "$GATEWAY$route/$id"
  # curl -fS "${auth[@]}" "$GATEWAY/v1/videos/$id/content" -o "$id.mp4"
done
```

原生查询成功时，视频地址在 `output.videoUrl`。直接访问已签名的成片链接只需该 URL。网关下载入口会用历史渠道刷新签名。星朗原生允许省略时长和比例，网关按 5 秒、16:9 发送，并移除 `watermark`（包括显式 false）。仅原生模式支持带提示词的普通参考素材，首尾帧需启用 Ark。直接使用 Ark SDK 的例子如下。

```python
import os
from volcenginesdkarkruntime import Ark

with Ark(api_key=os.environ["GATEWAY_KEY"],
         base_url=os.environ["GATEWAY"] + "/compatible/ark/api/v3",
         max_retries=0) as client:
    job = client.content_generation.tasks.create(
        model="magi-2", content=[{"type": "text", "text": "海边日出"}],
        duration=5, ratio="16:9")
    state = client.content_generation.tasks.get(task_id=job.id)
    if state.status == "succeeded":
        print(state.content.video_url)
```

共享入口 `/api/v3/contents/generations/tasks` 依据模型、分组及渠道能力分发给 Seedance 或已启用 Ark 的 Sand 渠道。`/sand/magi-2/{text-to-video,image-to-video,reference-to-video}` 和 `/requests/{id}/status` 使用 Higgsfield、ModelSell 的原生契约。

### 上传素材、引用、查询和删除

```bash
query=''                         # 官方，无需 model
# query='?model=xinglang3.5'     # 星朗，每个操作均使用同一公开模型
asset=$(curl -fsS "${auth[@]}" "$GATEWAY/v1/assets$query" \
  -F 'file=@reference.png' | jq -er '.id | tostring')
curl -fsS "${auth[@]}" "$GATEWAY/v1/assets/$asset$query"
```

原生 `parts` 中可放 `{"type":"reference_image","image":{"assetId":"公开素材ID"}}` 并保留一个 `text`。Ark `content` 中可放 `{"type":"image_url","role":"reference_image","image_url":{"url":"asset://公开素材ID"}}`。网关按归属将公开素材号翻译成完整的上游十进制 ID。同一账号外的素材不能互用。使用完毕后删除。

```bash
curl -fsS -X DELETE "${auth[@]}" "$GATEWAY/v1/assets/$asset$query"
```

### 离线批量

官方使用每行的公开模型名。相同请求重试时复用本次的 `Idempotency-Key` 和原文件。运行中可以多次下载部分结果，暂时没有完成行时文件可以为空。

```bash
cat > official.jsonl <<'JSONL'
{"custom_id":"clip-5","body":{"model":"sand-offline","parts":[{"type":"text","text":"海边日出"}],"duration":5,"aspectRatio":"16:9"}}
{"custom_id":"clip-8","body":{"model":"sand-offline","parts":[{"type":"text","text":"潮水退去"}],"duration":8,"aspectRatio":"16:9"}}
JSONL
id=$(curl -fsS "${auth[@]}" "$GATEWAY/v2/batches" \
  -H 'Idempotency-Key: example-official-001' -F 'completionWindow=72h' \
  -F 'file=@official.jsonl' | jq -er .id)
```

星朗用表单模型和小时数，完成后下载清单。星朗批量创建结果未知时保留回执和请求号供核对。

```bash
cat > xinglang.jsonl <<'JSONL'
{"custom_id":"clip-5","body":{"prompt":"海边日出","duration":5}}
{"custom_id":"clip-8","body":{"prompt":"潮水退去","duration":8}}
JSONL
id=$(curl -fsS "${auth[@]}" "$GATEWAY/v2/batches" \
  -F 'model=xinglang3.5-batch' -F 'completion_window=72' \
  -F 'file=@xinglang.jsonl' | jq -er .id)
```

两家均用下列接口读取对应批次。

```bash
curl -fsS "${auth[@]}" "$GATEWAY/v2/batches/$id"
curl -fS "${auth[@]}" "$GATEWAY/v2/batches/$id/result" -o "$id.jsonl"
```

按 `custom_id` 关联结果。例中费率若为每秒 500 quota，网关共预留 6,500。星朗正常完成且只有 8 秒成功时，净扣 4,000、退回 2,500。星朗整批过期时按协议全退。官方在供应商侧按行派发扣费，余额暂停会体现在 `pause`。对网关用户，先按输入清单预留，终态按完整清单的成功行结算。官方过期时已成功的 8 秒仍净扣 4,000。官方上限为 50,000 行、200 MiB，星朗为 10,000 行、16 MB。

## 供应商换址

1. **只换域名或公共前缀**。编辑原渠道的 Base URL，保留同一组织的账号 ID，保存。新提交立即按新配置发送。已发出的创建请求和历史资源继续使用发送时的读配置。
2. **只换查询路径**。Base URL 保持原值，在原渠道改对应的 `native_query`、`ark_query`、`asset_query` 或 `batch_query`。例如 `/jobs/{id}/state`。如果结果下载也换路径，单独改 `batch_result`。保存后用新任务检查。
3. **旧地址停服**。先在原渠道保存新地址、相对路径及相同账号 ID。使用「迁移历史读取地址」按资源逐个录入公开 ID 和类型 `video`、`asset` 或 `batch`。历史原凭据须能在目标地址读到该资源。换 Key 时同时验证目标渠道凭据。迁移只影响选中的资源，已迁移的历史读取继续用原凭据。校验失败时资源保留原读配置，保留请求号核对。若旧 Key 已被撤销，需供应商恢复该凭据的读取能力或协助确认归属。具有渠道敏感写权限的管理员也可调用相同管理入口。

```bash
curl -fsS "$GATEWAY/api/channel/$CHANNEL_ID/sand/migrate-read" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN" -H "New-Api-User: $ADMIN_USER_ID" \
  -H 'Content-Type: application/json' -d '{"kind":"video","id":"替换为公开任务ID"}'
```

协议依据见[官方 API 参考](https://platform.sandai.cn/docs/api-keys/)和[星朗 v1.1](../../星朗API文档v1.1.md)。
