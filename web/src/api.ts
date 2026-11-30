import { useCallback, useEffect, useRef, useState } from 'react'

export type Value = string | null

export interface Event {
  kind: 'start' | 'op' | 'late' | 'reply' | 'drop_before' | 'drop_after' | 'expire' | 'crash'
  lane?: string
  n?: number
  text?: string
}

export interface Step {
  n: number
  event: Event
  reply?: string
  note?: string
  ended?: string[]
  cache: Record<string, string>
  db: Record<string, Value>
}

export interface Violation {
  rule: string
  object: string
  request?: string
  step: number
  value: Value
  reason: string
}

export interface ScenarioRequest {
  id: string
  client: string
  method: string
  path: string
}

export interface Trace {
  scenario: { name: string; requests: ScenarioRequest[]; objects: { name: string; cache: { key: string } }[] }
  steps: Step[]
  violation: Violation
  one_minimal: boolean
}

export interface Replays {
  reproduced: number
  tried: number
  detail?: string
}

export interface Finding {
  confirmed: boolean
  run: number
  after_ms: number
  original: Trace
  shrunk?: Trace
  shrink_runs: number
  shrink_note?: string
  replays: Replays
  shrunk_replays: Replays
}

export interface Progress {
  runs: number
  distinct: number
  orders: number
  elapsed_ns: number
  steps: number
}

export interface Report {
  verdict: string
  meaning: string
  detail?: string
  runs: number
  pruned: number
  distinct: number
  orders: number
  exhausted: boolean
  elapsed_ms: number
  notes?: string[]
  progress?: Progress[]
  finding?: Finding
}

export interface ReplayRun {
  at: string
  which: string
  verdict: string
  detail: string
  replays: Replays
}

export interface Run {
  id: string
  created: string
  scenario: string
  title: string
  variant: string
  strategy: string
  seed: number
  max_runs: number
  shrink: boolean
  status: 'queued' | 'running' | 'done' | 'canceled'
  phase: string
  live?: Progress
  report?: Report
  replays: ReplayRun[] | null
}

export interface Summary extends Run {
  verdict?: string
  runs: number
  rule?: string
  reason?: string
  found_run?: number
  steps_before?: number
  steps_after?: number
}

export interface Scenario {
  name: string
  title: string
  description: string
  held_out: boolean
  requests: number
  rules: { name: string; max_events?: number }[]
  faults: Record<string, number>
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const r = await fetch(path, {
    method,
    headers: method === 'GET' ? {} : { 'X-CCC': '1', 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const text = await r.text()
  let data: unknown
  try {
    data = JSON.parse(text)
  } catch {
    data = { error: text.trim() }
  }
  if (!r.ok) throw new Error((data as { error?: string }).error || `The server answered ${r.status}`)
  return data as T
}

export const api = {
  scenarios: () => call<Scenario[]>('GET', '/api/scenarios'),
  runs: () => call<Summary[]>('GET', '/api/runs'),
  run: (id: string) => call<Run>('GET', `/api/runs/${id}`),
  start: (b: { scenario: string; variant: string; strategy: string; seed: number; runs: number; shrink: boolean }) =>
    call<Summary>('POST', '/api/runs', b),
  cancel: (id: string) => call('POST', `/api/runs/${id}/cancel`),
  remove: (id: string) => call('DELETE', `/api/runs/${id}`),
  replay: (id: string, which: string, times: number) => call('POST', `/api/runs/${id}/replay`, { which, times }),
  shrink: (id: string) => call('POST', `/api/runs/${id}/shrink`),
}

export const active = (r: { status: string }) => r.status === 'queued' || r.status === 'running'

/** Loads data and loads it again every second while busy(data) is true. */
export function usePoll<T>(load: () => Promise<T>, busy: (t: T) => boolean) {
  const [data, setData] = useState<T>()
  const [error, setError] = useState('')
  const [tick, setTick] = useState(0)
  const busyRef = useRef(busy)
  busyRef.current = busy
  useEffect(() => {
    let timer: number | undefined
    let live = true
    const go = async () => {
      try {
        const d = await load()
        if (!live) return
        setData(d)
        setError('')
        if (busyRef.current(d)) timer = window.setTimeout(go, 1000)
      } catch (e) {
        if (!live) return
        setError((e as Error).message)
        timer = window.setTimeout(go, 5000)
      }
    }
    void go()
    return () => {
      live = false
      window.clearTimeout(timer)
    }
  }, [load, tick])
  const refresh = useCallback(() => setTick((t) => t + 1), [])
  return { data, error, refresh }
}

export const show = (v: Value | undefined) => (v === undefined ? 'absent' : v === null ? 'no row' : v)

/** How often the schedule leaves an unfinished request, plus injected faults. */
export function switches(t: Trace): number {
  const ended = new Set<string>()
  let n = 0
  let last = ''
  for (const s of t.steps) {
    if (['late', 'drop_before', 'drop_after', 'expire', 'crash'].includes(s.event.kind)) n++
    const l = s.event.lane ?? ''
    if (l) {
      if (last && last !== l && !ended.has(last)) n++
      last = l
    }
    s.ended?.forEach((e) => ended.add(e))
  }
  return n
}

export const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)
