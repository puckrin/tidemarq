import { useState, type FormEvent } from 'react'
import { useAuth } from '../store/auth'
import { Button } from '../components/Button'

interface Props {
  onLogin: () => void
}

export function LoginView({ onLogin }: Props) {
  const { login } = useAuth()
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [error, setError]       = useState('')
  const [loading, setLoading]   = useState(false)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setError('')
    setLoading(true)
    try {
      await login(username, password)
      onLogin()
    } catch {
      setError('Invalid username or password.')
    } finally {
      setLoading(false)
    }
  }

  // The login screen is intentionally theme-independent — it's shown before
  // the theme hook has anything to read — so colours use the fixed :root
  // palette (--dark-teal, --ghost-teal, …) rather than the theme-switching
  // tokens (--bg, --text, …). Keep hex values out of the markup so brand
  // tweaks only need to touch tokens.css.
  return (
    <div className="login-root">
      <div className="login-brand">
        <svg width="55" height="55" viewBox="0 0 36 36" fill="none" aria-hidden="true">
          <rect x="0" y="27" width="36" height="4" rx="2" fill="var(--ghost-teal)" opacity="0.28"/>
          <rect x="0" y="19" width="27" height="4" rx="2" fill="var(--ghost-teal)" opacity="0.50"/>
          <rect x="0" y="11" width="18" height="4" rx="2" fill="var(--ghost-teal)" opacity="0.75"/>
          <rect x="0" y="3"  width="10" height="4" rx="2" fill="var(--ghost-teal)" opacity="1"/>
        </svg>
        <div>
          <div className="login-wordmark">tidemarq</div>
          <div className="login-tagline">keep your directories in line</div>
        </div>
      </div>

      <div className="login-card">
        <div className="login-card-title">Sign in</div>

        <form onSubmit={submit}>
          <div className="fg">
            <label htmlFor="login-username" className="fl login-label">Username</label>
            <input
              id="login-username"
              className="fi"
              type="text"
              autoComplete="username"
              autoFocus
              value={username}
              onChange={e => setUsername(e.target.value)}
              required
            />
          </div>

          <div className="fg">
            <label htmlFor="login-password" className="fl login-label">Password</label>
            <input
              id="login-password"
              className="fi"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={e => setPassword(e.target.value)}
              required
            />
          </div>

          {error && <div className="login-error">{error}</div>}

          <Button
            variant="primary"
            style={{ width: '100%', justifyContent: 'center' }}
            disabled={loading}
          >
            {loading ? 'Signing in…' : 'Sign in'}
          </Button>
        </form>
      </div>
    </div>
  )
}
