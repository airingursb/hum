import { useState, type FormEvent } from 'react';
import { Link, useLocation, useNavigate } from 'react-router';
import { ErrorBox } from '../components/ui';
import { request } from '../lib/api';
import { extractKey } from '../lib/auth';
import { absoluteTime } from '../lib/format';
import { useSession } from '../lib/session';
import type { Key } from '../lib/types';
import { principalName } from '../lib/version';

export function SignInPage() {
  const { me, signIn, signOut, endedBy } = useSession();
  const navigate = useNavigate();
  const loc = useLocation();
  const from = (loc.state as { from?: string } | null)?.from ?? '/';
  const [text, setText] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setError(null);
    const key = extractKey(text);
    if (!key) {
      setError(new Error('That does not look like a hum key. Keys start with hum_ followed by 43 characters.'));
      return;
    }
    setBusy(true);
    try {
      const res = await request<Key>('/whoami', { key });
      setText('');
      signIn(key, res.data);
      navigate(from, { replace: true });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="signin-wrap">
      <div className="signin">
        <div className="brand mono signin-brand">hum</div>
        {me ? (
          <section className="card">
            <h1 className="h1">Signed in</h1>
            <KeySummary k={me} />
            <div className="row gap">
              <Link className="btn btn-primary" to="/">
                Go to activity
              </Link>
              <button type="button" className="btn" onClick={signOut}>
                Sign out
              </button>
            </div>
          </section>
        ) : (
          <form className="card signin-form" onSubmit={submit}>
            <h1 className="h1">Sign in with a key</h1>
            <p className="muted">
              Paste a person key (<span className="mono">hum_…</span>). It stays in this tab only (session storage) and is sent to this humd as a
              bearer token. Closing the tab or signing out forgets it.
            </p>
            {endedBy && (
              <div className="alert alert-warn" role="status">
                Your previous session ended: <code className="code-chip">{endedBy.code}</code> {endedBy.message}
              </div>
            )}
            <div className="alert alert-warn">
              <strong>Do not paste an admin key in a shared browser.</strong> Anyone at this screen can act with the key until the tab is closed.
              Ask for a person key that covers only the paths you need: <span className="mono">hum key create --kind person</span>.
            </div>
            <label htmlFor="key" className="label">
              Access key
            </label>
            <input
              id="key"
              type="password"
              className="input mono"
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              placeholder="hum_…"
              value={text}
              onChange={(e) => setText(e.target.value)}
              required
            />
            <ErrorBox error={error} title="Could not sign in" />
            <div className="row gap">
              <button type="submit" className="btn btn-primary" disabled={busy || !text.trim()}>
                {busy ? 'Checking…' : 'Sign in'}
              </button>
              <span className="muted small">
                Checked with <span className="mono">GET /api/v1/whoami</span>.
              </span>
            </div>
          </form>
        )}
      </div>
    </div>
  );
}

export function KeySummary({ k }: { k: Key }) {
  return (
    <dl className="kv">
      <dt>Principal</dt>
      <dd>
        <strong>{principalName(k.principal)}</strong> <span className="mono muted">{k.principal}</span>
      </dd>
      <dt>Key</dt>
      <dd>
        {k.name ? <strong>{k.name}</strong> : null} <span className="mono muted">{k.key_id}</span> <span className="chip chip-gray">{k.kind}</span>
      </dd>
      <dt>Paths</dt>
      <dd className="mono">{k.paths.join(', ')}</dd>
      <dt>Operations</dt>
      <dd className="row gap-s wrap">
        {k.ops.map((op) => (
          <span key={op} className={`chip ${op === 'admin' ? 'chip-red' : 'chip-gray'}`}>
            {op}
          </span>
        ))}
      </dd>
      {k.agent_session && (
        <>
          <dt>Agent</dt>
          <dd className="mono">
            {k.agent_session}
            {k.agent_model ? ` · ${k.agent_model}` : ''}
          </dd>
        </>
      )}
      <dt>Expires</dt>
      <dd>{k.expires_at ? absoluteTime(k.expires_at) : 'never'}</dd>
    </dl>
  );
}
