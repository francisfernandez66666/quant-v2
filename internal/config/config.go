// Package config 提供配置管理：加载/保存 JSON 配置文件，支持策略、风控、板块、LLM 等配置。
// 本文件定义了量化交易系统所需的全部配置结构体，包括：
//   - 情绪周期阶段阈值（冰点/启动/发酵/高潮/背离/退潮）
//   - 四大战法（龙头/双响炮/N形/龙回头）的独立参数
//   - D1 事件评分规则集
//   - 风控/止损/仓位管理参数
//   - 模拟盘/实盘 QMT 交易配置
//   - 运行时内存治理/数据源/调度器/通知推送等
//
// 顶层 Rules 结构体聚合所有配置，Manager 负责加载/保存/按账号隔离。
//
// 本包职责概览：
//   - 配置加载：Load 从 JSON 文件读取 rules/d1 两段（文件缺失/损坏时保留内存现状）。
//   - 配置保存：Save 以原子写（fsync+唯一临时名）落盘，quant 与 researchd 双进程共享同一文件。
//   - 配置热更新：Watch 轮询文件内容变化（sha256 比对，默认 30s）自动重载，免重启生效。
//   - 多账号隔离：Manager 借助 KVStore（auth.Manager 实现）为每个账号保存独立的 Rules 快照，
//     读走 userRules（账号覆盖→系统级""键兼容回退→全局副本），写走各 SetXxxConfigFor 落库。
//   - 运营数据归属：SetOperatorID 注入管理员 ID，运营配置（策略/LLM/D1/模拟盘等）系统级
//     共享归属管理员；逐账号独享配置（QMT 实盘）走 GetQMTConfigFor/SetQMTConfigFor 按 ID 隔离。
//   - 模拟盘配置更新：SetPaperStrategyFor 只改战法白名单+个股黑名单（§SIGNAL_CONTROLLER），
//     SetPaperConfigFor（§F-4 20260917 缺陷修复批）按回调局部更新其余 paper 字段
//     （总开关/自动卖出/资金规模/做空侧等），两者语义分离、互不踩踏。
//   - 出厂默认：DefaultRules/DefaultSchedulerConfig/DefaultQMTConfig/DefaultDisciplineConfig
//     提供零配置可运行的合理默认值；LoadSchedulerConfig 供独立研究服务按键增量解析。
package config
