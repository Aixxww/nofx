import type { SignalScoreGroup } from '../../types'

// Post-hoc candidate scoreboard rows (P9b). Two aggregate families per
// group: plan rows (candidates the LLM acted on — first-hit TP/SL grading
// with fee-net R) and 24h horizon rows (watch-only candidates — forward
// return and excursions). A family with no finalized rows renders
// nothing; an undefined average renders "—", never a fabricated 0.

function fmtSignedPct(n?: number): string {
  if (n == null || !Number.isFinite(n)) return '—'
  return `${n >= 0 ? '+' : ''}${n.toFixed(1)}%`
}

function fmtR(n?: number): string {
  if (n == null || !Number.isFinite(n)) return '—'
  return `${n >= 0 ? '+' : ''}${n.toFixed(2)}R`
}

export function SignalScoreRows({
  groups,
  renderKey,
}: {
  groups: SignalScoreGroup[]
  renderKey?: (key: string) => string
}) {
  if (groups.length === 0) {
    return <div className="tm-sc">No finalized scores yet.</div>
  }
  return (
    <div>
      {groups.map((g) => {
        const rUp = (g.avg_fee_net_r ?? 0) >= 0
        return (
          <div key={g.key} style={{ marginBottom: 7 }}>
            <div className="tm-mono" style={{ display: 'flex', fontSize: 11, marginBottom: 2 }}>
              <span style={{ fontWeight: 500 }}>{renderKey ? renderKey(g.key) : g.key || '—'}</span>
              {g.plan_n > 0 && (
                <span className={rUp ? 'tm-up' : 'tm-dn'} style={{ marginLeft: 'auto' }}>
                  avg {fmtR(g.avg_fee_net_r)}
                </span>
              )}
            </div>
            <div className="tm-sc" style={{ fontSize: 9, color: 'var(--tm-muted)' }}>
              {g.plan_n > 0 && (
                <span>
                  plans {g.plan_n} · {g.plan_win_rate.toFixed(0)}% win ({g.plan_wins}W/
                  {g.plan_n - g.plan_wins}L)
                </span>
              )}
              {g.plan_n > 0 && g.horizon_n > 0 && <span> · </span>}
              {g.horizon_n > 0 && (
                <span>
                  24h n={g.horizon_n} · fwd {fmtSignedPct(g.avg_fwd_pct)} · MFE{' '}
                  {fmtSignedPct(g.avg_mfe_pct)} / MAE {fmtSignedPct(g.avg_mae_pct)}
                </span>
              )}
            </div>
          </div>
        )
      })}
    </div>
  )
}
