# Seedance 与 GPT 模型价格配置交接

## 在后台配置

1. 进入管理后台的系统设置，打开模型价格配置。先导出当前的 `billing_setting.billing_expr` 和 `billing_setting.billing_mode`，供核对和回退使用。
2. 按下方完整模型名逐项匹配，特别留意 `doubao`、`dreamina`、日期和 `-ep` 后缀。打开该模型的「阶梯计费」，切换到「表达式编辑器」，粘贴对应代码块里的全部内容并保存。提供的配置中，这 15 个模型的计费模式均已是 `tiered_expr`。
3. 批量操作时，以导出的完整配置为底稿，仅更新这 15 个同名键的表达式。回退时从备份中取出受影响模型的旧表达式，按模型恢复。
4. 先用下面的 `doubao-seedance-2-0-260128` 验收一笔有视频输入和一笔无视频输入的请求，再配置其余模型。GPT 长上下文价格需要业务确认，见文末。

## Seedance 验收

这 15 条公式沿用原配置的美元单价，按每百万**输出 token**计费。修正的是请求命中哪一档。原生 JSON 从顶层 `content` 识别参考视频，从 `resolution` 取分辨率。通用 `/v1/videos` JSON 优先看非空的 `metadata.content`，否则看 `metadata.video_url`。只有有效的非空视频 URL 才算视频输入。分辨率优先取非空白的 `size`，其次取 `metadata.resolution`。只上传参考图片也属于无视频输入档。

下表使用 `doubao-seedance-2-0-260128`。金额按分组倍率 1、实际输出 10,000 token 举例。

| 通用 JSON 请求里的计价字段 | 日志中的 `matched_tier` | 美元 / 百万输出 token | 示例金额 |
|---|---|---:|---:|
| `size="1080p"`，`metadata.video_url` 为有效视频地址 | `1080p_video_input` | 4.56 | $0.0456 |
| `size="1080p"`，仅有文本或参考图片 | `1080p_no_video_input` | 7.50 | $0.0750 |
| `metadata.resolution="4k"`，`metadata.content` 中有有效的 `video_url` 项，省略 `size` | `4k_video_input` | 2.40 | $0.0240 |

任务完成后，在消费日志中用请求或任务 ID 查到结算记录，核对命中档位、实际输出 token 和分组倍率。用「输出 token × 表中单价 ÷ 1,000,000 × 分组倍率」复算金额。后台仅输入 token 的价格预览没有请求体，验收视频档位时要使用带请求体的样例。

这 15 条表达式已通过 1,320 个本地 JSON 用例。验证范围包括对象和字符串形式的 `metadata`；表单上传和混合使用原生、通用字段的请求仍需单独验证。`doubao-seedance-2-0-mini-260615-max` 的现有公式已通过参考视频字段样例，本次只配置下面列出的 15 项。

## Seedance 逐模型公式

### doubao-seedance-2-0-260128

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_video_input", p * 0 + c * 2.4)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_video_input", p * 0 + c * 4.56)
  : tier("480_720p_video_input", p * 0 + c * 4.12)
)
: (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_no_video_input", p * 0 + c * 3.9)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_no_video_input", p * 0 + c * 7.5)
  : tier("480_720p_no_video_input", p * 0 + c * 6.77)
)
```

### doubao-seedance-2-0-260128-ep

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_video_input", c * 2.4)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_video_input", c * 4.3)
  : tier("480_720p_video_input", c * 4.7)
)
: (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_no_video_input", c * 4.0)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_no_video_input", c * 7.0)
  : tier("480_720p_no_video_input", c * 7.7)
)
```

### doubao-seedance-2-0-fast-260128

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input_output", p * 0 + c * 3.24)
: tier("480_720p_no_video_input_output", p * 0 + c * 5.45)
```

### doubao-seedance-2-0-fast-260128-ep

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input_output", c * 3.3)
: tier("480_720p_no_video_input_output", c * 5.6)
```

### doubao-seedance-2-0-mini-260615

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input", p * 0 + c * 2.06)
: tier("480_720p_no_video_input", p * 0 + c * 3.39)
```

### doubao-seedance-2-5-260628

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_video_input", p * 0 + c * 2.8)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_video_input", p * 0 + c * 6.77)
  : tier("480_720p_video_input", p * 0 + c * 6.18)
)
: (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_no_video_input", p * 0 + c * 4.56)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_no_video_input", p * 0 + c * 11.33)
  : tier("480_720p_no_video_input", p * 0 + c * 10.3)
)
```

### doubao-seedance-2-5-flash

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input", p * 0 + c * 4.12)
: tier("480_720p_no_video_input", p * 0 + c * 6.77)
```

### doubao-seedance-2-5-flash-261115

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input", p * 0 + c * 4.12)
: tier("480_720p_no_video_input", p * 0 + c * 6.77)
```

### dreamina-seedance-2-0-260128

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_video_input", p * 0 + c * 2.4)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_video_input", p * 0 + c * 4.7)
  : tier("480_720p_video_input", p * 0 + c * 4.3)
)
: (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_no_video_input", p * 0 + c * 4)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_no_video_input", p * 0 + c * 7.7)
  : tier("480_720p_no_video_input", p * 0 + c * 7)
)
```

### dreamina-seedance-2-0-ep

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_video_input", c * 2.4)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_video_input", c * 4.3)
  : tier("480_720p_video_input", c * 4.7)
)
: (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_no_video_input", c * 4.0)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_no_video_input", c * 7.0)
  : tier("480_720p_no_video_input", c * 7.7)
)
```

### dreamina-seedance-2-0-fast-260128

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input_output", p * 0 + c * 3.3)
: tier("480_720p_no_video_input_output", p * 0 + c * 5.6)
```

### dreamina-seedance-2-0-fast-ep

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input_output", c * 3.3)
: tier("480_720p_no_video_input_output", c * 5.6)
```

### dreamina-seedance-2-0-mini-260615

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input", p * 0 + c * 2.1)
: tier("480_720p_no_video_input", p * 0 + c * 3.5)
```

### dreamina-seedance-2-5-260628

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_video_input", p * 0 + c * 2.9)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_video_input", p * 0 + c * 7)
  : tier("480_720p_video_input", p * 0 + c * 6.4)
)
: (
  (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "4k" ? tier("4k_no_video_input", p * 0 + c * 4.7)
  : (
  param("content.#") != nil
    ? (param("resolution") ?? "")
    : (trim(param("size") ?? "") != ""
      ? param("size")
      : (param("metadata.@fromstr.resolution") ?? ""))
) == "1080p" ? tier("1080p_no_video_input", p * 0 + c * 11.7)
  : tier("480_720p_no_video_input", p * 0 + c * 10.7)
)
```

### dreamina-seedance-2-5-flash-261115

```expr
(
  let urls = param("content.#") != nil
    ? param('content.#(type=="video_url")#.video_url.url')
    : (param("metadata.@fromstr.content.#") ?? 0) > 0
      ? param('metadata.@fromstr.content.#(type=="video_url")#.video_url.url')
      : param("metadata.@fromstr.video_url");
  any(flatten([urls]), { type(#) == "string" && trim(#) != "" })
)
? tier("480_720p_video_input", p * 0 + c * 4.3)
: tier("480_720p_no_video_input", p * 0 + c * 7)
```

## GPT 长上下文缓存写入（待确认）

模型为 `gpt-6.2-astra`。现有配置在 `len <= 272000` 时对 12 小时缓存写入收 $20/百万 token，超过该边界后，长档公式漏掉了已单独拆出的 `cc12h`。请先确认长档的 12 小时写入单价。**仅当长档也收 $20/百万 token 时**，在该模型的表达式编辑器中使用下式。

```expr
len <= 272000
  ? tier("standard", p * 8 + c * 40 + cr * 0.4 + cc * 10 + cc12h * 20)
  : tier("long_context", p * 16 + c * 60 + cr * 0.8 + cc * 10 + cc12h * 20)
```

验收时按倍率 1，对同一组用量分别设置总输入 272,000 和 272,001 token，其中都含 1,000 个 12 小时写入 token。前者应命中 `standard`，后者应命中 `long_context`，两档的 **12 小时写入分项**均为 $0.0200。其余输入和输出按各自单价另算。
