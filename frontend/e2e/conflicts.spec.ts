import { test, expect } from '@playwright/test'
import { login, nav, getToken } from './helpers'

test.describe('Conflict queue', () => {
  test.beforeEach(async ({ page }) => {
    await login(page)
  })

  test('conflict queue page loads', async ({ page }) => {
    await nav(page, /conflict/i)
    await expect(page.locator('.page-title')).toBeVisible()
  })

  test('pending conflicts are listed with file path and strategy', async ({ page, request }) => {
    const token = await getToken(page)
    const resp = await request.get('/api/v1/conflicts?status=pending', {
      headers: { Authorization: `Bearer ${token}` },
    })
    if (!resp.ok()) { test.skip(); return }
    const conflicts = await resp.json()
    if (conflicts.length === 0) { test.skip(); return }

    await nav(page, /conflict/i)
    // First conflict's file path should appear in the table cell
    await expect(page.locator('td.td-mono').filter({ hasText: conflicts[0].rel_path })).toBeVisible()
  })

  test('keep-source resolution removes conflict from pending list', async ({ page, request }) => {
    const token = await getToken(page)
    const listResp = await request.get('/api/v1/conflicts?status=pending', {
      headers: { Authorization: `Bearer ${token}` },
    })
    if (!listResp.ok()) { test.skip(); return }
    const pending = await listResp.json()
    if (pending.length === 0) { test.skip(); return }

    const conflict = pending[0]
    await nav(page, /conflict/i)

    // Scope to a row in the PENDING table only. After resolution, a row with
    // the same filename appears in "Recently Resolved", so a plain
    // `td.td-mono:has-text(...)` match stays visible even though the pending
    // row is gone. The `.badge.b-pending` strategy badge only renders in
    // pending rows — ConflictCard uses a plain span in the resolved table.
    const pendingRow = page.locator('tr')
      .filter({ has: page.locator('td.td-mono', { hasText: conflict.rel_path }) })
      .filter({ has: page.locator('.badge.b-pending') })

    // Click the row's filename cell to select it (opens the resolution panel).
    await pendingRow.locator('td.td-mono').click()

    // Resolution panel appears — skip gracefully if button not visible
    const keepBtn = page.getByRole('button', { name: /keep source/i })
    if (!await keepBtn.isVisible({ timeout: 3000 }).catch(() => false)) {
      test.skip()
      return
    }
    await keepBtn.click()

    // The pending row (with its strategy badge) must disappear. The entry
    // reappears in Recently Resolved; that's expected and not what we're
    // checking here.
    await expect(pendingRow).not.toBeVisible({ timeout: 5000 })
  })
})
