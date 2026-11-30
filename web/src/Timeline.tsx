import { useEffect, useRef, useState } from 'react'
import { cap, show, type Step, type Trace } from './api'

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
      <h4 className="flex items-baseline justify-between gap-2 text-sm font-semibold">
        {title}
        <span className="text-xs font-normal text-muted">{hint}</span>
      </h4>
      <dl className="mt-2 space-y-1">
        {rows.map(([k, v]) => {
          const changed = before.size > 0 && before.get(k) !== v
          return (
            <div key={k} className={`-mx-1 rounded px-1 py-1 ${changed ? 'bg-sel' : ''}`}>
              <dt className="text-xs text-muted">{k}</dt>
              <dd className="op" data-testid={`state-${title}-${k}`}>
                {v}
                {changed && <span className="ml-2 font-sans text-xs text-accent">changed</span>}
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
  const moved = useRef(false)
  useEffect(() => setAt(trace.steps.length - 1), [trace])
  useEffect(() => {
    if (moved.current) row.current?.scrollIntoView({ block: 'nearest' })
  }, [at])

  const lanes = trace.scenario.requests
  const events = trace.steps.some((s) => !s.event.lane)
  const step = trace.steps[Math.min(at, last)] as Step
  const prev = trace.steps[at - 1]
  const cacheRows = (s?: Step): [string, string][] =>
    s ? trace.scenario.objects.map((o) => [o.cache.key, show(s.cache[o.cache.key])]) : []
  const dbRows = (s?: Step): [string, string][] => (s ? trace.scenario.objects.map((o) => [o.name, show(s.db[o.name])]) : [])
  const go = (i: number) => {
    moved.current = true
    setAt(Math.max(0, Math.min(last, i)))
  }
  const blamed = trace.violation.request
  const blamedStep = blamed ? trace.steps.findIndex((s) => s.ended?.includes(blamed)) : last

  // Columns: one per request, then the environment for events that belong to no request.
  const env = lanes.length
  const cols = lanes.length + (events ? 1 : 0)
  const col = (s?: Step) => (!s ? -1 : s.event.lane ? lanes.findIndex((l) => l.id === s.event.lane) : env)
  const first = lanes.map((_, c) => trace.steps.findIndex((s) => col(s) === c))
  const end = lanes.map((l) => trace.steps.findIndex((s) => s.ended?.includes(l.id)))

  const cell = (s: Step, i: number, c: number) => {
    const here = col(s)
    const mine = here === c
    const from = col(trace.steps[i - 1])
    const to = col(trace.steps[i + 1])
    const lo = Math.min(here, to)
    const hi = Math.max(here, to)
    const crosses = to >= 0 && to !== here && c >= lo && c <= hi
    const f = first[c] ?? -1
    const e = end[c] ?? -1
    const alive = c < env && f >= 0 && i >= f && (e < 0 || i <= e)
    const fault = isFault(s.event.kind)
    const lane = lanes[c]
    return (
      <td key={c} className="relative py-2 pr-3 pl-9 align-top">
        {alive && <span aria-hidden className={`rail ${i === f ? 'from' : ''} ${i === e ? 'to' : ''}`} />}
        {mine && from >= 0 && <span aria-hidden className="thread in" />}
        {mine && to >= 0 && <span aria-hidden className="thread out" />}
        {crosses && <span aria-hidden className={`thread across ${c === lo ? 'start' : ''} ${c === hi ? 'end' : ''}`} />}
        {mine && <span aria-hidden className={`node ${i === at ? 'now' : ''} ${fault ? 'fault' : ''} ${i === blamedStep ? 'broken' : ''}`} />}
        {mine && (
          <div className={`op ${fault ? 'text-warn' : ''}`}>
            {labels[s.event.kind] && <span className="mr-1 font-sans text-xs text-muted">{labels[s.event.kind]}</span>}
            {s.event.kind !== 'start' && s.event.text}
            {s.reply && <span className="block text-muted">{s.reply}</span>}
            {s.note && <span className="block font-sans text-xs text-warn">{s.note}</span>}
          </div>
        )}
        {lane && s.ended?.includes(lane.id) && <span className="text-xs text-muted">finished</span>}
      </td>
    )
  }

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
        <span className="text-sm text-muted tabular-nums" data-testid="position">
          Event {at + 1} of {last + 1}
        </span>
      </div>
      <div className="grid gap-6 lg:grid-cols-[minmax(0,1fr)_19rem]">
        <div className="card overflow-x-auto" tabIndex={0} role="region" aria-label="Schedule, one column per request">
          <table className="w-full table-fixed border-collapse text-left" style={{ minWidth: `${3 + cols * 11}rem` }}>
            <thead>
              <tr className="border-b border-line">
                <th scope="col" className="w-12 py-2 pl-3 align-top text-xs font-normal text-muted">
                  <span className="sr-only">Event </span>#
                </th>
                {lanes.map((l) => (
                  <th key={l.id} scope="col" className="py-2 pr-3 pl-3 align-top">
                    <span className="text-sm font-semibold">{l.id}</span>
                    <span className="op block font-normal text-muted">
                      {l.method} {l.path}
                    </span>
                  </th>
                ))}
                {events && (
                  <th scope="col" className="py-2 pr-3 pl-3 align-top text-sm font-semibold">
                    Environment
                  </th>
                )}
              </tr>
            </thead>
            <tbody>
              {trace.steps.map((s, i) => (
                <tr key={s.n} ref={i === at ? row : undefined} onClick={() => go(i)} className={`cursor-pointer ${i === at ? 'bg-sel' : 'hover:bg-bg'}`}>
                  <td className="py-1.5 pl-2 align-top">
                    <button
                      className="min-h-6 min-w-6 cursor-pointer rounded px-1 text-left text-xs text-muted tabular-nums"
                      aria-label={`Go to event ${s.n}`}
                      aria-current={i === at ? 'step' : undefined}
                      onClick={() => go(i)}
                    >
                      {s.n}
                    </button>
                  </td>
                  {Array.from({ length: cols }, (_, c) => cell(s, i, c))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <div className="order-first space-y-3 lg:order-none lg:sticky lg:top-4 lg:self-start" aria-live="polite">
          {at === blamedStep && (
            <p className="rounded-lg bg-bad-bg p-3 text-sm text-bad" data-testid="broken-here">
              <strong className="font-semibold">The rule breaks here.</strong> {cap(trace.violation.reason)}.
            </p>
          )}
          <State title="Redis" hint={`after event ${step.n}`} rows={cacheRows(step)} before={new Map(cacheRows(prev))} />
          <State title="Postgres" hint={`committed, after event ${step.n}`} rows={dbRows(step)} before={new Map(dbRows(prev))} />
        </div>
      </div>
    </div>
  )
}
