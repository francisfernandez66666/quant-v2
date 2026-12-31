// PositionsTopquant20261230.jsx §TQ-BENCHMARK-20261230（P1-7/P2-8/P2-10）：
// 持仓页三张只读卡片（扩展 TCA / 组合风险日报 / OrderIntent 解释票据）。
// 纪律：缺数一律缺席或显式「样本不足」，绝不画 0（0bp/0 波动会被读成真空读数）。

const numOrNull = (v) => (v === null || v === undefined || v === '' || !Number.isFinite(Number(v))) ? null : Number(v)
const fmtNum = (v, digits = 3) => (v === null ? '—' : v.toFixed(digits))

// 扩展 TCA：仅解析显式指针字段；Priced/Skipped 是分母（真 0 允许），bps 缺数保持 null。
export function extendedTCAView(tca) {
  const ext = tca && typeof tca === 'object' ? (tca.extended || tca.extended_tca || tca) : {}
  const priced = numOrNull(tca?.priced ?? ext.priced)
  const skipped = numOrNull(tca?.skipped ?? ext.skipped)
  const signalPriceBps = numOrNull(ext.signal_price_bps)
  const arrivalBps = numOrNull(ext.arrival_bps)
  const markout30sBps = numOrNull(ext.markout_30s_bps)
  const markout5mBps = numOrNull(ext.markout_5m_bps)
  const implementationShortfallBps = numOrNull(ext.implementation_shortfall_bps)
  return {
    priced, skipped,
    signalPriceBps, arrivalBps, markout30sBps, markout5mBps, implementationShortfallBps,
    stage: ext.stage || '',
    available: [signalPriceBps, arrivalBps, markout30sBps, markout5mBps, implementationShortfallBps].some((v) => v !== null),
    coverage: ext.coverage && typeof ext.coverage === 'object'
      ? { coverage: numOrNull(ext.coverage.coverage), markoutAvailable: !!ext.coverage.markout_available }
      : null,
  }
}

export function ExtendedTCAPanel({ tca }) {
  const v = extendedTCAView(tca)
  return (
    <div data-testid="positions-tca-extended" style={{ fontSize: 12, lineHeight: 1.7, marginTop: 6 }}>
      <b>扩展 TCA</b>（分母：有信号价 {v.priced ?? '—'} 笔 / 缺信号价 {v.skipped ?? '—'} 笔）：
      {!v.available ? (
        <span data-testid="tca-extended-unavailable" style={{ color: 'var(--app-muted)' }}>样本不足·未评估</span>
      ) : (
        <span>
          决策价滑点 {v.signalPriceBps === null ? '—' : fmtNum(v.signalPriceBps) + 'bp'} ·
          到达价 {v.arrivalBps === null ? '—' : fmtNum(v.arrivalBps) + 'bp'} ·
          30s markout {v.markout30sBps === null ? '—' : fmtNum(v.markout30sBps) + 'bp'} ·
          5m markout {v.markout5mBps === null ? '—' : fmtNum(v.markout5mBps) + 'bp'} ·
          IS {v.implementationShortfallBps === null ? '—' : fmtNum(v.implementationShortfallBps) + 'bp'}
        </span>
      )}
    </div>
  )
}

// 组合风险日报：账号级 scope/as-of/input_hash + 预测波动/TE/CVaR95/三情景/非线性市值与流动性暴露。
// 缺样本显示「样本不足·未评估」，绝不把 NULL 写 0。
export function portfolioRiskView(report) {
  const r = report && typeof report === 'object' ? report : {}
  const available = r.available === true || r.pred_vol !== undefined || r.cvar95 !== undefined
  return {
    available,
    scope: r.scope || (available ? 'account' : ''),
    asOf: r.as_of || r.trade_date || '',
    inputHash: r.input_hash || '',
    predVol: numOrNull(r.pred_vol),
    predTE: numOrNull(r.pred_te),
    cvar95: numOrNull(r.cvar95),
    scenarioLoss2024_2: numOrNull(r.scenario_loss_2024_2),
    scenarioLoss2026_7: numOrNull(r.scenario_loss_2026_7),
    scenarioLoss2024_8_5: numOrNull(r.scenario_loss_2024_8_5),
    nonlinearSizeExposure: numOrNull(r.nonlinear_size_exposure),
    liquidityExposure: numOrNull(r.liquidity_exposure),
    coverage: numOrNull(r.coverage),
    samples: numOrNull(r.samples),
    note: r.note || '',
  }
}

export function PortfolioRiskPanel({ report }) {
  const v = portfolioRiskView(report)
  return (
    <div data-testid="positions-risk-report" style={{ fontSize: 12, lineHeight: 1.7, marginTop: 6 }}>
      <b>组合联合风险日报</b>（只读 · scope={v.scope || '—'} · as-of={v.asOf || '—'} · hash={v.inputHash || '—'}）：
      {!v.available ? (
        <span data-testid="risk-report-unavailable" style={{ color: 'var(--app-muted)' }}>{v.note || '样本不足·未评估'}</span>
      ) : (
        <span>
          预测波动 {fmtNum(v.predVol)} · 预测 TE {fmtNum(v.predTE)} · CVaR95 {fmtNum(v.cvar95)} ·
          2024.2 {fmtNum(v.scenarioLoss2024_2)} · 2026.7 {fmtNum(v.scenarioLoss2026_7)} · 2024.8.5 {fmtNum(v.scenarioLoss2024_8_5)} ·
          非线性市值 {fmtNum(v.nonlinearSizeExposure)} · 流动性 {fmtNum(v.liquidityExposure)} ·
          覆盖率 {v.coverage === null ? '—' : (v.coverage * 100).toFixed(0) + '%'}
        </span>
      )}
    </div>
  )
}

// OrderIntent 解释票据（只读折叠区）：缺字段显示「未生成·不补 0」。
export function orderIntentView(advice) {
  const o = advice && typeof advice === 'object' ? advice.order_intent : null
  if (!o || typeof o !== 'object') {
    return { present: false, label: '未生成·不补 0', intentId: '', contributors: [], netMarginalAlphaBps: null, limitGuardValid: false, staleAlphaPolicy: '', expiresAt: '' }
  }
  return {
    present: true,
    label: o.intent_id || '已生成',
    intentId: o.intent_id || '',
    contributors: Array.isArray(o.top_contributors) ? o.top_contributors : [],
    netMarginalAlphaBps: numOrNull(o.net_marginal_alpha_bps),
    limitGuardValid: !!(o.limit_price_guard && o.limit_price_guard.valid),
    maxBuyPrice: numOrNull(o.limit_price_guard?.max_buy_price),
    staleAlphaPolicy: o.stale_alpha_policy || '',
    expiresAt: o.expires_at || '',
    approvalState: o.approval_state || 'not_requested',
  }
}

export function OrderIntentPanel({ advice }) {
  const v = orderIntentView(advice)
  return (
    <details data-testid="positions-order-intent" style={{ fontSize: 12, marginTop: 4 }}>
      <summary style={{ cursor: 'pointer' }}>解释票据：{v.present ? v.label : '未生成·不补 0'}</summary>
      {v.present ? (
        <div style={{ lineHeight: 1.7, marginTop: 4 }}>
          <div>净边际 alpha：{v.netMarginalAlphaBps === null ? '—' : fmtNum(v.netMarginalAlphaBps) + 'bp'} · 限价保护：{v.limitGuardValid ? '有效' : '未成立'}</div>
          <div>过期策略：{v.staleAlphaPolicy || '—'} · 过期时刻：{v.expiresAt || '—'}</div>
          {v.contributors.length > 0 && (
            <div>主要贡献：{v.contributors.map((c) => `${c.factor || '—'} ${fmtNum(numOrNull(c.contrib_bps), 2)}bp`).join(' · ')}</div>
          )}
        </div>
      ) : null}
    </details>
  )
}

// §CAPITAL-TURNOVER-OBS（2026-12-31）资金周转/持仓年龄/信号热度只读卡片。
// 所有缺数保持 null 并渲染「—」，绝不把 NULL 画成 0。
export function capitalHealthView(report) {
  const r = report && typeof report === 'object' ? report : {}
  const ages = Array.isArray(r.holding_ages) ? r.holding_ages : []
  const validAges = ages
    .map((a) => ({ code: a?.code || '', sessions: numOrNull(a?.hold_sessions), skip: a?.skip_reason || '' }))
    .filter((a) => a.sessions !== null)
  const heat = r.signal_heat && Array.isArray(r.signal_heat.lines) ? r.signal_heat.lines : []
  return {
    available: r.available === true,
    day: r.day || '',
    turnover20: numOrNull(r.turnover_20_session),
    turnoverSkip: r.turnover_skip_reason || '',
    ageRows: validAges,
    medianAge: validAges.length
      ? validAges.map((a) => a.sessions).sort((x, y) => x - y)[Math.floor((validAges.length - 1) / 2)]
      : null,
    maxAge: validAges.length ? Math.max(...validAges.map((a) => a.sessions)) : null,
    heatLines: heat.slice(0, 8),
  }
}

export function CapitalHealthPanel({ report }) {
  const v = capitalHealthView(report)
  return (
    <div data-testid="positions-capital-health" style={{ fontSize: 12, lineHeight: 1.7, marginTop: 6 }}>
      <b>资金周转与持仓年龄</b>（只读 · as-of={v.day || '—'}）：
      20 日周转率 {v.turnover20 === null ? '—' : v.turnover20.toFixed(2)} ·
      持仓年龄中位数 {v.medianAge === null ? '—' : v.medianAge + '日'} ·
      最长 {v.maxAge === null ? '—' : v.maxAge + '日'} ·
      信号热度 {v.heatLines.length ? v.heatLines.length + '条' : '—'}
      {v.turnover20 === null && v.turnoverSkip ? (
        <span data-testid="capital-health-unavailable" style={{ color: 'var(--app-muted)' }}>（{v.turnoverSkip}）</span>
      ) : null}
    </div>
  )
}
