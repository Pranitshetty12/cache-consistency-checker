import { useCallback, useState } from 'react'
import { active, api, switches, usePoll, type Progress, type Run, type Trace } from './api'
import { Badge, ErrorBox, Link, navigate, when } from './App'
import { Timeline } from './Timeline'

function Stat({ label, value }: { label: string; value: string | number }) {
  return (
    <div className="min-w-0">
      <dt className="text-sm text-muted">{label}</dt>
      <dd className="text-xl font-semibold tabular-nums">{value}</dd>
    </div>
  )
}

/** Distinct schedules and conflict orders against schedules run. */
function Coverage({ points }: { points: Progress[] }) {
  const w = 640
  const h = 150
  const maxX = Math.max(1, ...points.map((p) => p.runs))
  const maxY = Math.max(1, ...points.map((p) => p.distinct))
  const line = points.map((p) => `${((p.runs / maxX) * (w - 50) + 40).toFixed(1)},${(h - 24 - (p.distinct / maxY) * (h - 40)).toFixed(1)}`).join(' ')
  const end = points[points.length - 1]
  if (!end) return null
  return (
    <figure>
      <svg viewBox={`0 0 ${w} ${h}`} className="w-full" role="img" aria-label={`${end.distinct} distinct schedules after ${end.runs} runs`}>
        <line x1="40" y1={h - 24} x2={w - 10} y2={h - 24} stroke="var(--line)" />
        <line x1="40" y1="16" x2="40" y2={h - 24} stroke="var(--line)" />
        <text x="34" y="20" textAnchor="end" fontSize="12" fill="var(--muted)">
          {maxY}
        </text>
        <text x="34" y={h - 22} textAnchor="end" fontSize="12" fill="var(--muted)">
          0
        </text>
        <text x={w - 10} y={h - 6} textAnchor="end" fontSize="12" fill="var(--muted)">
          {maxX} runs
        </text>
        {points.length > 1 ? (
          <polyline points={line} fill="none" stroke="var(--accent)" strokeWidth="2" />
        ) : (
          <circle cx={w - 10} cy="16" r="3" fill="var(--accent)" />
        )}
      </svg>
      <figcaption className="text-sm text-muted">
        Distinct schedules found as the search ran. A flat line means new runs mostly repeat known orders.
      </figcaption>
    </figure>
  )
}

function Compare({ before, after }: { before: Trace; after: Trace }) {
  const rows: [string, number, number][] = [
    ['Requests', before.scenario.requests.length, after.scenario.requests.length],
    ['Events', before.steps.length, after.steps.length],
    ['Forced switches and faults', switches(before), switches(after)],
  ]
  return (
    <table className="w-full max-w-md text-left text-sm">
      <caption className="sr-only">Before and after shrinking</caption>
      <thead>
        <tr className="text-muted">
          <th scope="col" className="py-1 font-medium">
            Size
          </th>
          <th scope="col" className="py-1 text-right font-medium">
            Before
          </th>
          <th scope="col" className="py-1 text-right font-medium">
            After
          </th>
        </tr>
      </thead>
      <tbody>
        {rows.map(([k, b, a]) => (
          <tr key={k} className="border-t border-line">
            <th scope="row" className="py-1.5 font-normal">
              {k}
            </th>
            <td className="py-1.5 text-right tabular-nums">{b}</td>
            <td className="py-1.5 text-right font-semibold tabular-nums">{a}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}

function Found({ run, act, busy }: { run: Run; act: (f: () => Promise<unknown>) => void; busy: boolean }) {
  const f = run.report!.finding!
  const [which, setWhich] = useState<'original' | 'shrunk'>(f.shrunk ? 'shrunk' : 'original')
  const [times, setTimes] = useState(5)
  const shown = which === 'shrunk' && f.shrunk ? 'shrunk' : 'original'
  const trace = shown === 'shrunk' ? f.shrunk! : f.original
  return (
    <>
      <section className="card p-4">
        <h2 className="text-lg font-semibold">
          {trace.violation.rule} on {trace.violation.object}
        </h2>
        <p className="mt-1">{trace.violation.reason}.</p>
        <p className="mt-2 text-sm text-muted">
          Found in run {f.run} after {(f.after_ms / 1000).toFixed(1)} s. Confirmation replays: {f.replays.reproduced} of {f.replays.tried}.
          {f.replays.detail && ` ${f.replays.detail}`}
        </p>
        <div className="mt-4 grid gap-4 sm:grid-cols-2">
          <div>
            <h3 className="mb-1 text-sm font-semibold">Shrinking</h3>
            {f.shrunk ? (
              <>
                <Compare before={f.original} after={f.shrunk} />
                <p className="mt-2 text-sm text-muted">
                  {f.shrink_note}, {f.shrink_runs} runs spent, replayed {f.shrunk_replays.reproduced} of {f.shrunk_replays.tried}.
                </p>
              </>
            ) : (
              <>
                <p className="text-sm text-muted">{f.shrink_note || 'Not shrunk yet.'}</p>
                <button className="btn mt-2" disabled={busy || !f.confirmed} onClick={() => act(() => api.shrink(run.id))}>
                  Shrink
                </button>
              </>
            )}
          </div>
          <div>
            <h3 className="mb-1 text-sm font-semibold">Replay</h3>
            <form
              className="flex flex-wrap items-end gap-2"
              onSubmit={(e) => {
                e.preventDefault()
                act(() => api.replay(run.id, shown, times))
              }}
            >
              <div>
                <label className="label" htmlFor="times">
                  Times
                </label>
                <input id="times" className="field w-20" type="number" min={1} max={20} required value={times} onChange={(e) => setTimes(Number(e.target.value))} />
              </div>
              <button className="btn btn-primary" disabled={busy}>
                Replay {shown === 'shrunk' ? 'shrunk' : 'original'}
              </button>
              <a className="btn" href={`/api/runs/${run.id}/trace?which=${shown}`} download>
                Download trace
              </a>
            </form>
            <ul className="mt-3 space-y-1 text-sm" aria-label="Replays" data-testid="replays">
              {(run.replays ?? []).map((r) => (
                <li key={r.at} className="flex flex-wrap items-center gap-2">
                  <Badge verdict={r.verdict} />
                  <span>
                    {r.which}, {r.replays.reproduced} of {r.replays.tried}
                  </span>
                  <span className="text-muted">{when(r.at)}</span>
                  {r.verdict !== 'REPRODUCED' && <span className="w-full text-muted">{r.detail}</span>}
                </li>
              ))}
            </ul>
          </div>
        </div>
      </section>
      <section>
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-lg font-semibold">Timeline</h2>
          {f.shrunk && (
            <div role="group" aria-label="Schedule to show" className="flex gap-1">
              {(['original', 'shrunk'] as const).map((w) => (
                <button key={w} className={`btn ${shown === w ? 'btn-primary' : ''}`} aria-pressed={shown === w} onClick={() => setWhich(w)}>
                  {w === 'original' ? 'Before shrinking' : 'After shrinking'}
                </button>
              ))}
            </div>
          )}
        </div>
        <Timeline trace={trace} />
      </section>
    </>
  )
}

export function RunPage({ id }: { id: string }) {
  const load = useCallback(() => api.run(id), [id])
  const { data: run, error, refresh } = usePoll(load, active)
  const [problem, setProblem] = useState('')
  const [pending, setPending] = useState(false)
  const act = async (f: () => Promise<unknown>) => {
    setPending(true)
    setProblem('')
    try {
      await f()
      refresh()
    } catch (e) {
      setProblem((e as Error).message)
    } finally {
      setPending(false)
    }
  }
  if (!run) return error ? <ErrorBox text={error} /> : <p className="text-muted">Loading…</p>
  const busy = active(run) || pending
  const rep = run.report
  const points = rep?.progress?.length ? rep.progress : run.live ? [run.live] : []
  return (
    <div className="space-y-6">
      <div>
        <Link to="/" className="text-sm text-accent underline">
          All runs
        </Link>
        <div className="mt-2 flex flex-wrap items-start justify-between gap-3">
          <div>
            <h1 className="text-2xl font-semibold">{run.title}</h1>
            <p className="text-muted">
              {run.variant} version, {run.strategy} search, seed {run.seed}, {when(run.created)}
            </p>
          </div>
          <div className="flex gap-2">
            {active(run) ? (
              <button className="btn" disabled={pending} onClick={() => void act(() => api.cancel(run.id))}>
                Cancel
              </button>
            ) : (
              <button
                className="btn btn-danger"
                disabled={pending}
                onClick={() => {
                  if (!window.confirm('Delete this run? This cannot be undone.')) return
                  void act(async () => {
                    await api.remove(run.id)
                    navigate('/')
                  })
                }}
              >
                Delete run
              </button>
            )}
          </div>
        </div>
      </div>
      {problem && <ErrorBox text={problem} />}
      {error && <ErrorBox text={error} />}
      <section className="card p-4" aria-label="Result">
        <div className="flex flex-wrap items-center gap-3">
          <Badge verdict={rep?.verdict ?? run.status} />
          <p role="status">{active(run) ? `${run.phase}…` : (rep?.meaning ?? (run.phase || 'no result'))}</p>
        </div>
        {rep?.detail && <pre className="op mt-3 max-h-60 overflow-auto rounded bg-bg p-3 whitespace-pre-wrap">{rep.detail}</pre>}
        {rep?.notes?.map((n) => (
          <p key={n} className="mt-2 text-sm text-warn">
            {n}
          </p>
        ))}
        <dl className="mt-4 grid grid-cols-2 gap-4 sm:grid-cols-5">
          <Stat label="Schedules run" value={rep?.runs ?? run.live?.runs ?? 0} />
          <Stat label="Budget" value={run.max_runs} />
          <Stat label="Distinct" value={rep?.distinct ?? run.live?.distinct ?? 0} />
          <Stat label="Conflict orders" value={rep?.orders ?? run.live?.orders ?? 0} />
          <Stat label="Pruned" value={rep?.pruned ?? 0} />
        </dl>
        {rep?.exhausted && <p className="mt-3 text-sm">Every schedule in the model was covered.</p>}
        {points.length > 0 && (
          <div className="mt-4 border-t border-line pt-4">
            <Coverage points={points} />
          </div>
        )}
      </section>
      {rep?.finding && <Found key={rep.finding.shrunk ? 's' : 'o'} run={run} act={(f) => void act(f)} busy={busy} />}
    </div>
  )
}
