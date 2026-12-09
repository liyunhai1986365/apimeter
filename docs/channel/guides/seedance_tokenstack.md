# TokenStack Seedance 渠道

## 渠道配置

部署包含 `seedance-tokenstack` 的网关后，在后台新建「可配置协议」渠道，视频模板选 `TokenStack Seedance`，Base URL 填 `https://corp.tokenstack.cc`，Key 填该线路的 TokenStack 令牌。用该令牌请求上游 `GET /v1/models`，把已开通的 Seedance 型号填入渠道模型。若使用对外模型别名，在渠道配置中把别名映射为上游返回的完整型号，并按对外模型名配置售价。

常规、Max、TX 线路可以分别建渠道。使用 A 线和 B 线素材库时各建一个渠道，分别配置对应线路的 Key。TokenStack 定义了各线路可用的型号、素材和分辨率。[TokenStack 对接文档](https://corp.tokenstack.cc/docs)

## 客户端调用

客户继续用本网关的域名和令牌。

| 客户端协议 | 创建 | 查询 | 视频地址 |
| --- | --- | --- | --- |
| OpenAI 视频 | `POST /v1/videos` | `GET /v1/videos/{id}` | `metadata.url`，或凭原网关令牌下载 `GET /v1/videos/{id}/content` |
| 火山视频 | `POST /api/v3/contents/generations/tasks` | `GET /api/v3/contents/generations/tasks/{id}` | `content.video_url` |

`/v1/videos` 支持以下首帧请求。网关把 `image` 转为 `first_frame`，将时长和分辨率送到上游。已有客户端也可用顶层 `seconds` 或 `duration` 指定时长，两者同时填写时以 `seconds` 为准。

```json
{
  "model": "doubao-seedance-2-0-260128",
  "prompt": "镜头缓缓拉远",
  "image": "https://your-cdn.example/frame.png",
  "metadata": {"duration": 8, "resolution": "720p", "watermark": false, "seed": 0}
}
```

火山入口保留 `content` 中的首尾帧、参考视频、参考音频和 `draft_task` 角色。两个入口都通过 TokenStack 的 `/api/v1/private/sd2/generations/tasks` 提交。OpenAI 入口返回网关任务 ID，火山入口创建时返回 TokenStack 的任务 ID。两者都可能以 `task_` 开头，客户端可保存创建接口返回的完整 `id`，在同一入口查询。网关始终用创建时的上游编号查询 TokenStack。取得 `volc_task_id` 后，用户也可以用火山入口和这个 `cgt-` 号查同一任务。支持样片的型号可在样片成功后用 `draft_task.id` 出正式片，网关会核对任务归属、原渠道、凭据和上游模型。

## 定价

按对外模型配置「表达式计费」可分别设置分辨率和参考视频档位。表达式读取下面三个网关根据实际发出参数计算的值。样片转正式片时会沿用原片的时长和参考视频档位，正式片按 1080p 计价。

| 表达式字段 | 值 |
| --- | --- |
| `param("tokenstack.resolution")` | `480p`、`720p`、`1080p`、`4k`，默认 `720p` |
| `param("tokenstack.has_video_input")` | 是否含参考视频 |
| `param("tokenstack.duration")` | 输出秒数，默认 `5`，常规和 Max 请求可为 `-1` |

以下数字为示例零售价。上线时用实际美元售价替换各档系数。

**常规和 Max。** 提交时按分辨率和时长估算输出 token。成功后 `p + c` 对应上游 `usage.total_tokens`，包含参考视频的用量。以下示例按低分辨率、1080p、4K 以及是否有视频输入选择每百万 token 的售价。

```text
(p + c) * (param("tokenstack.resolution") == "4k" ? (param("tokenstack.has_video_input") == true ? 1 : 2) : (param("tokenstack.resolution") == "1080p" ? (param("tokenstack.has_video_input") == true ? 3 : 5) : (param("tokenstack.has_video_input") == true ? 2 : 4)))
```

**TX。** 使用 `tx-seedance-2-0` 或 `tx-seedance-2-5` 的固定时长。以下示例将每秒售价乘以秒数，再按表达式单位换算。预扣使用请求时长，结算优先读取上游回报的时长。

```text
(response("duration") ?? param("tokenstack.duration") ?? 5) * (param("tokenstack.resolution") == "4k" ? 0.16 : (param("tokenstack.resolution") == "1080p" ? 0.08 : (param("tokenstack.resolution") == "480p" ? 0.02 : 0.04))) * 1000000
```

网关按本地分组倍率结算，任务失败时退还预扣。上游 `billing.charged` 的货币为人民币，采购对账可查看 TokenStack 控制台。若本地模型使用「固定按次」，客户按该次价扣费。

## 素材库

开通素材库的线路可以使用以下渠道 setting。客户通过本网关 `POST /?Action=…&Version=2024-01-01` 创建、查询、列出、更新和删除素材或素材组。获得可用素材后，在同一线路的视频 `content` 中使用 `asset://素材ID`。素材使用独立凭据时，视频引用需使用同一上游账号和 Key。

```json
{
  "protocol": {
    "profile_id": "seedance-tokenstack",
    "asset_library": {
      "backend": "ark-compatible",
      "auth_mode": "channel_key",
      "ark_compatible": {
        "endpoint_path": "/api/v1/private/sd2/assets",
        "api_version": "2024-01-01",
        "pagination": "page"
      }
    }
  }
}
```

`ProjectName` 和固定查询参数留空。仅接视频时，`protocol` 中只填 `profile_id` 即可。
