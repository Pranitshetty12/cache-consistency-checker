import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

const shots = 'test-results/shots'

async function accessible(page: Page) {
  const r = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21aa']).analyze()
  expect(r.violations.map((v) => `${v.id}: ${v.nodes[0]?.html}`)).toEqual([])
}

async function noSideScroll(page: Page) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
}

async function start(page: Page, variant: string, strategy: string, opts: { runs?: number; shrink?: boolean; app?: string } = {}) {
  await page.goto('/')
  await page.getByLabel('App', { exact: true }).selectOption(opts.app ?? 'stale_fill')
  await page.getByLabel('Version').selectOption(variant)
  await page.getByLabel('Search').selectOption(strategy)
  await page.getByLabel('Seed').fill('1')
  await page.getByLabel('Most schedules').fill(String(opts.runs ?? 300))
  await page.getByLabel('Shrink what is found').setChecked(opts.shrink ?? true)
  await page.getByRole('button', { name: 'Start check' }).click()
  await expect(page).toHaveURL(/\/runs\/[0-9a-f]{12}$/)
}

const result = (page: Page) => page.getByRole('region', { name: 'Result' })

test('empty findings page says what nothing means', async ({ page }) => {
  await page.goto('/findings')
  await expect(page.getByRole('heading', { name: 'Findings' })).toBeVisible()
  await accessible(page)
})

test('a check finds the bug, shrinks it and replays it', async ({ page }) => {
  await start(page, 'buggy', 'random')
  await expect(result(page).getByText('Violation', { exact: true })).toBeVisible({ timeout: 90_000 })
  await expect(page.getByText('Not shrunk yet')).toHaveCount(0)

  // Before and after shrinking.
  const compare = page.getByRole('table', { name: 'Before and after shrinking' })
  await expect(compare).toContainText('Requests42')
  const total = async () => Number((await page.getByTestId('position').innerText()).split(' of ')[1])
  const after = await total()
  await page.getByRole('button', { name: 'Before shrinking' }).click()
  expect(await total()).toBeGreaterThan(after)
  await page.getByRole('button', { name: 'After shrinking' }).click()
  expect(await total()).toBe(after)

  // Step through the timeline.
  await expect(page.getByTestId('broken-here')).toBeVisible()
  await expect(page.getByTestId('state-Redis-item:1')).toContainText('old')
  await expect(page.getByTestId('state-Postgres-item1')).toContainText('new')
  await page.getByRole('button', { name: 'First' }).click()
  await expect(page.getByTestId('position')).toHaveText(`Event 1 of ${after}`)
  await expect(page.getByTestId('state-Redis-item:1')).toContainText('absent')
  await expect(page.getByTestId('broken-here')).toHaveCount(0)
  await page.getByRole('button', { name: 'Next' }).click()
  await expect(page.getByTestId('position')).toHaveText(`Event 2 of ${after}`)
  await page.getByRole('button', { name: 'Previous' }).click()
  await page.getByLabel('Event', { exact: true }).fill(String(after))
  await expect(page.getByTestId('broken-here')).toBeVisible()
  await page.getByRole('button', { name: 'Go to event 3' }).click()
  await expect(page.getByTestId('position')).toHaveText(`Event 3 of ${after}`)
  await page.keyboard.press('ArrowDown')
  await expect(page.getByTestId('position')).toHaveText(`Event 4 of ${after}`)
  await page.getByRole('button', { name: 'Last' }).click()
  await expect(page.getByRole('button', { name: 'Next' })).toBeDisabled()

  // Replay both schedules.
  await page.getByLabel('Times').fill('3')
  await page.getByRole('button', { name: 'Replay shrunk' }).click()
  await expect(page.getByTestId('replays')).toContainText('shrunk, 3 of 3', { timeout: 60_000 })
  await page.getByRole('button', { name: 'Before shrinking' }).click()
  await page.getByRole('button', { name: 'Replay original' }).click()
  await expect(page.getByTestId('replays')).toContainText('original, 3 of 3', { timeout: 60_000 })
  await expect(page.getByTestId('replays').getByText('Reproduced')).toHaveCount(2)

  const download = page.waitForEvent('download')
  await page.getByRole('link', { name: 'Download trace' }).click()
  expect((await download).suggestedFilename()).toMatch(/^trace-[0-9a-f]{12}\.json$/)

  await page.getByRole('button', { name: 'After shrinking' }).click()
  await accessible(page)
  await page.screenshot({ path: `${shots}/run-light.png`, fullPage: true })
  await page.getByRole('button', { name: 'Dark theme' }).click()
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark')
  await accessible(page)
  await page.screenshot({ path: `${shots}/run-dark.png`, fullPage: true })
  await page.reload()
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark')
  await page.getByRole('button', { name: 'Light theme' }).click()

  await page.setViewportSize({ width: 375, height: 812 })
  await noSideScroll(page)
  await page.screenshot({ path: `${shots}/run-mobile.png`, fullPage: true })
})

test('frames for the README', async ({ page }) => {
  await page.setViewportSize({ width: 1180, height: 760 })
  await start(page, 'buggy', 'random')
  await expect(result(page).getByText('Violation', { exact: true })).toBeVisible({ timeout: 90_000 })
  const timeline = page.getByRole('heading', { name: 'Timeline' })
  await page.getByRole('button', { name: 'First' }).click()
  await timeline.evaluate((e) => window.scrollTo(0, e.getBoundingClientRect().top + window.scrollY - 16))
  const total = Number((await page.getByTestId('position').innerText()).split(' of ')[1])
  for (let i = 1; i <= total; i++) {
    await page.screenshot({ path: `${shots}/frame-${i}.png` })
    if (i < total) await page.getByRole('button', { name: 'Next' }).click()
  }
})

test('a finding can be shrunk later', async ({ page }) => {
  await start(page, 'buggy', 'pct', { shrink: false })
  await expect(result(page).getByText('Violation', { exact: true })).toBeVisible({ timeout: 90_000 })
  await expect(page.getByText('Not shrunk yet')).toBeVisible()
  await page.getByRole('button', { name: 'Shrink', exact: true }).click()
  await expect(page.getByRole('table', { name: 'Before and after shrinking' })).toBeVisible({ timeout: 90_000 })
})

test('the fixed version reports none found within the budget', async ({ page }) => {
  await start(page, 'fixed', 'random', { runs: 60 })
  await expect(result(page).getByText('None found', { exact: true })).toBeVisible({ timeout: 90_000 })
  await expect(result(page)).toContainText('None found within this budget')
  await expect(result(page).getByRole('img')).toBeVisible()
  await page.screenshot({ path: `${shots}/run-none-found.png`, fullPage: true })
})

test('exhaustive search shows pruning', async ({ page }) => {
  await start(page, 'fixed', 'exhaustive', { runs: 60, app: 'delete_before_commit' })
  await expect(result(page).getByText('None found', { exact: true })).toBeVisible({ timeout: 90_000 })
  await expect(result(page)).toContainText('Pruned')
})

test('cancel, filter and delete', async ({ page }) => {
  await start(page, 'fixed', 'random', { runs: 2000 })
  await page.getByRole('button', { name: 'Cancel' }).click()
  await expect(result(page).getByText('Canceled').first()).toBeVisible({ timeout: 60_000 })
  const url = page.url()

  await page.getByRole('link', { name: 'Runs', exact: true }).click()
  await page.getByLabel('Show').selectOption('VIOLATION')
  await expect(page.getByRole('row').nth(1)).toContainText('Violation')
  await page.getByLabel('Show').selectOption('ERROR')
  await expect(page.getByText('No runs to show')).toBeVisible()
  await page.getByLabel('Show').selectOption('all')
  await accessible(page)
  await page.screenshot({ path: `${shots}/runs-light.png`, fullPage: true })
  await page.getByRole('button', { name: 'Dark theme' }).click()
  await accessible(page)
  await page.screenshot({ path: `${shots}/runs-dark.png`, fullPage: true })

  await page.goto(url)
  page.once('dialog', (d) => d.dismiss())
  await page.getByRole('button', { name: 'Delete run' }).click()
  await expect(page).toHaveURL(url)
  page.once('dialog', (d) => d.accept())
  await page.getByRole('button', { name: 'Delete run' }).click()
  await expect(page).toHaveURL(/\/$/)
  await page.goto(url)
  await expect(page.getByRole('alert')).toContainText('no such run')
})

test('findings list and not found page', async ({ page }) => {
  await page.goto('/')
  await page.getByRole('link', { name: 'Findings' }).click()
  await expect(page.getByRole('listitem').first()).toContainText('converges')
  await accessible(page)
  await page.screenshot({ path: `${shots}/findings-light.png`, fullPage: true })
  await page.getByRole('listitem').first().getByRole('link').click()
  await expect(page).toHaveURL(/\/runs\//)
  await page.goBack()
  await expect(page.getByRole('heading', { name: 'Findings' })).toBeVisible()
  await page.goto('/nothing')
  await expect(page.getByRole('heading', { name: 'Page not found' })).toBeVisible()
  await page.setViewportSize({ width: 375, height: 812 })
  for (const p of ['/', '/findings']) {
    await page.goto(p)
    await noSideScroll(page)
    await accessible(page)
  }
  await page.screenshot({ path: `${shots}/findings-mobile.png`, fullPage: true })
})

test('a server problem is shown', async ({ page }) => {
  await page.route('**/api/runs', (r) => r.fulfill({ status: 429, body: '{"error":"too many runs are waiting"}' }))
  await page.goto('/')
  await expect(page.getByRole('alert').first()).toContainText('too many runs')
})
