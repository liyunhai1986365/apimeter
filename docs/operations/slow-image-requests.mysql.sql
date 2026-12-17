-- MySQL 5.7.8+。将 12345 改为用户 ID。北京时间 2026-08-01 00:00:00 至今，每个请求一行。
-- 只统计数量时，取消下一行及文件末尾对应行的注释。
-- SELECT COUNT(*) AS `超过250秒的图片请求数`, COUNT(`断开依据`) AS `明确客户端断开数` FROM (
SELECT
    TIMESTAMPADD(SECOND, MIN(IF(elapsed_ms > 250000, ts, NULL)), '1970-01-01 08:00:00') AS `首次超阈值记录_北京`,
    user_id AS `客户ID`, GROUP_CONCAT(DISTINCT NULLIF(username, '')) AS `用户名`,
    COALESCE(CONVERT(request_id USING utf8mb4), CONCAT('日志#', solo_log), CONCAT('重试#', solo_retry)) AS `请求ID或独立来源行`,
    MAX(elapsed_ms) / 1000 AS `最大累计耗时_秒`,
    COALESCE(GROUP_CONCAT(DISTINCT NULLIF(path, '')), '未记录') AS `入口端点`,
    COALESCE(GROUP_CONCAT(DISTINCT NULLIF(method, '')), '未记录') AS `已记录HTTP方法`,
    CASE WHEN MIN(stream_flag) <> MAX(stream_flag) THEN '混合'
         WHEN MAX(stream_flag) = 1 THEN '流式' WHEN MAX(stream_flag) = 0 THEN '非流式'
         ELSE '未记录' END AS `流式状态`,
    IF(MAX(canceled) = 1 OR MAX(end_reason = 'client_gone') = 1, '是', '未记录') AS `客户端断开`,
    NULLIF(CONCAT_WS(' + ', IF(MAX(canceled), 'admin_info.client_canceled', NULL),
         IF(MAX(end_reason = 'client_gone'), 'stream_status.end_reason=client_gone', NULL)), '') AS `断开依据`,
    GROUP_CONCAT(DISTINCT NULLIF(end_reason, '')) AS `流结束原因`,
    GROUP_CONCAT(DISTINCT NULLIF(end_error, '') SEPARATOR ' | ') AS `流结束错误`,
    GROUP_CONCAT(DISTINCT NULLIF(model_name, '')) AS `模型`,
    GROUP_CONCAT(DISTINCT NULLIF(upstream_model, '')) AS `映射上游模型`,
    GROUP_CONCAT(DISTINCT NULLIF(fallback_model, '')) AS `回退模型`,
    GROUP_CONCAT(DISTINCT image_reason) AS `生图依据`,
    GROUP_CONCAT(DISTINCT NULLIF(channel_id, 0)) AS `渠道ID`,
    GROUP_CONCAT(DISTINCT NULLIF(channel_name, '')) AS `记录的渠道名`,
    GROUP_CONCAT(DISTINCT NULLIF(upstream_request_id, '')) AS `上游请求ID`,
    GROUP_CONCAT(DISTINCT NULLIF(status_code, '')) AS `已记录状态码`,
    GROUP_CONCAT(DISTINCT NULLIF(error_type, '')) AS `错误类型`,
    GROUP_CONCAT(DISTINCT NULLIF(error_code, '')) AS `错误码`,
    GROUP_CONCAT(DISTINCT NULLIF(error_message, '') SEPARATOR ' | ') AS `错误信息`,
    GROUP_CONCAT(DISTINCT NULLIF(billing_source, '')) AS `计费来源`,
    COUNT(IF(log_type = 2, 1, NULL)) AS `消费日志数`,
    CASE WHEN COUNT(IF(log_type = 2, 1, NULL)) = COUNT(platform_quota)
         THEN SUM(platform_quota) END AS `平台消费额度_退款前`,
    CASE WHEN COUNT(IF(log_type = 2, 1, NULL)) = COUNT(IF(platform_quota = 0 OR
                   (platform_quota IS NOT NULL AND rate > 0), 1, NULL))
         THEN ROUND(SUM(CASE WHEN platform_quota = 0 THEN 0
                             WHEN rate > 0 THEN CAST(platform_quota AS DECIMAL(32,12)) / rate END), 8)
    END AS `平台消费折合USD_退款前`,
    GROUP_CONCAT(DISTINCT IF(log_type = 2, rate, NULL)) AS `每美元quota`,
    GROUP_CONCAT(log_id ORDER BY log_id) AS `日志ID`,
    GROUP_CONCAT(retry_id ORDER BY retry_id) AS `重试事件ID`,
    GROUP_CONCAT(DISTINCT NULLIF(final_status, '')) AS `重试最终状态`,
    GROUP_CONCAT(DISTINCT task_id) AS `任务ID`,
    MAX(task_seconds) AS `后台任务耗时_秒`,
    GROUP_CONCAT(CONCAT(IF(log_id IS NULL, CONCAT('重试#', retry_id), CONCAT('日志#', log_id)),
        ' ', TIMESTAMPADD(SECOND, ts, '1970-01-01 08:00:00'), ' ', elapsed_ms / 1000, 's',
        ' 渠道=', COALESCE(channel_id, 0), ' ', COALESCE(NULLIF(status_code, ''), ''),
        ' ', COALESCE(NULLIF(error_code, ''), '')) ORDER BY ts, log_id, retry_id SEPARATOR ' | ') AS `各次记录_北京`
FROM (
    SELECT e.*,
        CASE
            WHEN SUBSTRING_INDEX(path, '?', 1) REGEXP '(^|/)images/(generations|edits)/?$|^/v1/edits/?$|/mj/(submit/(imagine|blend|edits|change|simple-change)|insight-face/swap)/?$'
                 AND COALESCE(NULLIF(UPPER(method), ''), 'POST') = 'POST' THEN '图片入口'
            WHEN JSON_CONTAINS(JSON_EXTRACT(meta, '$.request_conversion'), '"openai_image"') THEN '图片中转格式'
            WHEN JSON_EXTRACT(meta, '$.image_output_tokens') + 0 > 0 OR JSON_EXTRACT(meta, '$.tiered_token_params.img_o') + 0 > 0 THEN '图片输出Token'
            WHEN JSON_CONTAINS(JSON_EXTRACT(meta, '$.tool_surcharges'), '{"name":"image_generation"}')
                 OR JSON_UNQUOTE(JSON_EXTRACT(meta, '$.image_generation_call')) IN ('true','1') THEN '生图工具'
            WHEN canceled THEN '同步图片断连标记'
            WHEN JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.async_image')) IN ('true','1')
                 AND COALESCE(path, '') NOT REGEXP '/tasks?(/|$)' THEN '关联异步图片任务'
            WHEN log_type = 2 AND content REGEXP '(^|, )生成数量 [1-9][0-9]*(,|$)' THEN '图片消费日志'
            WHEN COALESCE(NULLIF(UPPER(method), ''), 'POST') = 'POST'
                 AND COALESCE(path, '') NOT REGEXP '/(tasks?|videos?|embeddings|rerank|moderations|audio)(/|$)'
                 AND LOWER(CONCAT_WS(' ', model_name, upstream_model, fallback_model))
                     REGEXP 'gpt-image|chatgpt-image|dall[-_. ]?e|nano[-_. ]?banana|gemini[^ ]*image|seedream|wanx2[.]1-imageedit|cogview|jimeng_high_aes_general|mj_(imagine|blend|edits|upscale|variation)|qwen[-_. ]?image|stable[-_. ]?diffusion|(^|[ /_.-])(image|imagen|flux)([ /_.0-9-]|$)'
                 THEN '按模型名推定'
        END AS image_reason,
        CASE WHEN log_type = 2 THEN IF(billing_source = 'user_owned_provider', 0, e.quota) END AS platform_quota,
        CAST(COALESCE(
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_billing_snapshot.quota_per_unit')), 'null'),
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(t.private_data, '$.billing_context.fixed_quota_per_unit')), 'null'),
            (SELECT `value` FROM `modelsell`.options WHERE `key` = 'QuotaPerUnit'), 500000
        ) AS DECIMAL(32,12)) AS rate,
        IF(t.submit_time > 0 AND t.finish_time >= t.submit_time, t.finish_time - t.submit_time, NULL) AS task_seconds
    FROM (
        SELECT a.*,
            COALESCE(retry_path, NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.request_path')), 'null')) AS path,
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.request_method')), 'null') AS method,
            COALESCE(retry_model, NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.upstream_model_name')), 'null')) AS upstream_model,
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.admin_info.model_fallback.fallback_model')), 'null') AS fallback_model,
            COALESCE(retry_channel, NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.channel_name')), 'null')) AS channel_name,
            COALESCE(retry_status, NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.status_code')), 'null')) AS status_code,
            COALESCE(retry_code, NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.error_code')), 'null')) AS error_code,
            COALESCE(retry_type, NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.error_type')), 'null')) AS error_type,
            COALESCE(is_stream, IF(JSON_TYPE(JSON_EXTRACT(meta, '$.stream_status')) = 'OBJECT', 1, NULL)) AS stream_flag,
            JSON_UNQUOTE(JSON_EXTRACT(meta, '$.admin_info.client_canceled')) IN ('true','1') AS canceled,
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.stream_status.end_reason')), 'null') AS end_reason,
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.stream_status.end_error')), 'null') AS end_error,
            NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.billing_source')), 'null') AS billing_source,
            NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.task_id')), 'null'), '') AS task_id
        FROM (
            SELECT k.user_id, k.request_id, k.solo_log, k.solo_retry, l.id AS log_id, r.id AS retry_id, l.type AS log_type,
                COALESCE(l.created_at, r.created_at) AS ts, COALESCE(l.use_time * 1000, r.use_time_ms) AS elapsed_ms,
                COALESCE(l.username, r.username) AS username, COALESCE(l.model_name, r.original_model) AS model_name,
                COALESCE(l.is_stream, r.is_stream) AS is_stream, COALESCE(l.channel_id, r.source_channel_id) AS channel_id,
                COALESCE(l.upstream_request_id, r.upstream_request_id) AS upstream_request_id,
                l.quota, l.content, IF(JSON_VALID(l.other), l.other, '{}') AS meta,
                r.request_path AS retry_path, r.upstream_model AS retry_model, r.source_channel_name AS retry_channel,
                NULLIF(r.status_code, 0) AS retry_status, r.error_code AS retry_code, r.error_type AS retry_type,
                IF(l.type = 5, l.content, r.error_message) AS error_message, r.final_status
            FROM (
                -- 先找超时请求，再按客户和区分大小写的请求 ID 回查所有尝试。缺 ID 的行独立计数。
                SELECT DISTINCT s.user_id, s.start_ts, IF(LENGTH(TRIM(s.rid)) > 0, BINARY s.rid, NULL) AS request_id,
                       IF(LENGTH(TRIM(s.rid)) > 0, NULL, s.log_id) AS solo_log,
                       IF(LENGTH(TRIM(s.rid)) > 0, NULL, s.retry_id) AS solo_retry, s.rid AS lookup_id
                FROM (
                    SELECT p.target_user_id AS user_id, p.start_ts, COALESCE(sl.request_id, sr.request_id) AS rid,
                           sl.id AS log_id, sr.id AS retry_id
                    FROM (SELECT 12345 AS target_user_id, 1785513600 AS start_ts) AS p  -- 北京时间 2026-08-01 零点
                    CROSS JOIN (SELECT 1 AS from_log UNION ALL SELECT 0) AS seed
                    LEFT JOIN `modelsell-log`.logs AS sl
                      ON seed.from_log = 1 AND sl.user_id = p.target_user_id
                     AND sl.type IN (2, 5) AND sl.use_time > 250
                     AND sl.created_at BETWEEN p.start_ts AND UNIX_TIMESTAMP()
                    LEFT JOIN `modelsell`.retry_route_events AS sr
                      ON seed.from_log = 0 AND sr.user_id = p.target_user_id AND sr.use_time_ms > 250000
                     AND sr.created_at BETWEEN p.start_ts AND UNIX_TIMESTAMP()
                    WHERE sl.id IS NOT NULL OR sr.id IS NOT NULL
                ) AS s
            ) AS k
            -- 两种来源分别展开，避免多次重试把同一笔消费放大。
            CROSS JOIN (SELECT 1 AS from_log UNION ALL SELECT 0) AS src
            LEFT JOIN `modelsell-log`.logs AS matched_log
              ON src.from_log = 1 AND matched_log.request_id = k.lookup_id
             AND BINARY matched_log.request_id = k.request_id
             AND matched_log.user_id = k.user_id AND matched_log.type IN (2, 5)
             AND matched_log.created_at BETWEEN k.start_ts AND UNIX_TIMESTAMP()
            LEFT JOIN `modelsell`.retry_route_events AS matched_retry
              ON src.from_log = 0 AND matched_retry.request_id = k.lookup_id
             AND BINARY matched_retry.request_id = k.request_id AND matched_retry.user_id = k.user_id
             AND matched_retry.created_at BETWEEN k.start_ts AND UNIX_TIMESTAMP()
            LEFT JOIN `modelsell-log`.logs AS l
              ON l.id = IF(src.from_log = 1, COALESCE(k.solo_log, matched_log.id), NULL)
            LEFT JOIN `modelsell`.retry_route_events AS r
              ON r.id = IF(src.from_log = 0, COALESCE(k.solo_retry, matched_retry.id), NULL)
            WHERE l.id IS NOT NULL OR r.id IS NOT NULL
        ) AS a
    ) AS e
    -- 同客户、同渠道的任务 ID 唯一才读取其快照。后台任务运行时间只作参考。
    LEFT JOIN `modelsell`.tasks AS t ON t.id = CASE WHEN e.task_id IS NOT NULL THEN (
        SELECT MIN(m.id) FROM `modelsell`.tasks AS m
        WHERE m.task_id = BINARY e.task_id AND m.user_id = e.user_id AND m.channel_id = e.channel_id
        HAVING COUNT(*) = 1
    ) END
) AS detail
GROUP BY user_id, request_id, solo_log, solo_retry
HAVING COUNT(image_reason) > 0  -- 注释此行可核对该用户所有超过 250 秒的请求，包括未识别的模型别名。
ORDER BY `首次超阈值记录_北京` DESC, user_id, request_id
-- ) AS slow_requests
;
