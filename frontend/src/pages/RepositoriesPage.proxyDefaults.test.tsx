import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { screen, cleanup, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient } from '@tanstack/react-query'
import { http, HttpResponse } from '@/test/msw/http'
import RepositoriesPage from './RepositoriesPage'
import {
  renderWithProviders,
  seedAuthAsAdmin,
  seedAuthAsGuest,
} from '@/test/renderUtils'
import { server } from '@/test/msw/server'
import { fixtures } from '@/test/fixtures'

const HIDDEN_COLUMNS_KEY = 'nexspence-repos-hidden-columns'

/** ISO timestamp for today at the given local wall-clock time. */
function todayAt(hour: number, minute: number): string {
  const now = new Date()
  return new Date(now.getFullYear(), now.getMonth(), now.getDate(), hour, minute).toISOString()
}

/** An instance that has an explicit outbound proxy configured. */
const configuredProxy = {
  http_proxy: 'http://proxy.internal:3128',
  https_proxy: '',
  socks5_proxy: '',
  no_proxy: '',
  username: '',
  password_set: true,
  configured: true,
}

/** An instance without any outbound proxy. */
const noProxy = {
  http_proxy: '',
  https_proxy: '',
  socks5_proxy: '',
  no_proxy: '',
  username: '',
  password_set: false,
  configured: false,
}

/**
 * An instance with a bypass list but no proxy URL: the list routes nothing
 * itself, yet it is what the instance installs.
 */
const bypassOnlyProxy = {
  ...noProxy,
  no_proxy: 'internal.example.com',
}

let systemInfoCalls = 0

function seedSystemInfo(proxy: Record<string, unknown>) {
  systemInfoCalls = 0
  server.use(
    http.get('/api/v1/system/info', () => {
      systemInfoCalls++
      return HttpResponse.json({
        version: '1.9.0',
        product: 'Nexspence',
        storage: { default_type: 'local', local: { base_path: './data/blobs' } },
        proxy,
      })
    }),
  )
}

function seedRepos(list: Record<string, unknown>[]) {
  server.use(
    http.get('/service/rest/v1/repositories', () => HttpResponse.json(list)),
    http.get('/service/rest/v1/blobstores', () => HttpResponse.json([])),
    http.get('/service/rest/v1/cleanup-policies', () => HttpResponse.json([])),
    http.get('/service/rest/v1/routing-rules', () => HttpResponse.json([])),
    http.get('/api/v1/repositories/:name/quota', () =>
      HttpResponse.json({ usedBytes: 0, quotaBytes: null, percentUsed: 0 })),
  )
}

describe('RepositoriesPage — proxy defaults and the Edited column', () => {
  beforeEach(() => {
    seedAuthAsAdmin()
    seedSystemInfo(configuredProxy)
  })
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  /* ── R3: the Edited column ── */
  it('shows the time of day for a repository edited today', async () => {
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'today-repo', type: 'proxy',
        updatedAt: todayAt(14, 32),
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('today-repo')
    expect(await screen.findByTestId('repo-edited')).toHaveTextContent('14:32')
  })

  it('shows the date for a repository edited earlier', async () => {
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'old-repo', type: 'proxy',
        updatedAt: new Date(2020, 0, 15, 10, 0).toISOString(),
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('old-repo')
    expect(await screen.findByTestId('repo-edited')).toHaveTextContent('2020-01-15')
  })

  it('shows a dash when the repository carries no edit timestamp', async () => {
    seedRepos([fixtures.repository({ id: 'r1', name: 'no-date-repo', type: 'proxy' })])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('no-date-repo')
    expect(await screen.findByTestId('repo-edited')).toHaveTextContent('—')
  })

  /* ── R2.2: the proxy source label ── */
  it('marks a repository with its own proxy settings as custom', async () => {
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'custom-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/', http_proxy: 'http://own.proxy:3128' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('custom-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveTextContent('custom')
  })

  it('marks a repository without overrides as using the server default', async () => {
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'default-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('default-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveTextContent('default')
  })

  it('marks a repository as environment when the instance has neither a proxy URL nor a bypass list', async () => {
    seedSystemInfo(noProxy)
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'env-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('env-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveTextContent('environment')
  })

  it('marks a repository as direct when the instance has a bypass list but no proxy URL', async () => {
    // The bypass list routes nothing, but it is what the instance installs:
    // it switches the environment fallback off, so the traffic goes out
    // directly and the environment is never asked.
    seedSystemInfo(bypassOnlyProxy)
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'direct-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('direct-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveTextContent('direct')
  })

  it('names the condition in the tooltip of the custom label', async () => {
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'custom-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/', http_proxy: 'http://own.proxy:3128' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('custom-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveAttribute(
      'title', 'This repository has its own proxy settings')
  })

  it('names the condition in the tooltip of the default label', async () => {
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'default-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('default-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveAttribute(
      'title', 'Uses the instance-wide proxy default')
  })

  it('names the condition in the tooltip of the direct label', async () => {
    seedSystemInfo(bypassOnlyProxy)
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'direct-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('direct-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveAttribute(
      'title',
      'No instance-wide proxy URL is configured, but a no_proxy bypass list is — the bypass ' +
      'list switches the environment fallback off, so the traffic goes out directly')
  })

  it('names the condition in the tooltip of the environment label', async () => {
    // The label says which source decides, not how the connection comes out:
    // with neither a proxy URL nor a bypass list on the instance the
    // environment decides, and the traffic may still go through a proxy there.
    seedSystemInfo(noProxy)
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'env-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('env-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveAttribute(
      'title',
      'No instance-wide proxy URL and no no_proxy bypass list are configured — the environment ' +
      'variables decide')
  })

  it('does not count a blank proxy override as a custom setting', async () => {
    // The server trims the overlay values, so a field of blanks inherits the
    // instance default there — the label must say the same.
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'blank-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/', http_proxy: '   ' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('blank-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveTextContent('default')
  })

  it('shows no proxy source for a hosted repository', async () => {
    seedRepos([fixtures.repository({ id: 'r1', name: 'hosted-repo', type: 'hosted' })])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('hosted-repo')
    await screen.findByTestId('repo-proxy-source')
    expect(screen.getByTestId('repo-proxy-source').textContent).toBe('')
  })

  /* ── R4: the column chooser ── */
  it('hides an optional column and remembers the choice across a reload', async () => {
    const user = userEvent.setup()
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'col-repo', type: 'proxy',
        updatedAt: todayAt(9, 5),
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('col-repo')
    expect(await screen.findByTestId('repo-edited')).toHaveTextContent('09:05')

    await user.click(screen.getByRole('button', { name: 'Columns' }))
    await user.click(screen.getByRole('checkbox', { name: 'Edited' }))
    expect(screen.queryByTestId('repo-edited')).not.toBeInTheDocument()
    expect(screen.getByTestId('repo-proxy-source')).toBeInTheDocument()
    expect(JSON.parse(localStorage.getItem(HIDDEN_COLUMNS_KEY) ?? '[]')).toContain('edited')

    // The choice outlives the page — the next visit reads it back.
    cleanup()
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('col-repo')
    expect(screen.queryByTestId('repo-edited')).not.toBeInTheDocument()
    expect(screen.getByTestId('repo-proxy-source')).toBeInTheDocument()
  })

  it('shows a hidden column again when it is switched back on', async () => {
    const user = userEvent.setup()
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'col-repo', type: 'proxy',
        updatedAt: todayAt(9, 5),
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('col-repo')
    await screen.findByTestId('repo-edited')

    await user.click(screen.getByRole('button', { name: 'Columns' }))
    await user.click(screen.getByRole('checkbox', { name: 'Edited' }))
    expect(screen.queryByTestId('repo-edited')).not.toBeInTheDocument()

    await user.click(screen.getByRole('checkbox', { name: 'Edited' }))
    expect(await screen.findByTestId('repo-edited')).toHaveTextContent('09:05')
  })

  it('keeps the page usable when the browser refuses to store the choice', async () => {
    const user = userEvent.setup()
    const setItem = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('storage is blocked')
    })
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'col-repo', type: 'proxy',
        updatedAt: todayAt(9, 5),
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('col-repo')

    await user.click(screen.getByRole('button', { name: 'Columns' }))
    await user.click(screen.getByRole('checkbox', { name: 'Edited' }))
    // The column is switched off even though the choice could not be stored.
    expect(screen.queryByTestId('repo-edited')).not.toBeInTheDocument()
    setItem.mockRestore()
  })

  /* ── R2.1: the server default in the repository form ── */
  it('shows the effective server default in the outbound proxy form', async () => {
    const user = userEvent.setup()
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'proxy-repo', type: 'proxy', format: 'npm',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('proxy-repo')
    await user.click(screen.getByTitle('Settings'))

    const def = await screen.findByTestId('server-proxy-default')
    expect(def).toHaveTextContent('Server default: http://proxy.internal:3128')
    // The hint must point at the server configuration, not at the environment
    // fallback it used to name.
    expect(screen.getByText(/proxy\.http_proxy/)).toBeInTheDocument()
    expect(screen.queryByText(/Leave blank to use the\s+server default \(HTTP_PROXY/)).not.toBeInTheDocument()
  })

  it('reports that no proxy URL is configured when the instance has no proxy', async () => {
    const user = userEvent.setup()
    seedSystemInfo(noProxy)
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'proxy-repo', type: 'proxy', format: 'npm',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('proxy-repo')
    await user.click(screen.getByTitle('Settings'))

    // Without a proxy URL the repositories use the client that honors
    // HTTP_PROXY/HTTPS_PROXY/NO_PROXY — a direct connection is not implied.
    expect(await screen.findByTestId('server-proxy-default'))
      .toHaveTextContent('Server default: none (no proxy URL configured)')
  })

  it('shows the bypass list on its own line, as it is no proxy of its own', async () => {
    const user = userEvent.setup()
    seedSystemInfo({ ...noProxy, no_proxy: 'internal.example.com' })
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'proxy-repo', type: 'proxy', format: 'npm',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('proxy-repo')
    await user.click(screen.getByTitle('Settings'))

    expect(await screen.findByTestId('server-proxy-default'))
      .toHaveTextContent('Server default: none (no proxy URL configured)')
    expect(screen.getByTestId('server-proxy-no-proxy'))
      .toHaveTextContent('no_proxy: internal.example.com')
  })

  it('leaves the per-repository proxy fields empty so they inherit the default', async () => {
    const user = userEvent.setup()
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'proxy-repo', type: 'proxy', format: 'npm',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('proxy-repo')
    await user.click(screen.getByTitle('Settings'))

    await screen.findByTestId('server-proxy-default')
    expect(screen.getByPlaceholderText('http://proxy.internal:3128')).toHaveValue('')
    expect(screen.getByPlaceholderText('http://secure-proxy.internal:3128')).toHaveValue('')
    expect(screen.getByPlaceholderText('socks5://proxy.internal:1080')).toHaveValue('')
  })

  it('never asks for the instance proxy when the viewer is not an admin', async () => {
    seedAuthAsGuest()
    seedRepos([fixtures.repository({ id: 'r1', name: 'proxy-repo', type: 'proxy' })])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('proxy-repo')
    await new Promise(r => setTimeout(r, 50))
    expect(systemInfoCalls).toBe(0)
    expect(screen.queryByTestId('server-proxy-default')).not.toBeInTheDocument()
  })

  it('keeps the instance proxy from a guest in the same browser session', async () => {
    // One session shares one query cache, so the guest would read the entry
    // the admin's session left in it — the request is admin-only, and so
    // must the reading of its answer be.
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    })
    seedRepos([
      fixtures.repository({
        id: 'r1', name: 'proxy-repo', type: 'proxy',
        proxyConfig: { remote_url: 'https://registry.npmjs.org/' },
      }),
    ])
    renderWithProviders(<RepositoriesPage />, { queryClient })
    await screen.findByText('proxy-repo')
    expect(await screen.findByTestId('repo-proxy-source')).toHaveTextContent('default')

    seedAuthAsGuest()
    await waitFor(() =>
      expect(screen.getByTestId('repo-proxy-source').textContent).toBe(''))
    expect(screen.queryByTestId('server-proxy-default')).not.toBeInTheDocument()
    expect(screen.queryByText(/proxy\.internal:3128/)).not.toBeInTheDocument()
  })

  it('keeps the header, the row and the grid template in step', async () => {
    // The optional columns come and go, and the header and the row share one
    // grid template: a cell more in one of them pushes the last one into an
    // implicit row.
    const combinations = [
      { hidden: [], tracks: 8 },
      { hidden: ['edited'], tracks: 7 },
      { hidden: ['proxySource'], tracks: 7 },
      { hidden: ['edited', 'proxySource'], tracks: 6 },
    ]
    seedRepos([fixtures.repository({ id: 'r1', name: 'grid-repo', type: 'proxy' })])
    for (const { hidden, tracks } of combinations) {
      localStorage.setItem(HIDDEN_COLUMNS_KEY, JSON.stringify(hidden))
      const view = renderWithProviders(<RepositoriesPage />)
      await view.findByText('grid-repo')
      const head = view.getByTestId('repo-list-head')
      const row = view.getByTestId('repo-row')
      const cols = head.parentElement!.style.getPropertyValue('--cols')
      expect(cols.trim().split(/\s+/)).toHaveLength(tracks)
      expect(head.children).toHaveLength(tracks)
      expect(row.children).toHaveLength(tracks)
      view.unmount()
    }
  })

  it('keeps the page usable when the instance proxy cannot be fetched', async () => {
    server.use(
      http.get('/api/v1/system/info', () =>
        HttpResponse.json({ error: 'boom' }, { status: 500 })),
    )
    seedRepos([fixtures.repository({ id: 'r1', name: 'proxy-repo', type: 'proxy' })])
    renderWithProviders(<RepositoriesPage />)
    await screen.findByText('proxy-repo')
    expect(screen.getByText('proxy-repo')).toBeInTheDocument()
  })
})
