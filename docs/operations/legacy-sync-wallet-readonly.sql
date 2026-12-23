-- R2 旧式同步钱包凭据核查。只读，分段执行。时间单位为 Unix 秒。
-- A 在主库运行。默认使用 MySQL 5.7 的时钟，其他数据库替换下方时间条件。
-- PostgreSQL 可用 created_at <= FLOOR(EXTRACT(EPOCH FROM CURRENT_TIMESTAMP)) - 900
-- SQLite 可用 created_at <= CAST(strftime('%s', 'now') AS INTEGER) - 900
-- 下一页取消 id 条件的注释，并将 12345 换成上一页最后一行的 id。
-- locked_by 保存请求 ID，created_at 是上次凭据更新时间，无法证明请求已结束。
SELECT id, locked_by AS request_id, task_id, created_at AS last_touch_unix
FROM system_tasks
WHERE type = 'submission_recovery'
  AND status = 'wallet_usage_in_flight'
  AND updated_at = 0
  AND created_at <= UNIX_TIMESTAMP() - 900
  -- AND id < 12345
ORDER BY id DESC
LIMIT 100;

-- B 在日志库运行。将占位符替换为 A 返回的 task_id，切勿用 request_id 代替。
-- 有记录时可能已有待转交的结果。revision 为分片序号，分片数量不能用作扣款次数。
SELECT statement_no, user_id, revision, created_at
FROM billing_statement_events
WHERE event_type = 'wallet_usage_recovery'
  AND statement_no = '<task_id>'
ORDER BY revision
LIMIT 100;

-- C 回到主库，用相同的 task_id 复查。跨库查询期间可能已完成结算或退款。
-- B 无记录且 C 仍为 wallet_usage_in_flight 时需进一步核查。禁止仅据此退款或补扣。
SELECT id, locked_by AS request_id, status, created_at, updated_at
FROM system_tasks
WHERE type = 'submission_recovery'
  AND task_id = '<task_id>';
