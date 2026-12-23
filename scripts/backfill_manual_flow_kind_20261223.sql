-- 一次性运维迁移（§MARKET-SCALE-ACCOUNT-CAP 2026-12-23）
-- 目的：只把 admin 2026-11-11 那一条经核对唯一的历史 set_cash 行分类为 external，
-- 使其参与 EquityDrawdown 读取时调整；不改 real_equity_daily，不改数值列。
-- 其余历史 set_cash 行保持 flow_kind=''（未分类=不调整），待 owner 审核后逐条 backfill。
-- 执行前请先在目标库用同 WHERE 条件 SELECT COUNT(*) 确认恰好为 1。
-- 注意：生产 SQLite 该行 amount_delta 以 REAL 存为 -28948.09000000001，直接等值
-- `amount_delta = -28948.09` 会匹配 0 行；用 ROUND(...,2) 按分口径匹配唯一行。
UPDATE manual_flows
SET flow_kind = 'external'
WHERE user_id = 'u_1785377969825355000'
  AND day = '2026-11-11'
  AND op = 'set_cash'
  AND ROUND(amount_delta, 2) = -28948.09
  AND cash_after = 100286.48
  AND seeded_from = 'manual'
  AND flow_kind = '';
