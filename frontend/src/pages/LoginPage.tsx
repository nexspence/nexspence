import { useState, useEffect, FormEvent } from 'react'
import { useNavigate } from 'react-router-dom'
import { KeyRound } from 'lucide-react'
import { useAuthStore } from '@/store/authStore'
import { nexusApi, type AuthConfig } from '@/api/client'
import { HoloApp, HoloButton, HoloInput } from '@/components/holo'
import { ThemeToggle } from '@/components/ThemeToggle'
import styles from './LoginPage.module.css'
import logo from '@/assets/logo.png'

// A throttled account is refused even with the right password, so saying
// "invalid password" there sends people off to reset one that works.
function loginErrorMessage(e: unknown): string {
  const response = (e as { response?: { status?: number; headers?: Record<string, string> } }).response
  if (response?.status !== 429) return 'Invalid username or password'
  const seconds = Number(response.headers?.['retry-after'])
  if (!(seconds > 0)) return 'Too many sign-in attempts. Try again later.'
  const [amount, unit] = seconds < 60 ? [seconds, 'second'] : [Math.ceil(seconds / 60), 'minute']
  return `Too many sign-in attempts. Try again in ${amount} ${unit}${amount === 1 ? '' : 's'}.`
}

export default function LoginPage() {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  const [authConfig, setAuthConfig] = useState<AuthConfig | null>(null)
  const [oidcError, setOidcError] = useState<string | null>(null)
  const [samlError, setSamlError] = useState<string | null>(null)
  const { login } = useAuthStore()
  const navigate = useNavigate()

  useEffect(() => {
    // Read OIDC/SAML redirect-errors from URL.
    const params = new URLSearchParams(window.location.search)
    const err = params.get('oidc_error')
    if (err) setOidcError(err)
    const serr = params.get('saml_error')
    if (serr) setSamlError(serr)
    nexusApi.getAuthConfig().then(setAuthConfig).catch(() => setAuthConfig(null))
  }, [])

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault()
    setError('')
    setLoading(true)
    try {
      await login(username, password)
      navigate('/repositories', { replace: true })
    } catch (e) {
      setError(loginErrorMessage(e))
    } finally {
      setLoading(false)
    }
  }

  const handleOIDC = () => {
    if (!authConfig?.oidcLoginUrl) return
    const returnTo = encodeURIComponent('/repositories')
    window.location.href = `${authConfig.oidcLoginUrl}?return_to=${returnTo}`
  }

  const handleSAML = () => {
    if (!authConfig?.samlLoginUrl) return
    const returnTo = encodeURIComponent('/repositories')
    window.location.href = `${authConfig.samlLoginUrl}?return_to=${returnTo}`
  }

  return (
    <HoloApp>
    <div className={styles.container}>
      <ThemeToggle className={styles.themeToggle} size={15} />
      <div className={styles.card}>
        <div className={styles.logo}>
          <img src={logo} alt="Nexspence" className={styles.logoImg} />
        </div>

        <form onSubmit={handleSubmit} className={styles.form}>
          <div className={styles.field}>
            <label className={styles.label} htmlFor="username">Username</label>
            <HoloInput
              id="username"
              type="text"
              value={username}
              onChange={e => setUsername(e.target.value)}
              autoComplete="username"
              autoFocus
              required
            />
          </div>
          <div className={styles.field}>
            <label className={styles.label} htmlFor="password">Password</label>
            <HoloInput
              id="password"
              type="password"
              value={password}
              onChange={e => setPassword(e.target.value)}
              autoComplete="current-password"
              required
            />
          </div>

          {error && <div className={styles.error} role="alert">{error}</div>}
          {oidcError && (
            <div className={styles.error} role="alert">
              SSO login failed: {oidcError}
            </div>
          )}
          {samlError && (
            <div className={styles.error} role="alert">
              SSO login failed: {samlError}
            </div>
          )}

          <HoloButton variant="primary" type="submit" disabled={loading} style={{ width: '100%', justifyContent: 'center' }}>
            {loading ? 'Signing in…' : 'Sign in'}
          </HoloButton>

          {authConfig?.oidcEnabled && (
            <>
              <div className={styles.divider}>or</div>
              <HoloButton
                type="button"
                icon={<KeyRound size={16} />}
                onClick={handleOIDC}
                style={{ width: '100%', justifyContent: 'center' }}
              >
                Sign in with {authConfig.oidcDisplayName}
              </HoloButton>
            </>
          )}

          {authConfig?.samlEnabled && (
            <>
              <div className={styles.divider}>or</div>
              <HoloButton
                type="button"
                icon={<KeyRound size={16} />}
                onClick={handleSAML}
                style={{ width: '100%', justifyContent: 'center' }}
              >
                Sign in with {authConfig.samlDisplayName}
              </HoloButton>
            </>
          )}
        </form>
      </div>
    </div>
    </HoloApp>
  )
}
