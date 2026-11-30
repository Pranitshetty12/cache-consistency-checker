import { useEffect, useRef, useState } from 'react'
import { show, type Step, type Trace } from './api'

const labels: Record<string, string> = {
  start: 'starts',
  op: '',
  late: 'runs, reply held',
  reply: 'reply delivered',
  drop_before: 'connection dropped before',
  drop_after: 'runs, connection dropped',
  expire: 'key expires',
  crash: 'app is killed and restarted',
}

const isFault = (k: string) => ['late', 'drop_before', 'drop_after', 'expire', 'crash'].includes(k)

function State({ title, rows, before, hint }: { title: string; rows: [string, string][]; before: Map<string, string>; hint: string }) {
  return (
    <section className="card min-w-0 p-3" aria-label={`${title} state`}>
      <h4 className="text-sm font-semibold">{title}</h4>
      <p className="mb-2 text-xs text-muted">{hint}</p>
      <dl className="space-y-1">
        {rows.map(([k, v]) => {
          const changed = before.size > 0 && before.get(k) !== v
          return (
            <div key={k} className={`rounded px-2 py-1 ${changed ? 'bg-warn-bg' : ''}`}>
              <dt className="text-xs text-muted">{k}</dt>
              <dd className="op" data-testid={`state-${title}-${k}`}>
                {v}
                {changed && <span className="ml-2 font-sans text-xs text-warn">changed</span>}
              </dd>
            </div>
          )
        })}
      </dl>
    </section>
  )
}

export function Timeline({ trace }: { trace: Trace }) {
  const last = trace.steps.length - 1
  const [at, setAt] = useState(last)
  const row = useRef<HTMLTableRowElement>(null)
  useEffect(() => setAt(trace.steps.length - 1), [trace])
  useEffect(() => row.current?.scrollIntoView({ block: 'nearest' }), [at])

  const lanes = trace.scenario.requests
  const events = trace.steps.some((s) => !s.event.lane)
  const step = trace.steps[Math.min(at, last)] as Step
  const prev = trace.steps[at - 1]
  const cacheRows = (s?: Step): [string, string][] =>
    s ? trace.scenario.objects.map((o) => [o.cache.key, show(s.cache[o.cache.key])]) : []
  const dbRows = (s?: Step): [string, string][] => (s ? trace.scenario.objects.map((o) => [o.name, show(s.db[o.name])]) : [])
  const go = (i: number) => setAt(Math.max(0, Math.min(last, i)))
  const blamed = trace.violation.request
  const blamedStep = blamed ? trace.steps.findIndex((s) => s.ended?.includes(blamed)) : last

  return (
    <div
      onKeyDown={(e) => {
        if (e.target instanceof HTMLInputElement) return
        if (e.key === 'ArrowDown' || e.key === 'ArrowRight') go(at + 1)
        else if (e.key === 'ArrowUp' || e.key === 'ArrowLeft') go(at - 1)
        else return
        e.preventDefault()
      }}
    >
      <div className="mb-3 flex flex-wrap items-center gap-2" role="group" aria-label="Step through the schedule">
        <button className="btn" onClick={() => go(0)} disabled={at === 0}>
          First
        </button>
        <button className="btn" onClick={() => go(at - 1)} disabled={at === 0}>
          Previous
        </button>
        <button className="btn" onClick={() => go(at + 1)} disabled={at === last}>
          Next
        </button>
        <button className="btn" onClick={() => go(last)} disabled={at === last}>
          Last
        </button>
        <input
          type="range"
          className="min-w-32 flex-1 accent-accent"
          aria-label="Event"
          min={1}
          max={last + 1}
          value={at + 1}
          onChange={(e) => go(Number(e.target.value) - 1)}
        />
        <span className="text-sm text-muted" data-testid="position">
          Event {at + 1} of {last + 1}
        </span>
      </div>
      <div className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_19rem]">
        <div className="card overflow-x-auto" tabIndex={0} role="region" aria-label="Schedule, one column per request">
          <table className="w-full border-collapse text-left" style={{ minWidth: `${4 + (lanes.length + (events ? 1 : 0)) * 11}rem` }}>
            <thead>
              <tr className="border-b border-line">
                <th scope="col" className="w-12 px-3 py-2 text-xs font-medium text-muted">
                  #
                </th>
                {lanes.map((l) => (
                  <th key={l.id} scope="col" className="border-l border-line px-3 py-2 align-top">
                    <span className="text-sm font-semibold">{l.id}</span>
                    <span className="op block font-normal text-muted">
                      {l.method} {l.path}
                    </span>
                  </th>
                ))}
                {events && (
                  <th scope="col" className="border-l border-line px-3 py-2 align-top text-sm font-semibold">
                    Environment
                  </th>
                )}
              </tr>
            </thead>
            <tbody>
              {trace.steps.map((s, i) => {
                const fault = isFault(s.event.kind)
                return (
                  <tr
                    key={s.n}
                    ref={i === at ? row : undefined}
                    aria-selected={i === at}
                    onClick={() => go(i)}
                    className={`cursor-pointer border-b border-line last:border-0 ${i === at ? 'bg-sel' : ''}`}
                  >
                    <td className="px-3 py-1.5 text-xs text-muted">
                      <button className="min-h-6 min-w-6 cursor-pointer text-left" aria-label={`Go to event ${s.n}`} onClick={() => go(i)}>
                        {s.n}
                      </button>
                    </td>
                    {lanes.map((l) => (
                      <td key={l.id} className="border-l border-line px-3 py-1.5 align-top">
                        {s.event.lane === l.id && (
                          <div className={`op ${fault ? 'text-warn' : ''}`}>
                            {labels[s.event.kind] && <span className="mr-1 font-sans text-xs text-muted">{labels[s.event.kind]}</span>}
                            {s.event.kind !== 'start' && s.event.text}
                            {s.reply && <span className="block text-muted">→ {s.reply}</span>}
                            {s.note && <span className="block font-sans text-xs text-warn">{s.note}</span>}
                          </div>
                        )}
                        {s.ended?.includes(l.id) && <span className="text-xs text-muted">finished</span>}
                      </td>
                    ))}
                    {events && (
                      <td className="border-l border-line px-3 py-1.5 align-top">
                        {!s.event.lane && (
                          <div className="op text-warn">
                            <span className="mr-1 font-sans text-xs">{labels[s.event.kind]}</span>
                            {s.event.text}
                          </div>
                        )}
                      </td>
                    )}
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
        <div className="space-y-3 lg:sticky lg:top-4 lg:self-start" aria-live="polite">
          <State title="Redis" hint={`after event ${step.n}`} rows={cacheRows(step)} before={new Map(cacheRows(prev))} />
          <State title="Postgres" hint={`committed, after event ${step.n}`} rows={dbRows(step)} before={new Map(dbRows(prev))} />
          {at === blamedStep && (
            <p className="rounded-lg bg-bad-bg p-3 text-sm text-bad" data-testid="broken-here">
              <strong>Rule broken here.</strong> {trace.violation.reason}
            </p>
          )}
        </div>
      </div>
    </div>
  )
}
