import { useCallback, useEffect, useState, type ReactNode } from 'react'
import { active, api, cap, usePoll, type Scenario, type Summary } from './api'
import { RunPage } from './RunPage'

export function navigate(to: string) {
  history.pushState(null, '', to)
  window.dispatchEvent(new PopStateEvent('popstate'))
  window.scrollTo(0, 0)
}

export function Link({ to, className, children, current }: { to: string; className?: string; children: ReactNode; current?: boolean }) {
  return (
    <a
      href={to}
      className={className}
      aria-current={current ? 'page' : undefined}
      onClick={(e) => {
        if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return
        e.preventDefault()
        navigate(to)
      }}
    >
      {children}
    </a>
  )
}

export const when = (s: string) => new Date(s).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })

const words: Record<string, string> = {
  VIOLATION: 'Violation',
  NONE_FOUND: 'None found',
  UNCONFIRMED: 'Unconfirmed',
  NOT_CONTROLLED: 'Not controlled',
  UNSUPPORTED: 'Unsupported',
  ERROR: 'Error',
  DIVERGED: 'Diverged',
  REPRODUCED: 'Reproduced',
  queued: 'Queued',
  running: 'Running',
  canceled: 'Canceled',
  done: 'Done',
}

export function Badge({ verdict }: { verdict: string }) {
  const tone =
    verdict === 'VIOLATION' || verdict === 'ERROR'
      ? 'bg-bad-bg text-bad'
      : verdict === 'NONE_FOUND' || verdict === 'REPRODUCED'
        ? 'bg-good-bg text-good'
        : ['UNCONFIRMED', 'NOT_CONTROLLED', 'UNSUPPORTED', 'DIVERGED'].includes(verdict)
          ? 'bg-warn-bg text-warn'
          : 'bg-sel text-text'
  return <span className={`inline-block rounded px-2 py-0.5 text-sm font-medium whitespace-nowrap ${tone}`}>{words[verdict] ?? verdict}</span>
}

export function ErrorBox({ text }: { text: string }) {
  return (
    <p role="alert" className="rounded-lg bg-bad-bg p-3 text-bad">
      {text}
    </p>
  )
}

function NewCheck({ scenarios, onStart }: { scenarios: Scenario[]; onStart: () => void }) {
  const [scenario, setScenario] = useState('stale_fill')
  const [variant, setVariant] = useState('buggy')
  const [strategy, setStrategy] = useState('random')
  const [seed, setSeed] = useState(1)
  const [runs, setRuns] = useState(300)
  const [shrink, setShrink] = useState(true)
  const [problem, setProblem] = useState('')
  const [sending, setSending] = useState(false)
  const s = scenarios.find((x) => x.name === scenario)
  const faults = Object.entries(s?.faults ?? {}).filter(([, n]) => n > 0)
  return (
    <form
      className="card p-5"
      aria-label="New check"
      onSubmit={async (e) => {
        e.preventDefault()
        setSending(true)
        setProblem('')
        try {
          const r = await api.start({ scenario, variant, strategy, seed, runs, shrink })
          onStart()
          navigate(`/runs/${r.id}`)
        } catch (err) {
          setProblem((err as Error).message)
          setSending(false)
        }
      }}
    >
      <h2 className="h2 mb-3">New check</h2>
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-6">
        <div className="sm:col-span-2">
          <label className="label" htmlFor="scenario">
            App
          </label>
          <select id="scenario" className="field" value={scenario} onChange={(e) => setScenario(e.target.value)}>
            {scenarios.map((x) => (
              <option key={x.name} value={x.name}>
                {x.title}
                {x.held_out ? ' (held out)' : ''}
              </option>
            ))}
          </select>
        </div>
        <div>
          <label className="label" htmlFor="variant">
            Version
          </label>
          <select id="variant" className="field" value={variant} onChange={(e) => setVariant(e.target.value)}>
            <option value="buggy">Buggy</option>
            <option value="fixed">Fixed</option>
          </select>
        </div>
        <div>
          <label className="label" htmlFor="strategy">
            Search
          </label>
          <select id="strategy" className="field" value={strategy} onChange={(e) => setStrategy(e.target.value)}>
            <option value="random">Random</option>
            <option value="pct">PCT</option>
            <option value="exhaustive">Exhaustive</option>
          </select>
        </div>
        <div>
          <label className="label" htmlFor="seed">
            Seed
          </label>
          <input id="seed" className="field" type="number" min={0} max={999999999} required value={seed} onChange={(e) => setSeed(Number(e.target.value))} />
        </div>
        <div>
          <label className="label" htmlFor="runs">
            Most schedules
          </label>
          <input id="runs" className="field" type="number" min={1} max={2000} required value={runs} onChange={(e) => setRuns(Number(e.target.value))} />
        </div>
      </div>
      {s && (
        <p className="mt-3 text-sm text-muted">
          {s.description} {s.requests} requests. Rules: {s.rules.map((r) => r.name).join(', ')}.
          {faults.length > 0 && ` Faults: ${faults.map(([k, n]) => `${k} ×${n}`).join(', ')}.`}
        </p>
      )}
      <div className="mt-3 flex flex-wrap items-center gap-4">
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" className="size-4 accent-accent" checked={shrink} onChange={(e) => setShrink(e.target.checked)} />
          Shrink what is found
        </label>
        <button className="btn btn-primary" disabled={sending}>
          Start check
        </button>
      </div>
      {problem && (
        <div className="mt-3">
          <ErrorBox text={problem} />
        </div>
      )}
    </form>
  )
}

function RunTable({ runs }: { runs: Summary[] }) {
  return (
    <div className="card overflow-x-auto" role="region" aria-label="Runs" tabIndex={0}>
      <table className="w-full min-w-[46rem] text-left text-sm">
        <thead>
          <tr className="border-b border-line text-muted">
            {['App', 'Version', 'Search', 'Result', 'Schedules', 'Events before and after', 'Started'].map((h) => (
              <th key={h} scope="col" className="px-3 py-2 font-medium">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {runs.map((r) => (
            <tr key={r.id} className="border-b border-line last:border-0">
              <th scope="row" className="px-3 py-2 font-medium">
                <Link to={`/runs/${r.id}`} className="link">
                  {r.title}
                </Link>
              </th>
              <td className="px-3 py-2">{cap(r.variant)}</td>
              <td className="px-3 py-2">
                {cap(r.strategy)}, seed {r.seed}
              </td>
              <td className="px-3 py-2">
                <Badge verdict={active(r) ? r.status : (r.verdict ?? r.status)} />
              </td>
              <td className="px-3 py-2 tabular-nums">
                {r.runs} of {r.max_runs}
              </td>
              <td className="px-3 py-2 tabular-nums">{r.steps_before ? r.steps_after ? `${r.steps_before} to ${r.steps_after}` : `${r.steps_before}, not shrunk` : '–'}</td>
              <td className="px-3 py-2 whitespace-nowrap text-muted">{when(r.created)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

function Runs() {
  const { data: runs, error, refresh } = usePoll(
    api.runs,
    useCallback((rs: Summary[]) => rs.some(active), []),
  )
  const { data: scenarios, error: scnError } = usePoll(
    api.scenarios,
    useCallback(() => false, []),
  )
  const [filter, setFilter] = useState('all')
  const shown = (runs ?? []).filter((r) => filter === 'all' || (filter === 'active' ? active(r) : r.verdict === filter))
  return (
    <div className="space-y-6">
      <div>
        <h1>Runs</h1>
        <p className="text-muted">Each run searches the orders in which an app’s cache and database operations can happen.</p>
      </div>
      {(error || scnError) && <ErrorBox text={error || scnError} />}
      {scenarios && <NewCheck scenarios={scenarios} onStart={refresh} />}
      <div className="flex items-center justify-between gap-3">
        <h2 className="h2">History</h2>
        <div className="flex items-center gap-2">
          <label htmlFor="filter" className="text-sm text-muted">
            Show
          </label>
          <select id="filter" className="field w-auto" value={filter} onChange={(e) => setFilter(e.target.value)}>
            <option value="all">All</option>
            <option value="active">Active</option>
            <option value="VIOLATION">Violation</option>
            <option value="NONE_FOUND">None found</option>
            <option value="ERROR">Error</option>
            <option value="NOT_CONTROLLED">Not controlled</option>
          </select>
        </div>
      </div>
      {runs && (shown.length > 0 ? <RunTable runs={shown} /> : <p className="card p-6 text-muted">No runs to show. Start a check above.</p>)}
    </div>
  )
}

function Findings() {
  const { data: runs, error } = usePoll(
    api.runs,
    useCallback((rs: Summary[]) => rs.some(active), []),
  )
  const found = (runs ?? []).filter((r) => r.rule)
  return (
    <div className="space-y-6">
      <div>
        <h1>Findings</h1>
        <p className="text-muted">Broken rules. Only a finding that replayed counts; the others are marked unconfirmed.</p>
      </div>
      {error && <ErrorBox text={error} />}
      {runs && found.length === 0 && <p className="card p-6 text-muted">No findings. A run that finds nothing only says “none found within this budget”.</p>}
      <ul className={found.length > 0 ? 'card divide-y divide-line' : ''}>
        {found.map((r) => (
          <li key={r.id} className="p-5">
            <div className="flex flex-wrap items-center gap-3">
              <Badge verdict={r.verdict ?? r.status} />
              <h2 className="font-semibold">
                <Link to={`/runs/${r.id}`} className="link">
                  {r.title}
                </Link>
              </h2>
              <span className="text-sm text-muted">
                {r.rule}, {r.strategy}, found in run {r.found_run}
                {r.steps_after ? `, shrunk from ${r.steps_before} to ${r.steps_after} events` : ''}
              </span>
            </div>
            <p className="mt-2">{cap(r.reason ?? '')}.</p>
          </li>
        ))}
      </ul>
    </div>
  )
}

function useTheme() {
  const [theme, setTheme] = useState(() => {
    try {
      return localStorage.getItem('theme') ?? (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')
    } catch {
      return 'light'
    }
  })
  useEffect(() => {
    document.documentElement.dataset.theme = theme
    try {
      localStorage.setItem('theme', theme)
    } catch {
      // storage is off; the choice lasts until the page closes
    }
  }, [theme])
  return { theme, toggle: () => setTheme((t) => (t === 'dark' ? 'light' : 'dark')) }
}

export function App() {
  const [path, setPath] = useState(location.pathname)
  const { theme, toggle } = useTheme()
  useEffect(() => {
    const on = () => setPath(location.pathname)
    window.addEventListener('popstate', on)
    return () => window.removeEventListener('popstate', on)
  }, [])
  const run = /^\/runs\/([0-9a-f]{12})$/.exec(path)?.[1]
  const nav = (to: string, label: string, current: boolean) => (
    <Link to={to} current={current} className={`rounded px-2 py-1 text-sm ${current ? 'font-semibold' : 'text-muted hover:text-text'}`}>
      {label}
    </Link>
  )
  return (
    <>
      <a href="#main" className="sr-only focus:not-sr-only focus:absolute focus:left-2 focus:top-2 focus:bg-panel focus:p-2">
        Skip to content
      </a>
      <header className="border-b border-line bg-panel">
        <div className="mx-auto flex max-w-6xl flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3">
          <span className="flex items-center gap-2 font-semibold tracking-tight">
            <img src="/favicon.svg" alt="" width="22" height="22" />
            Cache-Consistency Checker
          </span>
          <nav aria-label="Main" className="flex gap-1">
            {nav('/', 'Runs', path === '/' || !!run)}
            {nav('/findings', 'Findings', path === '/findings')}
          </nav>
          <button className="btn ml-auto" onClick={toggle}>
            {theme === 'dark' ? 'Light theme' : 'Dark theme'}
          </button>
        </div>
      </header>
      <main id="main" className="mx-auto max-w-6xl px-4 py-6">
        {run ? (
          <RunPage key={run} id={run} />
        ) : path === '/findings' ? (
          <Findings />
        ) : path === '/' ? (
          <Runs />
        ) : (
          <div>
            <h1>Page not found</h1>
            <Link to="/" className="link">
              Go to runs
            </Link>
          </div>
        )}
      </main>
    </>
  )
}
