import { describe, it, expect, beforeEach } from 'vitest'
import { screen } from '@testing-library/react'
import { http, HttpResponse } from '@/test/msw/http'
import { server } from '@/test/msw/server'
import { fixtures } from '@/test/fixtures'
import { renderWithProviders, seedAuthAsAdmin, seedAuthAsGuest } from '@/test/renderUtils'
import { useAuthStore } from '@/store/authStore'
import { queryClient } from './queryClient'
import RepositoriesPage from './pages/RepositoriesPage'

describe('the shared query cache', () => {
  beforeEach(() => {
    seedAuthAsAdmin()
  })

  it('keeps the cache for the first identity of the session and drops it for the next one', async () => {
    // A page refresh: the token survives in localStorage, the user does not.
    seedAuthAsGuest()
    localStorage.setItem('nexspence_token', fixtures.loginResponse().token)
    useAuthStore.setState({ token: fixtures.loginResponse().token, user: null })

    queryClient.setQueryData(['systemInfo'], { proxy: { http_proxy: 'http://proxy.internal:3128' } })

    // init() fills the user in from /api/v1/me on the first page load. That is
    // the first identity of the session, not a change of user: the cache must
    // survive it, or every query of every page is issued a second time.
    await useAuthStore.getState().init()
    expect(useAuthStore.getState().user?.id).toBe('user-1')
    expect(queryClient.getQueryData(['systemInfo'])).toBeDefined()

    // The next user of the same browser session must not read the data of the
    // previous one: the instance-wide proxy is admin-only, and the cache is
    // shared.
    useAuthStore.setState({
      token: 'other-token',
      user: fixtures.user({ id: 'user-2', roles: [] }) as ReturnType<typeof fixtures.user>,
    })
    expect(queryClient.getQueryData(['systemInfo'])).toBeUndefined()

    // Signing out is a change as well: the signed-out session must not keep
    // the data of the user before it.
    queryClient.setQueryData(['systemInfo'], { proxy: { http_proxy: 'http://proxy.internal:3128' } })
    useAuthStore.setState({ token: null, user: null })
    expect(queryClient.getQueryData(['systemInfo'])).toBeUndefined()
  })

  it('drops the data of the previous user when the identity changes', () => {
    useAuthStore.setState({
      token: fixtures.loginResponse().token,
      user: fixtures.user() as ReturnType<typeof fixtures.user>,
    })
    queryClient.setQueryData(['systemInfo'], { proxy: { http_proxy: 'http://proxy.internal:3128' } })
    expect(queryClient.getQueryData(['systemInfo'])).toBeDefined()

    // The next user of the same browser session must not read it: the
    // instance-wide proxy is admin-only, and the cache is shared.
    useAuthStore.setState({
      token: 'other-token',
      user: fixtures.user({ id: 'user-2', roles: [] }) as ReturnType<typeof fixtures.user>,
    })
    expect(queryClient.getQueryData(['systemInfo'])).toBeUndefined()
  })

  it('leaves the page working — the queries run again after the drop', async () => {
    server.use(
      http.get('/service/rest/v1/repositories', () => HttpResponse.json([
        fixtures.repository({ id: 'r1', name: 'cache-repo', type: 'proxy' }),
      ])),
      http.get('/service/rest/v1/blobstores', () => HttpResponse.json([])),
      http.get('/service/rest/v1/cleanup-policies', () => HttpResponse.json([])),
      http.get('/service/rest/v1/routing-rules', () => HttpResponse.json([])),
      http.get('/api/v1/repositories/:name/quota', () =>
        HttpResponse.json({ usedBytes: 0, quotaBytes: null, percentUsed: 0 })),
    )
    renderWithProviders(<RepositoriesPage />, { queryClient })
    await screen.findByText('cache-repo')

    useAuthStore.setState({
      token: 'other-token',
      user: fixtures.user({ id: 'user-2', roles: [] }) as ReturnType<typeof fixtures.user>,
    })

    // The list is still there: dropping the cache costs a refetch, not a page.
    await screen.findByText('cache-repo')
    expect(screen.queryByText('No repositories found')).not.toBeInTheDocument()
  })
})
