// ── API 封装层 index.js（§B-01 2026-12-21 拆分后的统一入口/re-export 门面）──
// 原 2,977 行单体按域拆为：
//   core.js     通用请求封装 / 登录态与 cookie 会话 / 登录与 MFA；
//   market.js   信号、系统状态、消息、持仓、QMT、模拟盘、行情快照、资讯、自选、交易动作；
//   realtime.js 市场时段追踪与 SSE 实时推送；
//   config.js   LLM/战法/D1/风控配置、开关、数据源健康、T 轮与资金只读面、咨询；
//   research.js 研究候选、回测、战法库、仓位进化；
//   admin.js    用户/租户/运维日志、寻优与回测配置、手动台账、板块象限与一致性只读面。
// 既有 import 路径 `../api/index.js` 与全部导出名保持不变。
export * from './core.js'
export * from './market.js'
export * from './realtime.js'
export * from './config.js'
export * from './research.js'
export * from './admin.js'
