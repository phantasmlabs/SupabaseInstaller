-- Read-only report for the current project. Only explicitly attributed events
-- are counted. No email, IP, user metadata, or raw audit payload is returned.
WITH events AS (
  SELECT created_at,
         payload->>'action' AS action,
         payload->'traits'->>'provider' AS provider,
         NULLIF(payload->>'actor_id', '') AS user_id
  FROM auth.audit_log_entries
  WHERE created_at >= CURRENT_TIMESTAMP - INTERVAL '30 days'
    AND payload->>'action' IN ('login', 'identity_linked', 'identity_unlinked')
    AND payload->'traits'->>'provider' IN
        ('custom:wechat', 'custom:weibo', 'custom:alipay', 'custom:taobao', 'custom:douyin', 'custom:tiktok')
)
SELECT (created_at AT TIME ZONE 'UTC')::date AS day_utc,
       provider,
       count(*) FILTER (WHERE action = 'login') AS logins,
       count(DISTINCT user_id) FILTER (WHERE action = 'login') AS unique_users,
       count(*) FILTER (WHERE action = 'identity_linked') AS recorded_links,
       count(*) FILTER (WHERE action = 'identity_unlinked') AS recorded_unlinks
FROM events
GROUP BY 1, 2
ORDER BY 1 DESC, 2;
