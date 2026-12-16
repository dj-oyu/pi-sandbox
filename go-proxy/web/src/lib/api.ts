export function getToken(): string {
  return localStorage.getItem('pi_proxy_token') || '';
}

export function setToken(tok: string) {
  localStorage.setItem('pi_proxy_token', tok);
}

export function resolvePath(path: string): string {
  if (!path.startsWith('/')) return path;
  const p = window.location.pathname;
  const idx = p.indexOf('/admin/ui');
  const prefix = idx > 0 ? p.slice(0, idx) : '';
  return `${prefix}${path}`;
}

export async function apiFetch<T = any>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  const tok = getToken();
  if (tok) {
    headers.set('Authorization', `Bearer ${tok}`);
  }
  if (init.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }
  const res = await fetch(resolvePath(path), { ...init, headers });
  const text = await res.text();
  let data: any = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = { raw: text };
  }
  if (!res.ok) {
    throw new Error(data?.error || `HTTP ${res.status}`);
  }
  return data as T;
}

export function withTokenQuery(path: string): string {
  const resolved = resolvePath(path);
  const tok = getToken();
  if (!tok) return resolved;
  const sep = resolved.includes('?') ? '&' : '?';
  return `${resolved}${sep}token=${encodeURIComponent(tok)}`;
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

export function shortTime(ts?: string): string {
  if (!ts) return '';
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return d.toTimeString().slice(0, 8);
}
export interface PiJob {
  id: string;
  profile: string;
  status: 'queued' | 'running' | 'cancelling' | 'completed' | 'failed' | 'cancelled';
  queuedAt: string;
  startedAt?: string;
}
