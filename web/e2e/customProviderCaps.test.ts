/**
 * A compatible provider node's models can be capability-edited from the
 * dashboard, and the pin actually changes what the gateway resolves.
 *
 * The override is stored under the node's storage id, which is the key the
 * editor and GET /api/models/caps address. /v1/models publishes the same model
 * under the node's prefix, so a lookup that used the prefix alone silently
 * ignored every pin. This drives the real button in Chromium, saves through the
 * real modal, and then reads the value back from the served API.
 */
import { afterAll, beforeAll, describe, expect, test } from 'bun:test'
import type { Page } from '@playwright/test'
import { startDashboard, type Dashboard } from './harness'

const PORT = 20479
const PREFIX = 'e2ecaps'
const MODEL_ID = 'custom-caps-model'
let app: Dashboard
let page: Page
let nodeId = ''

interface CapsResponse {
  provider: string
  model: string
  capsOverride: Record<string, boolean | number>
  detected: Record<string, unknown>
}

async function readCaps(): Promise<CapsResponse> {
  const res = await page.request.get(
    `${app.baseURL}/api/providers/${encodeURIComponent(nodeId)}/models/${encodeURIComponent(MODEL_ID)}/caps`,
  )
  expect(res.ok()).toBe(true)
  return (await res.json()) as CapsResponse
}

beforeAll(async () => {
  app = await startDashboard(PORT)
  page = app.page
  const node = await page.request.post(`${app.baseURL}/api/provider-nodes`, {
    data: {
      name: 'E2E Caps Node',
      prefix: PREFIX,
      apiType: 'openai-compatible',
      type: 'openai-compatible',
      baseUrl: 'https://example.invalid/v1',
      urlSuffix: 'e2ecaps',
    },
  })
  if (!node.ok()) console.log('create node failed', node.status(), await node.text())
  expect(node.ok()).toBe(true)
  const nodes = (await (await page.request.get(`${app.baseURL}/api/provider-nodes`)).json()) as {
    nodes: Array<{ id: string; prefix?: string }>
  }
  nodeId = nodes.nodes.find((n) => n.prefix === PREFIX)?.id ?? ''
  expect(nodeId).not.toBe('')
  const seeded = await page.request.post(`${app.baseURL}/api/models/custom`, {
    data: {
      key: `${nodeId}|${MODEL_ID}|llm`,
      value: { providerAlias: nodeId, id: MODEL_ID, type: 'llm', name: MODEL_ID },
    },
  })
  expect(seeded.ok()).toBe(true)
  await page.goto(`${app.baseURL}/dashboard/providers/${encodeURIComponent(nodeId)}`)
}, 120_000)

afterAll(async () => {
  await app.stop()
})

describe('capability editor on a custom provider node', () => {
  test('pinning vision and a context window persists and shows on the row', async () => {
    // No pin yet: the editor starts empty and the row shows no vision chip.
    const before = await readCaps()
    expect(before.capsOverride).toEqual({})

    await page.getByTitle('Edit capabilities').first().click()
    await page.getByText('Model capabilities').waitFor()

    await page.getByLabel('Vision value').selectOption('true')
    await page.getByLabel('Context window value').fill('777777')
    await page.getByRole('button', { name: /^Save$/ }).click()
    await page.getByText('Saved.').waitFor()

    const after = await readCaps()
    expect(after.capsOverride.vision).toBe(true)
    expect(after.capsOverride.contextWindow).toBe(777777)
    // `detected` is what Auto resolves to now, i.e. the applied override.
    expect(after.detected.vision).toBe(true)
    expect(after.detected.contextWindow).toBe(777777)

    // The row re-reads /api/models/caps after a save; the vision chip is the
    // rendered proof that the pin reached the list and not just the database.
    await page.getByText('Vision — Supports image input').first().waitFor()
    // The modal stays open after a save, so it is closed here rather than left
    // to intercept the next test's click on the row button.
    await page.getByRole('button', { name: 'Close', exact: true }).last().click()
    await page.getByText('Model capabilities').waitFor({ state: 'hidden' })
  }, 90_000)

  test('clearing a field restores Auto', async () => {
    await page.getByTitle('Edit capabilities').first().click()
    await page.getByText('Model capabilities').waitFor()
    await page.getByLabel('Reset Vision to Auto').click()
    await page.getByRole('button', { name: /^Save$/ }).click()
    await page.getByText('Saved.').waitFor()

    const after = await readCaps()
    expect(after.capsOverride.vision).toBeUndefined()
    expect(after.capsOverride.contextWindow).toBe(777777)
  }, 90_000)
})
