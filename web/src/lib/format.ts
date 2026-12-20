import type { DraftState, Provenance } from './types';

export function relativeTime(iso: string | null | undefined, now: number = Date.now()): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const diff = Math.round((now - t) / 1000);
  const future = diff < 0;
  const s = Math.abs(diff);
  let text: string;
  if (s < 45) text = future ? 'in a moment' : 'just now';
  else if (s < 90 * 60) text = `${Math.round(s / 60)} min`;
  else if (s < 36 * 3600) text = `${Math.round(s / 3600)} h`;
  else text = `${Math.round(s / 86400)} d`;
  if (text === 'just now' || text === 'in a moment') return text;
  return future ? `in ${text}` : `${text} ago`;
}

export function absoluteTime(iso: string | null | undefined): string {
  if (!iso) return '';
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
}

export function formatBytes(n: number | null | undefined): string {
  if (n === null || n === undefined) return '';
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  return `${(n / 1024 / 1024 / 1024).toFixed(1)} GB`;
}

/** Non-terminal draft states (the default of GET /drafts). */
export const ACTIVE_STATES: DraftState[] = ['open', 'in_review', 'mergeable', 'conflicted'];

export function isActiveState(s: DraftState): boolean {
  return ACTIVE_STATES.includes(s);
}

export function stateLabel(s: DraftState): string {
  return s.replace(/_/g, ' ');
}

/** Agent badge text, or null for a person's own change: "agent · opus-5.5". */
export function agentLabel(by: Provenance | null | undefined): string | null {
  if (!by) return null;
  const isAgent = by.actor_kind === 'agent' || !!by.agent_session || !!by.agent_model || !!by.agent_runtime;
  if (!isAgent) return null;
  const what = by.agent_model || by.agent_runtime || by.agent_session;
  return what ? `agent · ${what}` : 'agent';
}
