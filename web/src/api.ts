/* Control-plane API client.
 *
 * 设计约束（来自 docs/api.md，改动前先读那份文档）：
 *  1. GET /api/subscriptions 返回的 url 是**脱敏**的（token=dead***beef）。
 *     PUT 又要求 url 非空。所以编辑表单绝不回填脱敏 URL —— 那会把
 *     星号写进生产配置。要改 URL 必须粘贴完整新 URL（见 pages/Subscriptions）。
 *  2. 订阅的增删改、以及 POST /api/subscribe/refresh 都会重载 mihomo
 *     （约 3–5 秒中断），所以这些操作一律先确认。请求本身要慢得多：
 *     每个订阅最多两次 fetch（UA 回退探测），实测冷刷新 17–30s。确认
 *     文案必须说出这个时长 —— 操作者以为卡死而掐断连接，正是
 *     2026-09-24 那次配置落盘但 reload 没跑的起因。
 *  3. token 只放在这个模块的内存变量里。不进 web storage —— 这个页面
 *     可能开在共享的运维机上，而 token 能读到带凭据的订阅 URL。
 *
 * Endpoint paths are written as single-quoted literals on purpose:
 * internal/api/ui_test.go extracts them and asserts each one is registered
 * in api.go, so a renamed route fails `go test` instead of 404-ing here.
 */
import type {
  Active,
  AdultBlockState,
  Healthz,
  NodesHealth,
  RefreshInterval,
  ResolvedWhitelist,
  RuleSets,
  Status,
  Subscription,
  TerminalAssignment,
  TokenStatus,
  Transitions,
  Whitelist,
} from './types';

let base = '';
let token = '';

export function connect(nextBase: string, nextToken: string) {
  base = nextBase.trim().replace(/\/+$/, '');
  token = nextToken;
}

export function disconnect() {
  base = '';
  token = '';
}

export function currentBase() {
  return base;
}

export class ApiError extends Error {
  constructor(public status: number, message: string) {
    super(message);
  }
}

async function request<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = {};
  if (token) headers.Authorization = 'Bearer ' + token;
  if (opts.body) headers['Content-Type'] = 'application/json';

  const res = await fetch(base + path, { ...opts, headers });
  if (res.status === 401) throw new ApiError(401, '401 未授权 —— token 不正确');
  if (res.status === 204) return null as T;

  const text = await res.text();
  if (!res.ok) {
    // Errors are either http.Error plain text or writeJSON {"error": "..."}.
    let msg = text.split('\n')[0].trim() || res.statusText;
    try {
      const body = JSON.parse(text);
      if (body && typeof body.error === 'string') msg = body.error;
    } catch {
      /* plain text */
    }
    throw new ApiError(res.status, `${res.status} ${msg}`);
  }
  if (!text) return null as T;
  return JSON.parse(text) as T;
}

const json = (body: unknown): RequestInit => ({ body: JSON.stringify(body) });

/** /healthz is unauthenticated and answers 503 with a body when an assertion fails. */
export async function getHealthz(): Promise<{ httpStatus: number; body: Healthz | null }> {
  const res = await fetch(base + '/healthz');
  let body: Healthz | null = null;
  try {
    body = await res.json();
  } catch {
    /* non-JSON: older binary */
  }
  return { httpStatus: res.status, body };
}

export const getStatus = () => request<Status>('/api/status');
export const getActive = () => request<Active>('/api/proxies/active');
export const getNodesHealth = () => request<NodesHealth>('/api/nodes/health');
export const getSubscriptions = () => request<Subscription[]>('/api/subscriptions');
export const getRefreshInterval = () => request<RefreshInterval>('/api/subscribe/refresh-interval');
export const getTransitions = (limit = 100) =>
  request<Transitions>('/api/pool/transitions?limit=' + limit);
export const getTerminal = (ip: string) =>
  request<TerminalAssignment>('/api/pool/terminal?ip=' + encodeURIComponent(ip));

export const addSubscription = (sub: { name: string; url: string; format: string; user_agent: string }) =>
  request<Subscription[]>('/api/subscriptions', { method: 'POST', ...json(sub) });

export const updateSubscription = (name: string, sub: { url: string; user_agent: string }) =>
  request<unknown>('/api/subscriptions/' + encodeURIComponent(name), { method: 'PUT', ...json(sub) });

export const deleteSubscription = (name: string) =>
  request<null>('/api/subscriptions/' + encodeURIComponent(name), { method: 'DELETE' });

export const refreshSubscriptions = () =>
  request<{ ok: boolean }>('/api/subscribe/refresh', { method: 'POST' });

export const setRefreshInterval = (seconds: number) =>
  request<RefreshInterval>('/api/subscribe/refresh-interval', { method: 'PUT', ...json({ seconds }) });

// Whitelist PUT is a whole-document replace (not a patch) and reloads
// mihomo. Its `mode` is authoritative for data_plane.route.mode; sending
// mode="overseas" with empty lists is the only way to intentionally clear.
export const getWhitelist = () => request<Whitelist>('/api/whitelist');

export const putWhitelist = (wl: Whitelist) =>
  request<Whitelist>('/api/whitelist', { method: 'PUT', ...json(wl) });

export const getRuleSets = () => request<RuleSets>('/api/rule-sets');

/** Adult-content blocking — two REJECT rules ahead of the CN-direct line,
 *  with a domain exemption list. PUT re-renders and hot-reloads mihomo
 *  (3–5s), no restart. It answers 409 when a rule-set file is missing, so
 *  the caller must surface that instead of pretending the block is on.
 *  Omitting `allow` keeps the stored list; [] clears it. */
export const getAdultBlock = () => request<AdultBlockState>('/api/adult-block');

export const putAdultBlock = (enabled: boolean, allow?: string[]) =>
  request<AdultBlockState>('/api/adult-block', {
    method: 'PUT',
    ...json(allow === undefined ? { enabled } : { enabled, allow }),
  });

export const getWhitelistResolved = () => request<ResolvedWhitelist>('/api/whitelist/resolved');

export const getTokenStatus = () => request<TokenStatus>('/api/auth/token');

/** True when requests to the node go over cleartext HTTP (not via a loopback
 *  tunnel) — i.e. the token would cross the network unencrypted. */
export function plaintext(): boolean {
  let u: URL;
  try {
    u = new URL(base || location.origin);
  } catch {
    return false;
  }
  return u.protocol === 'http:' && !viaLoopback();
}

/** True when this page talks to the node over its own loopback (SSH tunnel). */
export function viaLoopback(): boolean {
  let host: string;
  try {
    host = new URL(base || location.origin).hostname;
  } catch {
    return false;
  }
  return host === 'localhost' || host === '127.0.0.1' || host === '[::1]' || host === '::1';
}

/** 32 random bytes as base64url (43 chars) — the alphabet the server accepts.
 *  getRandomValues works over plain http too; randomUUID does not. */
export function generateToken(): string {
  const b = new Uint8Array(32);
  crypto.getRandomValues(b);
  let s = '';
  b.forEach((x) => (s += String.fromCharCode(x)));
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

/** Status probe with an explicit token, bypassing the module's current one. */
async function probeWith(tok: string): Promise<boolean> {
  try {
    const res = await fetch(base + '/api/auth/token', {
      headers: tok ? { Authorization: 'Bearer ' + tok } : {},
    });
    return res.ok;
  } catch {
    return false;
  }
}

export type RotateOutcome =
  | { ok: true; status: TokenStatus }
  | { ok: false; message: string; stillOld: boolean };

/** Set or rotate the API token, then switch this tab over to it.
 *
 *  The old token stops working the moment the server accepts the new one,
 *  so a lost response must not be retried blindly: if the POST dies on the
 *  network, probe the new token first (it may already be live), then the
 *  old one, and report which is in effect. */
export async function rotateToken(next: string): Promise<RotateOutcome> {
  const old = token;
  let res: Response;
  try {
    res = await fetch(base + '/api/auth/token', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        ...(old ? { Authorization: 'Bearer ' + old } : {}),
      },
      body: JSON.stringify({ token: next }),
    });
  } catch {
    if (await probeWith(next)) {
      token = next;
      const status = await getTokenStatus().catch(() => ({ configured: true, source: 'file' }) as TokenStatus);
      return { ok: true, status };
    }
    const stillOld = await probeWith(old);
    return {
      ok: false,
      stillOld,
      message: stillOld
        ? '请求没有送达或没有返回。新 token 未生效，旧 token 仍然有效。'
        : '请求没有送达或没有返回，新旧 token 都探测失败。节点可能暂时不可达，稍后用新 token 登录试试；仍不行请 SSH 上节点查看 /var/lib/leap/api-token。',
    };
  }
  const text = await res.text();
  if (!res.ok) {
    return { ok: false, stillOld: true, message: `${res.status} ${text.split('\n')[0].trim() || res.statusText}` };
  }
  token = next;
  // Verify the switch end to end with the token this tab now holds.
  if (!(await probeWith(next))) {
    return { ok: false, stillOld: false, message: '服务端已接受新 token，但用它验证失败。请用新 token 重新登录。' };
  }
  return { ok: true, status: JSON.parse(text) as TokenStatus };
}
