// Display formatters. Kept tolerant of missing values: scorer-less nodes and
// never-probed candidates send 0 / null, which must read as "—", not "0ms".

export function fmtMs(v?: number | null): string {
  if (v == null || v === 0) return '—';
  return v >= 1000 ? (v / 1000).toFixed(2) + 's' : Math.round(v) + 'ms';
}

export function fmtRate(v?: number | null): string {
  if (v == null || v < 0) return '—';
  return (v * 100).toFixed(0) + '%';
}

const pad = (n: number) => String(n).padStart(2, '0');

export function fmtTime(s?: string | null): string {
  if (!s) return '—';
  const d = new Date(s);
  if (isNaN(d.getTime())) return s;
  return (
    `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
  );
}

export function fmtClock(d: Date): string {
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function ago(s?: string | null): string {
  if (!s) return '';
  const secs = Math.floor((Date.now() - new Date(s).getTime()) / 1000);
  if (isNaN(secs) || secs < 0) return '';
  if (secs < 60) return secs + ' 秒前';
  if (secs < 3600) return Math.floor(secs / 60) + ' 分钟前';
  if (secs < 86400) return Math.floor(secs / 3600) + ' 小时前';
  return Math.floor(secs / 86400) + ' 天前';
}

export function fmtUptime(secs?: number): string {
  if (!secs) return '—';
  const d = Math.floor(secs / 86400);
  const h = Math.floor((secs % 86400) / 3600);
  return d ? `${d} 天 ${h} 小时` : `${h} 小时 ${Math.floor((secs % 3600) / 60)} 分`;
}

export function fmtSeconds(secs: number): string {
  if (secs === 0) return '关闭';
  if (secs % 3600 === 0) return secs / 3600 + ' 小时';
  if (secs % 60 === 0) return secs / 60 + ' 分钟';
  return secs + ' 秒';
}

/** Short tag text for a probe: "openai-api" → "openai", "accounts.google.com" → "google". */
export function probeLabel(name: string): string {
  const n = name.replace(/-api$/, '');
  const parts = n.split('.');
  return parts.length > 2 ? parts[parts.length - 2] : parts[0];
}

/** Node tags are "<subscription>/<node>"; split for two-line display. */
export function splitNode(tag: string): { sub: string; node: string } {
  const i = tag.indexOf('/');
  return i < 0 ? { sub: '', node: tag } : { sub: tag.slice(0, i), node: tag.slice(i + 1) };
}

/** Bytes in the 1024-based units providers show ("500G" plans are 500 GiB). */
export function fmtBytes(v?: number | null): string {
  if (v == null || v < 0) return '—';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let n = v;
  let i = 0;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return (i === 0 ? String(n) : n.toFixed(1).replace(/\.0$/, '')) + ' ' + units[i];
}

export type Level = 'ok' | 'warn' | 'bad';

export interface UsageView {
  used: number;
  total: number; // 0 = no quota reported
  remaining: number; // total - used, may be negative (over quota)
  pctUsed: number; // 0-100+, 0 when no quota
  quotaLevel: Level;
  daysLeft: number | null; // whole days until expiry, null when none reported
  expireLevel: Level;
  level: Level; // worse of the two
}

const worse = (a: Level, b: Level): Level => (a === 'bad' || b === 'bad' ? 'bad' : a === 'warn' || b === 'warn' ? 'warn' : 'ok');

/**
 * Renewal / top-up urgency for one subscription. Quota: ≤5% left is bad,
 * ≤20% warn. Expiry: ≤3 days (or past) bad, ≤7 days warn. 2026-10-18's
 * 沃迪 outage was a quota at 100.3% that nothing displayed.
 */
export function usageView(u: { upload_bytes: number; download_bytes: number; total_bytes: number; expire?: string }, now = Date.now()): UsageView {
  const used = (u.upload_bytes || 0) + (u.download_bytes || 0);
  // A "quota" under 1 MiB is not a real plan: momo云 sends total=31 (bytes)
  // with download=5. Treat it as not reported rather than showing 5 B / 31 B.
  const total = (u.total_bytes || 0) >= 1024 * 1024 ? u.total_bytes : 0;
  const remaining = total - used;
  const pctUsed = total > 0 ? (used / total) * 100 : 0;
  const quotaLevel: Level = total <= 0 ? 'ok' : remaining <= total * 0.05 ? 'bad' : remaining <= total * 0.2 ? 'warn' : 'ok';
  let daysLeft: number | null = null;
  let expireLevel: Level = 'ok';
  if (u.expire) {
    const t = new Date(u.expire).getTime();
    if (!isNaN(t)) {
      // Rounded away from now: 4.2 days left reads "剩 5 天", 2 hours past
      // reads "已过期 1 天" — never "剩 0 天" for a plan that still works.
      const ms = t - now;
      daysLeft = ms >= 0 ? Math.ceil(ms / 86400000) : -Math.ceil(-ms / 86400000);
      expireLevel = daysLeft <= 3 ? 'bad' : daysLeft <= 7 ? 'warn' : 'ok';
    }
  }
  return { used, total, remaining, pctUsed, quotaLevel, daysLeft, expireLevel, level: worse(quotaLevel, expireLevel) };
}

export function fmtDate(s?: string | null): string {
  if (!s) return '—';
  const d = new Date(s);
  if (isNaN(d.getTime())) return s;
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}
