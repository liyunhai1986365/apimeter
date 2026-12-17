-- MySQL 5.7.8+。库名沿用项目导出脚本，按部署替换 modelsell-log 和 modelsell。
SET NAMES utf8mb4;
SET SESSION time_zone = '+08:00';
SET @user_id = NULL;                 -- 改为客户的数字用户 ID
SET @start_time = '2026-12-01 00:00:00';
SET @end_time   = '2026-12-13 00:00:00'; -- 不含结束时刻
SET @model_pattern = NULL;           -- 默认图片接口、异步图片任务、名称含 image 和 Nano Banana 系列。非空时仅按模型匹配
SET @historical_quota_per_usd = NULL; -- 无任务快照且换算率曾变更时，按配置生效时段查询并填入当时的值
SET @site_quota_per_usd = (
    SELECT CAST(`value` AS DECIMAL(32,12)) FROM `modelsell`.options WHERE `key` = 'QuotaPerUnit'
);
-- 当前配置仅用于对照。模型名可能含点号、斜杠或引号，查 JSON 时按完整键匹配。
SELECT MAX(IF(`key` = 'billing_setting.billing_mode', `value`, NULL)),
       MAX(IF(`key` = 'billing_setting.billing_expr', `value`, NULL))
INTO @current_modes, @current_exprs
FROM `modelsell`.options
WHERE `key` IN ('billing_setting.billing_mode', 'billing_setting.billing_expr') AND JSON_VALID(`value`);

-- 每行一笔消费或退款，按各自入账时间筛选。退款不重复累计任务 Token。
SELECT
    q.id AS `日志ID`, FROM_UNIXTIME(q.created_at) AS `北京时间`,
    q.user_id AS `客户ID`, q.model_name AS `模型`, q.channel_id AS `渠道ID`,
    q.request_id AS `请求ID`, q.upstream_request_id AS `上游请求ID`, q.task_id AS `任务ID`,
    IF(q.log_type = 2, '消费', '退款') AS `账目类型`,
    IF(q.log_type = 2, q.quota, 0) AS `消费额度_quota`,
    IF(q.log_type = 6, q.quota, 0) AS `退款额度_quota`,
    IF(q.log_type = 2, q.quota, -q.quota) AS `净消费额度_quota`,
    CASE WHEN q.log_type = 2 AND q.quota = 0 THEN 0
         WHEN q.log_type = 2 AND q.quota_per_usd > 0
         THEN ROUND(CAST(q.quota AS DECIMAL(32,12)) / q.quota_per_usd, 8)
    END AS `实际扣费_USD`,
    CASE WHEN q.log_type = 6 AND q.quota = 0 THEN 0
         WHEN q.log_type = 6 AND q.quota_per_usd > 0
         THEN ROUND(CAST(q.quota AS DECIMAL(32,12)) / q.quota_per_usd, 8)
    END AS `退款_USD`,
    CASE WHEN q.quota = 0 THEN 0
         WHEN q.quota_per_usd > 0
         THEN ROUND(CAST(IF(q.log_type = 2, q.quota, -q.quota) AS DECIMAL(32,12)) / q.quota_per_usd, 8)
    END AS `净消费_USD`,
    q.quota_per_usd AS `每美元对应quota`,
    CASE WHEN q.task_quota_per_usd IS NOT NULL THEN '任务快照'
         WHEN @historical_quota_per_usd IS NOT NULL THEN '指定历史值'
         WHEN @site_quota_per_usd IS NOT NULL THEN '当前站点配置'
         ELSE '系统默认值' END AS `换算率来源`,
    IF(q.log_type = 2, q.prompt_tokens, NULL) AS `日志PromptToken`,
    IF(q.log_type = 2, q.completion_tokens, NULL) AS `日志输出Token`,
    CASE WHEN q.log_type = 6 THEN NULL
         WHEN JSON_UNQUOTE(JSON_EXTRACT(q.meta, '$.admin_info.local_count_tokens')) IN ('true', '1')
           OR JSON_UNQUOTE(JSON_EXTRACT(q.meta, '$.usage_source')) = 'estimated'
           OR JSON_UNQUOTE(JSON_EXTRACT(q.task_usage, '$.usage_source')) = 'estimated'
         THEN '含本地估算' ELSE '未标记估算' END AS `用量估算标记`,
    IF(q.log_type = 2, COALESCE(q.task_text_in, q.log_text_in), NULL) AS `记录的文本输入Token`,
    IF(q.log_type = 2, COALESCE(q.task_img_in, q.log_img_in, q.expr_img_in), NULL) AS `参考图输入Token`,
    CASE WHEN q.log_type = 6 THEN NULL
         WHEN q.task_img_in IS NOT NULL THEN '任务 usage'
         WHEN q.log_img_in IS NOT NULL THEN '消费日志'
         WHEN q.expr_img_in IS NOT NULL THEN '结算快照' END AS `参考图Token来源`,
    IF(q.log_type = 2, COALESCE(q.task_img_out, q.log_img_out, q.expr_img_out), NULL) AS `图片输出Token`,
    -- 仅为文本+图像输入的 GPT Image 提供差额估算。无图像明细或计数矛盾时留空。
    CASE WHEN q.log_type = 2 AND COALESCE(q.task_text_in, q.log_text_in) IS NULL
               AND LOWER(q.model_name) LIKE 'gpt-image-%'
               AND COALESCE(q.task_img_in, q.log_img_in, q.expr_img_in) > 0
               AND q.prompt_tokens >= COALESCE(q.task_img_in, q.log_img_in, q.expr_img_in)
         THEN q.prompt_tokens - COALESCE(q.task_img_in, q.log_img_in, q.expr_img_in)
    END AS `文本输入Token_差额推算`,
    IF(q.log_type = 2, q.cache_read_tokens, NULL) AS `日志缓存读取Token`,
    q.billing_params AS `结算Token参数`,
    JSON_UNQUOTE(JSON_EXTRACT(q.meta, '$.matched_tier')) AS `计费档位`,
    q.price_mode AS `计费模式`,
    CASE q.price_mode
        WHEN 'tiered_expr' THEN COALESCE(q.log_expr, q.task_expr, '历史记录缺少表达式正文')
        WHEN 'per-request' THEN CONCAT('基础金额(USD) = 单价 ', COALESCE(q.unit_price, '未记录'),
            ' × 分组倍率 ', COALESCE(q.group_factor, '未记录'), ' × 张数 ', COALESCE(q.image_n, '未记录'),
            ' × 其余适用倍率')
        WHEN 'ratio' THEN CONCAT('基础额度(quota) = (基础输入Token + 参考图输入Token × ',
            COALESCE(q.image_factor, '图像倍率未记录'), ' + 缓存折算Token + 输出Token × ',
            COALESCE(q.output_factor, '输出倍率未记录'), ') × 模型倍率 ', COALESCE(q.model_factor, '未记录'),
            ' × 分组倍率 ', COALESCE(q.group_factor, '未记录'), ' × 附加倍率乘积')
        WHEN 'violation_fee' THEN '违规费用，见已记账额度'
        ELSE '历史记录缺少计价依据'
    END AS `当时计费公式`,
    CASE WHEN q.price_mode = 'tiered_expr' AND q.log_expr IS NOT NULL THEN '消费日志表达式'
         WHEN q.price_mode = 'tiered_expr' AND q.task_expr IS NOT NULL THEN '任务计费快照表达式'
         WHEN q.price_mode IN ('per-request', 'ratio') THEN '按历史参数展示基础算式'
         WHEN q.price_mode = 'violation_fee' THEN '消费日志'
         ELSE '历史证据不足' END AS `公式来源`,
    CASE WHEN JSON_UNQUOTE(JSON_EXTRACT(@current_modes, CONCAT('$.', JSON_QUOTE(q.model_name)))) = 'tiered_expr'
         THEN JSON_UNQUOTE(JSON_EXTRACT(@current_exprs, CONCAT('$.', JSON_QUOTE(q.model_name))))
    END AS `当前启用的表达式_仅对照`,
    q.group_factor AS `分组倍率`, q.cache_factor AS `缓存读取倍率`,
    JSON_EXTRACT(q.task_pricing, '$.other_ratios') AS `任务附加倍率_含张数`,
    q.task_usage AS `任务保存的usage`
FROM (
    SELECT s.*,
        -- 自带渠道的日志额度是供应商估算值，平台实际消费和退款均为零。
        IF(TRIM(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.billing_source'))) = 'user_owned_provider',
           0, s.logged_quota) AS quota,
        CASE
            WHEN JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.violation_fee')) = 'true' THEN 'violation_fee'
            WHEN s.log_mode IN ('tiered_expr', 'per-request', 'ratio') THEN s.log_mode
            WHEN s.log_expr IS NOT NULL OR s.task_expr IS NOT NULL OR JSON_TYPE(s.billing_params) = 'OBJECT'
                 OR JSON_UNQUOTE(JSON_EXTRACT(s.task_pricing, '$.tiered_billing_snapshot.billing_mode')) = 'tiered_expr' THEN 'tiered_expr'
            WHEN JSON_UNQUOTE(JSON_EXTRACT(s.task_pricing, '$.per_call_billing')) = 'true' OR s.unit_price > 0 THEN 'per-request'
            WHEN s.model_factor IS NOT NULL AND (s.model_factor > 0 OR s.unit_price < 0) THEN 'ratio'
            ELSE '未知'
        END AS price_mode,
        COALESCE(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.n')), JSON_UNQUOTE(JSON_EXTRACT(s.task_pricing, '$.other_ratios.n')),
                 CASE WHEN s.content REGEXP '生成数量 [0-9]+(,|$)'
                      THEN SUBSTRING_INDEX(SUBSTRING_INDEX(s.content, '生成数量 ', -1), ',', 1) END) AS image_n,
        COALESCE(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.completion_ratio')), JSON_UNQUOTE(JSON_EXTRACT(s.task_pricing, '$.completion_ratio'))) AS output_factor,
        COALESCE(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.image_ratio')), JSON_UNQUOTE(JSON_EXTRACT(s.task_pricing, '$.image_ratio'))) AS image_factor,
        COALESCE(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.cache_ratio')), JSON_UNQUOTE(JSON_EXTRACT(s.task_pricing, '$.cache_ratio'))) AS cache_factor,
        CAST(COALESCE(s.task_quota_per_usd, @historical_quota_per_usd, @site_quota_per_usd, 500000)
             AS DECIMAL(32,12)) AS quota_per_usd,
        CAST(COALESCE(NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.task_usage, '$.input_tokens_details.text_tokens')), 'null'), s.task_default_zero),
                      NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.task_usage, '$.prompt_tokens_details.text_tokens')), 'null'), s.task_default_zero)) AS SIGNED) AS task_text_in,
        CAST(COALESCE(NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.task_usage, '$.input_tokens_details.image_tokens')), 'null'), s.task_default_zero),
                      NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.task_usage, '$.prompt_tokens_details.image_tokens')), 'null'), s.task_default_zero)) AS SIGNED) AS task_img_in,
        CAST(COALESCE(NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.task_usage, '$.output_tokens_details.image_tokens')), 'null'), s.task_default_zero),
                      NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.task_usage, '$.completion_tokens_details.image_tokens')), 'null'), s.task_default_zero)) AS SIGNED) AS task_img_out,
        CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.text_input')), 'null') AS SIGNED) AS log_text_in,
        -- text_quota.go 将 PromptTokensDetails.ImageTokens 存为 image_output。
        CAST(COALESCE(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.image_input_tokens')), 'null'),
                      NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.image_output')), 'null')) AS SIGNED) AS log_img_in,
        CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.meta, '$.image_output_tokens')), 'null') AS SIGNED) AS log_img_out,
        -- 结算快照把缺失的分类计数写为 0。只有独立明细能证实零用量。
        NULLIF(CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.billing_params, '$.img')), 'null') AS SIGNED), 0) AS expr_img_in,
        NULLIF(CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(s.billing_params, '$.img_o')), 'null') AS SIGNED), 0) AS expr_img_out
    FROM (
        SELECT l.*, JSON_EXTRACT(l.meta, '$.tiered_token_params') AS billing_params,
               JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.billing_mode')) AS log_mode,
               NULLIF(TRIM(CONVERT(FROM_BASE64(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.expr_b64')), 'null')) USING utf8mb4)), '') AS log_expr,
               NULLIF(TRIM(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_billing_snapshot.expr_string')), 'null')), '') AS task_expr,
               JSON_EXTRACT(t.private_data, '$.billing_context') AS task_pricing,
               COALESCE(JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.model_price')), JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.model_price'))) AS unit_price,
               COALESCE(JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.model_ratio')), JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.model_ratio'))) AS model_factor,
               COALESCE(JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.group_ratio')), JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.group_ratio'))) AS group_factor,
               JSON_EXTRACT(t.data, '$.usage') AS task_usage,
               -- dto.Usage 同时写出这三个键（input_tokens_details 可为 JSON null），缺失的分类也会补 0。
               CASE WHEN JSON_CONTAINS_PATH(t.data, 'all', '$.usage.prompt_tokens_details',
                                             '$.usage.completion_tokens_details', '$.usage.input_tokens_details')
                    THEN '0' END AS task_default_zero,
               COALESCE(
                   NULLIF(JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_billing_snapshot.quota_per_unit')), 'null'),
                   NULLIF(JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.fixed_quota_per_unit')), 'null')
               ) AS task_quota_per_usd
        FROM (
            SELECT f.*, NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(f.meta, '$.task_id')), 'null'), '') AS task_id
            FROM (
                SELECT id, created_at, user_id, model_name, channel_id, request_id, upstream_request_id,
                       CONVERT(content USING utf8mb4) AS content, type AS log_type,
                       quota AS logged_quota, prompt_tokens, completion_tokens, cache_read_tokens,
                       IF(JSON_VALID(other), other, '{}') AS meta
                FROM `modelsell-log`.logs
                WHERE user_id = @user_id AND type IN (2, 6)
                  AND created_at >= UNIX_TIMESTAMP(@start_time) AND created_at < UNIX_TIMESTAMP(@end_time)
            ) AS f
        ) AS l
        -- task_id 不是唯一键。仅在同客户、同渠道内唯一匹配时取任务明细，避免重复或串单。
        LEFT JOIN `modelsell`.tasks AS t ON t.id = CASE WHEN l.task_id IS NOT NULL THEN (
            SELECT MIN(m.id) FROM `modelsell`.tasks AS m
            WHERE m.task_id = CAST(l.task_id AS BINARY) AND m.user_id = l.user_id AND m.channel_id = l.channel_id
            HAVING COUNT(*) = 1
        ) END
        -- 异步生图失败释放预扣时没有对应消费。旧记录由同客户、同渠道的任务补判。
        WHERE (l.log_type = 2 OR COALESCE(
            JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.reservation_only')),
            JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.async_image')),
            'false'
        ) NOT IN ('true', '1'))
          AND (CONVERT(l.model_name USING utf8mb4) COLLATE utf8mb4_unicode_ci
               LIKE CONVERT(COALESCE(@model_pattern, '%image%') USING utf8mb4) COLLATE utf8mb4_unicode_ci
               OR (@model_pattern IS NULL AND (
                   CONVERT(l.model_name USING utf8mb4) COLLATE utf8mb4_unicode_ci LIKE 'gemini-nano-banana-%'
                   OR JSON_UNQUOTE(JSON_EXTRACT(l.meta, '$.request_path')) REGEXP '(^|/)images/(generations|edits)([/?]|$)'
                   OR JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.async_image')) IN ('true', '1')
               )))
    ) AS s
) AS q
ORDER BY q.created_at DESC, q.id DESC;
