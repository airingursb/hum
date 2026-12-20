import { NavLink, Outlet, useNavigate } from 'react-router';
import { useSession } from '../lib/session';
import { principalName } from '../lib/version';
import { ErrorBox } from './ui';

export function Shell() {
  const { me, signOut, repos, repo, setRepo, reposError } = useSession();
  const navigate = useNavigate();
  const isAdmin = !!me?.ops.includes('admin');

  return (
    <div className="app">
      <a className="skip-link" href="#main">
        Skip to content
      </a>
      <header className="topbar">
        <nav aria-label="Main" className="topbar-inner">
          <NavLink to="/" className="brand mono" end>
            hum
          </NavLink>
          <div className="nav-links">
            <NavLink to="/" end className={({ isActive }) => `nav-link${isActive ? ' active' : ''}`}>
              Activity
            </NavLink>
            <NavLink to={repo ? `/tree/${encodeURIComponent(repo.name)}/` : '/tree'} className={({ isActive }) => `nav-link${isActive ? ' active' : ''}`}>
              Tree
            </NavLink>
            <NavLink to="/drafts" className={({ isActive }) => `nav-link${isActive ? ' active' : ''}`}>
              Drafts
            </NavLink>
          </div>
          <span className="spacer" />
          {repos.length > 0 && (
            <label className="repo-picker">
              <span className="muted small">Repo</span>
              <select
                value={repo?.name ?? ''}
                onChange={(e) => {
                  setRepo(e.target.value);
                  if (location.pathname.startsWith('/tree')) navigate(`/tree/${encodeURIComponent(e.target.value)}/`);
                }}
              >
                {repos.map((r) => (
                  <option key={r.name} value={r.name}>
                    {r.prefix}
                  </option>
                ))}
              </select>
            </label>
          )}
          {me && (
            <div className="whoami">
              <span className="key-chip" title={`key ${me.key_id}`}>
                <span className="key-principal">{principalName(me.principal)}</span>
                <span className="mono key-name">{me.name || me.key_id.slice(0, 10) + '…'}</span>
                {isAdmin && <span className="chip chip-red chip-tiny">admin</span>}
              </span>
              <button
                type="button"
                className="btn btn-ghost btn-small"
                onClick={() => {
                  signOut();
                  navigate('/signin');
                }}
              >
                Sign out
              </button>
            </div>
          )}
        </nav>
      </header>
      {isAdmin && (
        <div className="banner banner-warn" role="note">
          You are signed in with an admin key. Use a person key for everyday reading and reviewing, and never leave an admin key in a shared browser.
        </div>
      )}
      <main id="main" className="page">
        {reposError ? <ErrorBox error={reposError} title="Could not list repos" /> : null}
        <Outlet />
      </main>
    </div>
  );
}
