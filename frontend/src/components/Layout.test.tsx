import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from '@/test/msw/http'
import { Routes, Route } from 'react-router-dom'
import Layout from './Layout'
import { renderWithProviders, seedAuthAsAdmin, seedAuthAsGuest } from '@/test/renderUtils'
import { useAuthStore } from '@/store/authStore'
import { fixtures } from '@/test/fixtures'
import { server } from '@/test/msw/server'
import { useThemeStore } from '@/theme/theme'

function renderLayout() {
  return renderWithProviders(
    <Routes>
      <Route element={<Layout />}>
        <Route index element={<div>child content</div>} />
      </Route>
    </Routes>,
    { routerProps: { initialEntries: ['/'] } }
  )
}

describe('Layout', () => {
  beforeEach(() => {
    server.use(http.get('/api/v1/tokens', () => HttpResponse.json([])))
    seedAuthAsAdmin()
  })

  it('renders child content and the primary nav', () => {
    renderLayout()
    expect(screen.getByText('child content')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Repositories/ })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Browse/ })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Search/ })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Documentation/ })).toBeInTheDocument()
  })

  it('shows the admin-only System nav for admins', () => {
    renderLayout()
    expect(screen.getByRole('link', { name: /Security/ })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /System Admin/ })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Audit Log/ })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Cleanup Policies/ })).toBeInTheDocument()
  })

  it('hides the System nav for non-admin users', () => {
    useAuthStore.setState({
      token: 'tok',
      user: fixtures.user({ roles: ['viewer'] }) as never,
    })
    renderLayout()
    expect(screen.queryByRole('link', { name: /System Admin/ })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: /Audit Log/ })).not.toBeInTheDocument()
  })

  it('shows the username and the system version', async () => {
    renderLayout()
    expect(screen.getByText('Admin')).toBeInTheDocument()
    await waitFor(() => expect(screen.getByText(/Nexspence v1\.9\.0/)).toBeInTheDocument())
  })

  it('does not add a second v when the build injects the tag-shaped version', async () => {
    // The release image injects "v2.13.4"; the footer must not prefix another.
    server.use(
      http.get('/api/v1/version', () => HttpResponse.json({ version: 'v2.13.4', product: 'Nexspence' }))
    )
    renderLayout()
    await waitFor(() => expect(screen.getByText('Nexspence v2.13.4')).toBeInTheDocument())
    expect(screen.queryByText(/vv2\.13\.4/)).not.toBeInTheDocument()
  })

  it('adds a v when the build injects a bare version', async () => {
    server.use(
      http.get('/api/v1/version', () => HttpResponse.json({ version: '2.13.4', product: 'Nexspence' }))
    )
    renderLayout()
    await waitFor(() => expect(screen.getByText('Nexspence v2.13.4')).toBeInTheDocument())
  })

  it('shows the dev version as it is', async () => {
    server.use(
      http.get('/api/v1/version', () => HttpResponse.json({ version: 'dev', product: 'Nexspence' }))
    )
    renderLayout()
    await waitFor(() => expect(screen.getByText('Nexspence dev')).toBeInTheDocument())
  })

  it('falls back to an ellipsis when the version cannot be read', async () => {
    const versionReq = vi.fn(() => new HttpResponse(null, { status: 500 }))
    server.use(http.get('/api/v1/version', versionReq))
    renderLayout()
    // The request has been made and failed, so the footer keeps the
    // placeholder instead of showing a version.
    await waitFor(() => expect(versionReq).toHaveBeenCalled())
    expect(screen.getByText('Nexspence …')).toBeInTheDocument()
    expect(screen.queryByText(/Nexspence v/)).not.toBeInTheDocument()
  })

  it('shows the version to a non-admin user', async () => {
    useAuthStore.setState({
      token: 'tok',
      user: fixtures.user({ roles: ['viewer'] }) as never,
    })
    renderLayout()
    await waitFor(() => expect(screen.getByText(/Nexspence v1\.9\.0/)).toBeInTheDocument())
  })

  it('shows the version to a signed-out visitor', async () => {
    seedAuthAsGuest()
    renderLayout()
    await waitFor(() => expect(screen.getByText(/Nexspence v1\.9\.0/)).toBeInTheDocument())
  })

  it('toggles sidebar collapse and persists to localStorage', async () => {
    renderLayout()
    const collapseBtn = screen.getByTitle('Collapse sidebar')
    await userEvent.click(collapseBtn)
    expect(localStorage.getItem('sidebar-collapsed')).toBe('true')
    expect(screen.getByTitle('Expand sidebar')).toBeInTheDocument()
  })

  describe('on a narrow viewport', () => {
    let notify: (e: { matches: boolean }) => void

    beforeEach(() => {
      vi.stubGlobal('matchMedia', (media: string) => ({
        media,
        matches: true,
        addEventListener: (_: string, fn: typeof notify) => { notify = fn },
        removeEventListener: () => {},
      }))
    })
    afterEach(() => vi.unstubAllGlobals())

    it('starts collapsed even if the wide layout was left expanded', () => {
      localStorage.setItem('sidebar-collapsed', 'false')
      renderLayout()
      expect(screen.getByTitle('Expand sidebar')).toBeInTheDocument()
    })

    it('expands on request without changing the stored preference', async () => {
      renderLayout()
      await userEvent.click(screen.getByTitle('Expand sidebar'))
      expect(screen.getByTitle('Collapse sidebar')).toBeInTheDocument()
      expect(localStorage.getItem('sidebar-collapsed')).toBeNull()
    })

    it('restores the stored state when the viewport widens', () => {
      localStorage.setItem('sidebar-collapsed', 'false')
      renderLayout()
      act(() => notify({ matches: false }))
      expect(screen.getByTitle('Collapse sidebar')).toBeInTheDocument()
    })
  })

  it('switches the color theme from the sidebar and remembers it', async () => {
    useThemeStore.getState().setTheme('dark')
    renderLayout()
    await userEvent.click(screen.getByRole('button', { name: 'Switch to light theme' }))
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(localStorage.getItem('nexspence-theme')).toBe('light')
    expect(screen.getByRole('button', { name: 'Switch to dark theme' })).toBeInTheDocument()
    useThemeStore.getState().setTheme('dark')
  })

  it('opens the Profile modal and can dismiss it', async () => {
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    expect(await screen.findByText(/Profile — admin/)).toBeInTheDocument()
    expect(screen.getByText('Create API Token')).toBeInTheDocument()
    expect(await screen.findByText('No tokens yet')).toBeInTheDocument()
    // Close via the X button in the modal header.
    const dialog = screen.getByText(/Profile — admin/).closest('.holo-modal') as HTMLElement
    const closeBtn = within(dialog).getAllByRole('button')[0]
    await userEvent.click(closeBtn)
    await waitFor(() => expect(screen.queryByText(/Profile — admin/)).not.toBeInTheDocument())
  })

  it('logs out when clicking Sign Out (local auth)', async () => {
    // Replace the real logout (which navigates via window.location) with a stub
    // so it does not corrupt window.location.href for later tests.
    const logoutStub = vi.fn()
    const realLogout = useAuthStore.getState().logout
    useAuthStore.setState({ logout: logoutStub })
    renderLayout()
    await userEvent.click(screen.getByTitle('Sign Out'))
    expect(logoutStub).toHaveBeenCalled()
    useAuthStore.setState({ logout: realLogout })
  })

  it('uses the OIDC logout flow for OIDC sessions', async () => {
    // Build a JWT whose payload has auth_method=oidc so isOIDC() returns true.
    const payload = btoa(JSON.stringify({ sub: 'user-1', auth_method: 'oidc' }))
    const oidcToken = `eyJhbGciOiJIUzI1NiJ9.${payload}.sig`
    const logoutStub = vi.fn()
    const realLogout = useAuthStore.getState().logout
    useAuthStore.setState({
      token: oidcToken,
      user: fixtures.user() as never,
      logout: logoutStub,
    })
    server.use(
      http.get('/api/v1/auth/oidc/logout', () =>
        HttpResponse.json({ logout_url: 'https://idp.example.com/logout' })
      )
    )
    renderLayout()
    await userEvent.click(screen.getByTitle('Sign Out'))
    await waitFor(() => expect(logoutStub).toHaveBeenCalled())
    useAuthStore.setState({ logout: realLogout })
  })

  it('does not render the command bar when there is no user', () => {
    seedAuthAsGuest()
    renderLayout()
    expect(screen.queryByTitle('Sign Out')).not.toBeInTheDocument()
    expect(screen.queryByTitle('Profile')).not.toBeInTheDocument()
  })
})

describe('Layout ProfileModal token management', () => {
  beforeEach(() => seedAuthAsAdmin())

  it('lists existing tokens', async () => {
    server.use(
      http.get('/api/v1/tokens', () =>
        HttpResponse.json([
          { id: 't1', name: 'ci-deploy', createdAt: '2026-01-01T00:00:00Z', lastUsedAt: '2026-02-01T00:00:00Z', expiresAt: '2027-01-01T00:00:00Z' },
        ])
      )
    )
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    expect(await screen.findByText('ci-deploy')).toBeInTheDocument()
    expect(screen.getByText(/Created/)).toBeInTheDocument()
  })

  it('validates expiry over the maximum', async () => {
    server.use(http.get('/api/v1/tokens', () => HttpResponse.json([])))
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    await screen.findByText('Create API Token')
    await userEvent.type(screen.getByLabelText('Token name'), 'mytoken')
    await userEvent.type(screen.getByLabelText('Expiry (days, optional)'), '9999')
    expect(await screen.findByText(/Expiry exceeds the maximum of 365 days/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Create token/ })).toBeDisabled()
  })

  it('creates a token and shows it once with a copy control', async () => {
    server.use(
      http.get('/api/v1/tokens', () => HttpResponse.json([])),
      http.post('/api/v1/tokens', () =>
        HttpResponse.json({ id: 'new1', name: 'fresh', token: 'nxs_secretvalue' }, { status: 201 })
      )
    )
    Object.assign(navigator, { clipboard: { writeText: vi.fn().mockResolvedValue(undefined) } })
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    await screen.findByText('Create API Token')
    await userEvent.type(screen.getByLabelText('Token name'), 'fresh')
    await userEvent.click(screen.getByRole('button', { name: /Create token/ }))
    expect(await screen.findByText('nxs_secretvalue')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: /Copy/ }))
    await waitFor(() => expect(navigator.clipboard.writeText).toHaveBeenCalledWith('nxs_secretvalue'))
    // Dismiss the new-token card.
    await userEvent.click(screen.getByRole('button', { name: 'Dismiss' }))
    await waitFor(() => expect(screen.queryByText('nxs_secretvalue')).not.toBeInTheDocument())
  })

  it('deletes a token', async () => {
    const delHandler = vi.fn(() => new HttpResponse(null, { status: 204 }))
    server.use(
      http.get('/api/v1/tokens', () =>
        HttpResponse.json([{ id: 't9', name: 'old-token', createdAt: '2026-01-01T00:00:00Z' }])
      ),
      http.delete('/api/v1/tokens/:id', delHandler)
    )
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    await screen.findByText('old-token')
    await userEvent.click(screen.getByRole('button', { name: 'Delete token' }))
    await waitFor(() => expect(delHandler).toHaveBeenCalled())
  })
})

describe('Layout ProfileModal change password', () => {
  // logout() navigates via window.location, which jsdom cannot unload — swap
  // in a stub that performs the same state/localStorage clear so the test can
  // assert the sign-out without corrupting location for later tests.
  function stubLogout() {
    const real = useAuthStore.getState().logout
    const stub = vi.fn(() => {
      localStorage.removeItem('nexspence_token')
      useAuthStore.setState({ token: null, user: null })
    })
    useAuthStore.setState({ logout: stub })
    return { stub, restore: () => useAuthStore.setState({ logout: real }) }
  }

  beforeEach(() => {
    server.use(http.get('/api/v1/tokens', () => HttpResponse.json([])))
  })

  async function openProfile() {
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    await screen.findByText(/Profile — admin/)
    // The password form lives in its own category; SSO accounts have none.
    const tab = screen.queryByRole('tab', { name: 'Password' })
    if (tab) await userEvent.click(tab)
  }

  it('renders change password fields for a local user', async () => {
    useAuthStore.setState({
      token: 'tok',
      user: fixtures.user({ source: 'local' }) as never,
    })
    await openProfile()
    expect(screen.getByLabelText('Current password')).toBeInTheDocument()
    expect(screen.getByLabelText('New password')).toBeInTheDocument()
    expect(screen.getByLabelText('Confirm new password')).toBeInTheDocument()
  })

  it('hides change password for an oidc user', async () => {
    useAuthStore.setState({
      token: 'tok',
      user: fixtures.user({ source: 'oidc' }) as never,
    })
    await openProfile()
    expect(screen.queryByRole('tab', { name: 'Password' })).not.toBeInTheDocument()
    expect(screen.getByText('Create API Token')).toBeInTheDocument()
    expect(screen.queryByText('Change Password')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('Current password')).not.toBeInTheDocument()
  })

  it('rejects mismatched confirmation without calling the API', async () => {
    seedAuthAsAdmin() // fixtures.user() carries source: 'local'
    const putHandler = vi.fn()
    server.use(http.put('/api/v1/me/change-password', putHandler))
    await openProfile()
    await userEvent.type(screen.getByLabelText('Current password'), 'old-pass')
    await userEvent.type(screen.getByLabelText('New password'), 'new-pass-long')
    await userEvent.type(screen.getByLabelText('Confirm new password'), 'different')
    await userEvent.click(screen.getByRole('button', { name: /Change password/ }))
    expect(await screen.findByText('The two passwords do not match')).toBeInTheDocument()
    expect(putHandler).not.toHaveBeenCalled()
  })

  it('changes password and signs the user out', async () => {
    seedAuthAsAdmin()
    server.use(
      http.put('/api/v1/me/change-password', () => new HttpResponse(null, { status: 204 }))
    )
    const { stub, restore } = stubLogout()
    try {
      await openProfile()
      await userEvent.type(screen.getByLabelText('Current password'), 'old-pass')
      await userEvent.type(screen.getByLabelText('New password'), 'new-pass-long')
      await userEvent.type(screen.getByLabelText('Confirm new password'), 'new-pass-long')
      await userEvent.click(screen.getByRole('button', { name: /Change password/ }))
      expect(await screen.findByText(/Password changed — please sign in again/)).toBeInTheDocument()
      // The backend bumps tokens_valid_after, so this JWT is dead — the UI
      // must sign out (after its grace period) rather than limp along.
      await waitFor(() => expect(stub).toHaveBeenCalled(), { timeout: 3000 })
      expect(localStorage.getItem('nexspence_token')).toBeNull()
    } finally {
      restore()
    }
  })

  it('surfaces the server error message', async () => {
    // A refusal the form cannot anticipate — the current password is wrong —
    // must arrive from the server and be shown verbatim.
    seedAuthAsAdmin()
    server.use(
      http.put('/api/v1/me/change-password', () =>
        HttpResponse.json({ error: 'invalid password' }, { status: 400 })
      )
    )
    await openProfile()
    await userEvent.type(screen.getByLabelText('Current password'), 'wrong-pass')
    await userEvent.type(screen.getByLabelText('New password'), 'new-pass-long')
    await userEvent.type(screen.getByLabelText('Confirm new password'), 'new-pass-long')
    await userEvent.click(screen.getByRole('button', { name: /Change password/ }))
    expect(await screen.findByRole('alert')).toHaveTextContent('invalid password')
  })

  it('refuses a password below the configured minimum without calling the API', async () => {
    // The form mirrors auth.password_min_length from /api/v1/auth/config (8 in
    // the fixture); the server still enforces it, this only saves the round trip.
    seedAuthAsAdmin()
    const putHandler = vi.fn()
    server.use(http.put('/api/v1/me/change-password', putHandler))
    await openProfile()
    expect(screen.getByText('At least 8 characters')).toBeInTheDocument()
    await userEvent.type(screen.getByLabelText('Current password'), 'old-pass')
    await userEvent.type(screen.getByLabelText('New password'), 'x')
    await userEvent.type(screen.getByLabelText('Confirm new password'), 'x')
    await userEvent.click(screen.getByRole('button', { name: /Change password/ }))
    expect(await screen.findByRole('alert')).toHaveTextContent('at least 8 characters')
    expect(putHandler).not.toHaveBeenCalled()
  })
})

describe('Layout ProfileModal categories', () => {
  beforeEach(() => {
    server.use(http.get('/api/v1/tokens', () => HttpResponse.json([])))
  })

  async function open(source: string) {
    useAuthStore.setState({
      token: 'tok',
      user: fixtures.user({ source, email: 'admin@example.com', roles: ['nx-admin'] }) as never,
    })
    renderLayout()
    await userEvent.click(screen.getByTitle('API Tokens & Profile'))
    await screen.findByText(/Profile — admin/)
  }

  it('groups the profile into categories, API tokens first', async () => {
    await open('local')
    const tabs = screen.getAllByRole('tab').map(t => t.textContent)
    expect(tabs).toEqual(['API Tokens', 'Password', 'Account'])
    expect(screen.getByRole('tab', { name: 'API Tokens' })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByText('Create API Token')).toBeInTheDocument()
    expect(screen.queryByLabelText('Current password')).not.toBeInTheDocument()
  })

  it('keeps the same panel size whichever category is open', async () => {
    await open('local')
    const panel = screen.getByRole('tabpanel')
    const height = panel.style.height
    expect(height).not.toBe('')
    for (const name of ['Password', 'Account', 'API Tokens']) {
      await userEvent.click(screen.getByRole('tab', { name }))
      expect(screen.getByRole('tabpanel').style.height).toBe(height)
    }
  })

  it('shows the account details', async () => {
    await open('oidc')
    expect(screen.queryByRole('tab', { name: 'Password' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('tab', { name: 'Account' }))
    const panel = screen.getByRole('tabpanel')
    expect(panel).toHaveTextContent('admin@example.com')
    expect(panel).toHaveTextContent('oidc')
    expect(panel).toHaveTextContent('nx-admin')
  })
})
