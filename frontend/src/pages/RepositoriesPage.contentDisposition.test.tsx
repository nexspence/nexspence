import { describe, it, expect, beforeEach } from 'vitest'
import { screen, waitFor, within, fireEvent } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from '@/test/msw/http'
import RepositoriesPage from './RepositoriesPage'
import { renderWithProviders, seedAuthAsAdmin } from '@/test/renderUtils'
import { server } from '@/test/msw/server'
import { fixtures } from '@/test/fixtures'

const rawHosted = fixtures.repository({
  id: 'r1', name: 'raw-hosted', format: 'raw', type: 'hosted', online: true,
  formatConfig: { write_policy: 'deny', content_disposition: 'inline' },
})
const rawProxy = fixtures.repository({
  id: 'r2', name: 'raw-proxy', format: 'raw', type: 'proxy', online: true,
  proxyConfig: { remote_url: 'https://example.com/' },
})

type Body = Record<string, unknown> | null

function capture(method: 'post' | 'put', path: string) {
  const seen: { body: Body } = { body: null }
  server.use(
    http[method](path, async ({ request }) => {
      seen.body = (await request.json()) as Record<string, unknown>
      return HttpResponse.json(fixtures.repository())
    }),
  )
  return seen
}

async function openSettingsFor(name: string) {
  const label = await screen.findByText(name)
  const row = label.closest('div[tabindex]') as HTMLElement
  fireEvent.click(within(row).getByTitle('Settings'))
  await screen.findByText('Repository settings')
}

function save() {
  const form = document.querySelector('form') as HTMLFormElement
  fireEvent.click(within(form).getByRole('button', { name: /^Save$/ }))
}

describe('RepositoriesPage — content disposition', () => {
  beforeEach(() => {
    seedAuthAsAdmin()
    server.use(
      http.get('/service/rest/v1/repositories', () => HttpResponse.json([rawHosted, rawProxy])),
      http.get('/service/rest/v1/blobstores', () =>
        HttpResponse.json([{ id: 'bs-1', name: 'default', type: 'file', quotaBytes: null, usedBytes: 0 }])),
      http.get('/service/rest/v1/cleanup-policies', () => HttpResponse.json([])),
      http.get('/service/rest/v1/routing-rules', () => HttpResponse.json([])),
      http.get('/api/v1/repositories/:name/quota', () =>
        HttpResponse.json({ usedBytes: 1, quotaBytes: null, percentUsed: null })),
    )
  })

  it('creates a raw repository that shows documents in the browser', async () => {
    const user = userEvent.setup()
    const seen = capture('post', '/service/rest/v1/repositories/:format/:type')
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('raw-hosted')
    await user.click(screen.getByRole('button', { name: /Create Repository/ }))
    await screen.findByText('Step 1 of 3')
    await user.click(screen.getByText('maven2'))
    await user.click(await screen.findByRole('option', { name: 'raw' }))
    await user.click(screen.getByRole('button', { name: /Next/ }))
    await screen.findByText('Step 2 of 3')
    await user.type(screen.getByPlaceholderText('my-repo'), 'site')
    await user.click(screen.getByText('Download'))
    await user.click(await screen.findByRole('option', { name: 'Show in browser' }))
    await user.click(screen.getByRole('button', { name: /Next/ }))
    await screen.findByText('Step 3 of 3')
    await user.click(screen.getByRole('button', { name: /^Create$/ }))

    await waitFor(() => expect(seen.body).toBeTruthy())
    expect(seen.body!.formatConfig).toEqual({ write_policy: 'allow', content_disposition: 'inline' })
  })

  it('removes the key when a repository is switched back to download', async () => {
    const user = userEvent.setup()
    const seen = capture('put', '/service/rest/v1/repositories/:format/:type/:name')
    renderWithProviders(<RepositoriesPage />)
    await openSettingsFor('raw-hosted')
    await user.click(screen.getByText('Show in browser'))
    await user.click(await screen.findByRole('option', { name: 'Download' }))
    save()

    await waitFor(() => expect(seen.body).toBeTruthy())
    expect(seen.body!.formatConfig).toEqual({ write_policy: 'deny' })
  })

  it('sets inline on an existing proxy', async () => {
    const user = userEvent.setup()
    const seen = capture('put', '/service/rest/v1/repositories/:format/:type/:name')
    renderWithProviders(<RepositoriesPage />)
    await openSettingsFor('raw-proxy')
    await user.click(screen.getByText('Download'))
    await user.click(await screen.findByRole('option', { name: 'Show in browser' }))
    save()

    await waitFor(() => expect(seen.body).toBeTruthy())
    expect(seen.body!.formatConfig).toEqual({ content_disposition: 'inline' })
  })
})
