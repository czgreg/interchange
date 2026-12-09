// Vite plugin that answers /healthz and /api/* from mock/data.ts, for both
// `vite --mode mock` (dev) and `vite preview --mode mock` (built bundle).
// Subscription writes mutate in-memory state and sleep like a real refresh,
// so loading states and confirm flows can be exercised without a node.
import { createHash } from 'node:crypto';
import type { IncomingMessage, ServerResponse } from 'node:http';
import type { Connect, Plugin } from 'vite';
import * as data from './data';

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function readBody(req: IncomingMessage): Promise<any> {
  return new Promise((resolve) => {
    let raw = '';
    req.on('data', (c) => (raw += c));
    req.on('end', () => {
      try {
        resolve(raw ? JSON.parse(raw) : {});
      } catch {
        resolve({});
      }
    });
  });
}

function send(res: ServerResponse, status: number, body?: unknown) {
  if (body === undefined) {
    res.statusCode = status;
    res.end();
    return;
  }
  res.statusCode = status;
  res.setHeader('Content-Type', 'application/json');
  res.end(JSON.stringify(body));
}

function handler(): Connect.NextHandleFunction {
  let subs = data.initialSubs();
  let interval = 0;
  let refreshing = false;
  let wl = data.whitelist();
  let adultBlock = data.adultBlock();
  // Mirrors internal/api/auth.go closely enough to exercise the UI: once a
  // token is set every /api route needs it, rotation needs the current one,
  // and the old one dies immediately. Starts unset (login with an empty
  // token, then set one from the header menu).
  let apiToken = '';
  let rotatedAt = '';
  const fp = (t: string) => (t ? createHash('sha256').update(t).digest('hex').slice(0, 8) : '');
  const tokenStatus = () => ({
    configured: !!apiToken,
    source: apiToken ? 'file' : 'none',
    rotated_at: rotatedAt || undefined,
    fingerprint: fp(apiToken) || undefined,
  });

  return async (req, res, next) => {
    const url = new URL(req.url || '/', 'http://mock');
    const path = url.pathname;
    const method = req.method || 'GET';
    if (path !== '/healthz' && !path.startsWith('/api/')) return next();

    if (path === '/healthz') return send(res, 200, data.healthz());

    const authed = !apiToken || req.headers.authorization === 'Bearer ' + apiToken;
    if (path === '/api/auth/token' && method === 'POST') {
      if (!authed) return send(res, 401, { error: 'unauthorized' });
      const b = await readBody(req);
      const t = String(b.token || '');
      if (!/^[A-Za-z0-9_-]{32,256}$/.test(t)) return send(res, 400, { error: 'token must be 32-256 base64url chars' });
      if (t === apiToken) return send(res, 400, { error: 'new token equals the current one' });
      await sleep(400);
      apiToken = t;
      rotatedAt = new Date().toISOString();
      return send(res, 200, tokenStatus());
    }
    if (!authed) return send(res, 401, { error: 'unauthorized' });
    if (path === '/api/auth/token') return send(res, 200, tokenStatus());
    if (path === '/api/status') return send(res, 200, data.status(subs));
    if (path === '/api/proxies/active') return send(res, 200, data.active(subs));
    if (path === '/api/nodes/health') return send(res, 200, data.nodesHealth());
    if (path === '/api/pool/transitions') return send(res, 200, data.transitions());
    if (path === '/api/pool/terminal') {
      const ip = url.searchParams.get('ip');
      if (!ip) return send(res, 400, { error: 'missing ?ip= query parameter' });
      await sleep(250);
      return send(res, 200, data.terminal(ip));
    }

    if (path === '/api/rule-sets') return send(res, 200, data.ruleSets(wl));
    if (path === '/api/whitelist') {
      if (method === 'PUT') {
        const b = await readBody(req);
        await sleep(2500); // real PUT re-renders + reloads mihomo
        wl = {
          mode: String(b.mode || wl.mode),
          geosites: b.geosites || [],
          geoips: b.geoips || [],
          domain_suffix: b.domain_suffix || [],
          ip_cidr: b.ip_cidr || [],
          fake_ip_skip: b.fake_ip_skip || [],
        };
      }
      return send(res, 200, wl);
    }
    if (path === '/api/whitelist/resolved') return send(res, 200, data.resolvedWhitelist(wl));

    if (path === '/api/adult-block') {
      if (method === 'PUT') {
        const b = await readBody(req);
        if (typeof b.enabled !== 'boolean') return send(res, 400, { error: 'enabled field is required' });
        if (b.enabled && !adultBlock.rule_set_installed) {
          return send(res, 409, {
            error: 'cannot enable adult-content blocking: missing category-porn.mrs — redeploy (scripts/stage.sh ships them) and retry',
          });
        }
        adultBlock = {
          ...adultBlock,
          enabled: b.enabled,
          allow: Array.isArray(b.allow) ? b.allow.map((s: string) => String(s).trim()).filter(Boolean) : adultBlock.allow,
        };
      }
      return send(res, 200, adultBlock);
    }

    if (path === '/api/subscribe/refresh-interval') {
      if (method === 'PUT') interval = Number((await readBody(req)).seconds) || 0;
      return send(res, 200, { seconds: interval });
    }
    if (path === '/api/subscribe/refresh' && method === 'POST') {
      if (refreshing) return send(res, 409, { error: 'refresh already in progress' });
      refreshing = true;
      await sleep(2500);
      refreshing = false;
      return send(res, 200, { ok: true });
    }

    if (path === '/api/subscriptions') {
      if (method === 'POST') {
        const b = await readBody(req);
        if (subs.some((s) => s.name === b.name)) return send(res, 409, { error: 'subscription already exists' });
        await sleep(1500);
        subs = [
          ...subs,
          {
            name: b.name,
            url: String(b.url).replace(/token=(\w{4})\w+(\w{4})/, 'token=$1***$2'),
            enabled: true,
            format: b.format || 'auto',
            user_agent: b.user_agent || undefined,
            nodes_count: 12,
            last_refresh: new Date().toISOString(),
          },
        ];
        return send(res, 201, subs);
      }
      return send(res, 200, subs);
    }
    const m = path.match(/^\/api\/subscriptions\/(.+)$/);
    if (m) {
      const name = decodeURIComponent(m[1]);
      if (!subs.some((s) => s.name === name)) return send(res, 404, { error: 'subscription not found' });
      await sleep(1500);
      if (method === 'DELETE') {
        subs = subs.filter((s) => s.name !== name);
        return send(res, 204);
      }
      if (method === 'PUT') {
        const b = await readBody(req);
        subs = subs.map((s) => (s.name === name ? { ...s, user_agent: b.user_agent || undefined } : s));
        return send(res, 200, subs);
      }
    }
    return send(res, 404, { error: 'mock: no handler for ' + method + ' ' + path });
  };
}

export function mockApi(): Plugin {
  return {
    name: 'interchange-mock-api',
    configureServer(server) {
      server.middlewares.use(handler());
    },
    configurePreviewServer(server) {
      server.middlewares.use(handler());
    },
  };
}
