import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Card,
  Empty,
  Grid,
  InputTag,
  Message,
  Modal,
  Radio,
  Select,
  Space,
  Statistic,
  Switch,
  Tag,
} from '@arco-design/web-react';
import { IconRefresh, IconSave, IconUndo } from '@arco-design/web-react/icon';
import * as api from '../api';
import type { AdultBlockState, RuleSetEntry, RuleSets, ResolvedWhitelist, Whitelist } from '../types';
import { ago, fmtTime } from '../format';

const { Row, Col } = Grid;

const EMPTY: Whitelist = {
  mode: 'whitelist',
  geosites: [],
  geoips: [],
  domain_suffix: [],
  ip_cidr: [],
  fake_ip_skip: [],
};

const CATEGORY_LABEL: Record<string, string> = {
  tech: '科技',
  streaming: '流媒体',
  social: '社交',
  productivity: '办公 / 设计',
  app: '应用（IP 直连）',
  reference: '参考 / 百科',
};

/** Catalog entries grouped by category. The option label carries the
 *  installed flag so the dropdown is searchable by tag name and still says
 *  whether the .srs is on disk (a not-installed tag adds a download to the
 *  next PUT). Values stay the tags themselves; groups are display-only. */
function groupByCategory(entries: RuleSetEntry[] = []) {
  const byCat = new Map<string, RuleSetEntry[]>();
  for (const e of entries) {
    const list = byCat.get(e.category) || [];
    list.push(e);
    byCat.set(e.category, list);
  }
  return Array.from(byCat.entries())
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([cat, items]) => ({
      category: cat,
      label: CATEGORY_LABEL[cat] ? `${CATEGORY_LABEL[cat]} · ${cat}` : cat,
      items: items.slice().sort((a, b) => a.name.localeCompare(b.name)),
    }));
}

const trimAll = (xs: string[]) => xs.map((x) => x.trim()).filter(Boolean);

function normalize(wl: Whitelist): Whitelist {
  return {
    mode: wl.mode,
    geosites: wl.geosites,
    geoips: wl.geoips,
    domain_suffix: trimAll(wl.domain_suffix),
    ip_cidr: trimAll(wl.ip_cidr),
    fake_ip_skip: trimAll(wl.fake_ip_skip),
  };
}

const same = (a: Whitelist | null, b: Whitelist) => a != null && JSON.stringify(a) === JSON.stringify(b);

/* AdultBlockCard — the adult-content switch plus its exemption list.
 * Independent of the whitelist form: it owns PUT /api/adult-block, which
 * re-renders and hot-reloads mihomo on its own. The exemption list exists
 * because these are community domain lists — health, sex-ed and community
 * resources do get caught, and this is the only escape hatch. */
function AdultBlockCard() {
  const [state, setState] = useState<AdultBlockState | null>(null);
  const [enabled, setEnabled] = useState(false);
  const [allow, setAllow] = useState<string[]>([]);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState('');

  const load = useCallback(async () => {
    setLoading(true);
    setErr('');
    try {
      const s = await api.getAdultBlock();
      setState(s);
      setEnabled(s.enabled);
      setAllow(s.allow);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const dirty =
    state != null &&
    (enabled !== state.enabled || JSON.stringify(trimAll(allow)) !== JSON.stringify(state.allow));

  const save = () => {
    if (enabled && state && !state.rule_set_installed) {
      Message.error('节点上缺少规则集文件，先重新部署再开启。');
      return;
    }
    Modal.confirm({
      title: enabled ? '开启成人内容封禁？' : '关闭成人内容封禁？',
      content: (
        <div>
          名单内成人域名的请求会被直接拒绝。这是<b>域名名单匹配</b>，不是内容识别：
          ECH 加密 SNI、纯 IP 地址、平台内/图片搜索/即时通讯内容都不覆盖；命中表现为连接重置，
          没有提示页。保存会重载 mihomo（约 3–5 秒中断）。
        </div>
      ),
      okText: '保存并重载',
      onOk: async () => {
        setSaving(true);
        setErr('');
        try {
          const next = await api.putAdultBlock(enabled, trimAll(allow));
          setState(next);
          setEnabled(next.enabled);
          setAllow(next.allow);
          Message.success('成人内容封禁设置已保存');
        } catch (e) {
          setErr((e as Error).message);
        } finally {
          setSaving(false);
        }
      },
    });
  };

  const missing = state?.missing || [];

  return (
    <Card
      bordered={false}
      className="mb"
      title="成人内容封禁"
      extra={<span className="dim">PUT /api/adult-block</span>}
      loading={loading}
    >
      <Space size={12} wrap>
        <Switch
          checked={enabled}
          onChange={setEnabled}
          disabled={saving || (state != null && !state.rule_set_installed && !state.enabled)}
        />
        <span>{enabled ? '已开启' : '未开启'}</span>
        <Tag size="small" color={state?.rule_set_installed ? 'green' : 'red'}>
          {state?.rule_set_installed ? '规则集已安装' : '规则集缺失'}
        </Tag>
      </Space>

      {missing.length > 0 && (
        <Alert
          type="error"
          className="mt"
          title="节点缺少规则集文件"
          content={`缺少 ${missing.join('、')}。这些文件由部署包提供，重新部署（make redeploy-92 或 scripts/stage.sh）后即可开启。`}
        />
      )}

      <div className="mt">
        <div className="wl-label">
          误杀豁免 <span className="dim">adult_block_allow</span>
        </div>
        <InputTag
          value={allow}
          onChange={setAllow}
          placeholder="example-health.org"
          allowClear
        />
        <div className="dim small">
          裸域名，匹配其所有子域；+.example.com / *.example.com 也可，保存后统一成裸域名。
          排在 REJECT 之前：whitelist 模式下直连，overseas 模式下按正常路由出去。
        </div>
      </div>

      {err && <Alert type="error" className="mt" title="操作失败" content={err} />}

      <Space size={12} wrap className="mt">
        <Button type="primary" icon={<IconSave />} loading={saving} disabled={!dirty} onClick={save}>
          保存并重载
        </Button>
        <Button
          icon={<IconUndo />}
          disabled={!dirty || saving}
          onClick={() => state && (setEnabled(state.enabled), setAllow(state.allow))}
        >
          放弃修改
        </Button>
        <span className="dim">{dirty ? '有未保存的修改' : '与应用配置一致'}</span>
      </Space>
    </Card>
  );
}

export default function WhitelistPage() {
  const [saved, setSaved] = useState<Whitelist | null>(null);
  const [form, setForm] = useState<Whitelist>(EMPTY);
  const [catalog, setCatalog] = useState<RuleSets | null>(null);
  const [resolved, setResolved] = useState<ResolvedWhitelist | null>(null);
  const [resolvedErr, setResolvedErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [loadErr, setLoadErr] = useState('');
  const [saving, setSaving] = useState(false);
  const [saveErr, setSaveErr] = useState('');

  const loadResolved = useCallback(async () => {
    try {
      setResolved(await api.getWhitelistResolved());
      setResolvedErr('');
    } catch (e) {
      // 503 when the expander is not configured on this node — informational only.
      setResolved(null);
      setResolvedErr((e as Error).message);
    }
  }, []);

  const load = useCallback(async () => {
    setLoading(true);
    setLoadErr('');
    try {
      const [wl, rs] = await Promise.all([api.getWhitelist(), api.getRuleSets()]);
      setSaved(wl);
      setForm(wl);
      setCatalog(rs);
    } catch (e) {
      setLoadErr((e as Error).message);
    } finally {
      setLoading(false);
    }
    await loadResolved();
  }, [loadResolved]);

  useEffect(() => {
    void load();
  }, [load]);

  const geoGroups = useMemo(() => groupByCategory(catalog?.geosites.catalog), [catalog]);
  const ipGroups = useMemo(() => groupByCategory(catalog?.geoips.catalog), [catalog]);
  const domainExamples = catalog?.geosites.domain_suffix_examples || [];
  const ipExamples = catalog?.geoips.ip_cidr_examples || [];

  const dirty = !same(saved, form);
  const overseas = form.mode === 'overseas';

  const patch = (part: Partial<Whitelist>) => setForm((f) => ({ ...f, ...part }));

  const save = () => {
    const body = normalize(form);
    if (body.mode !== 'overseas' && !body.geosites.length && !body.geoips.length && !body.domain_suffix.length && !body.ip_cidr.length) {
      Message.error('白名单模式下至少要留一条匹配规则；要清空请先把模式切成 overseas。');
      return;
    }
    const pendingDownload = [
      ...body.geosites.filter((n) => !catalog?.geosites.catalog.find((e) => e.name === n)?.installed),
      ...body.geoips.filter((n) => !catalog?.geoips.catalog.find((e) => e.name === n)?.installed),
    ];
    Modal.confirm({
      title: '保存白名单并重载 mihomo？',
      content: (
        <div>
          PUT 是整体替换，保存后立即重载数据面（约 3–5 秒连接中断）。
          {pendingDownload.length > 0 && (
            <div className="mt">
              有 {pendingDownload.length} 个规则集尚未下载，会先从 MetaCubeX 拉取 .srs，最多可能多等几十秒。
            </div>
          )}
        </div>
      ),
      okText: '保存并重载',
      onOk: async () => {
        setSaving(true);
        setSaveErr('');
        try {
          const next = await api.putWhitelist(body);
          setSaved(next);
          setForm(next);
          Message.success('白名单已保存并重载');
          // Re-read the catalog so 未下载 markers and selected flags match disk.
          api.getRuleSets().then(setCatalog, () => undefined);
          // Expansion runs in the background after PUT; this snapshot may lag.
          api.getWhitelistResolved().then(setResolved, () => undefined);
        } catch (e) {
          setSaveErr((e as Error).message);
        } finally {
          setSaving(false);
        }
      },
    });
  };

  if (loadErr && !saved) {
    return (
      <div className="page">
        <Alert
          type="error"
          title="读取白名单失败"
          content={loadErr}
          action={
            <Button icon={<IconRefresh />} onClick={() => void load()}>
              重试
            </Button>
          }
        />
      </div>
    );
  }

  return (
    <div className="page">
      <Alert
        type="warning"
        className="mb"
        title="保存会重载数据面"
        content="白名单决定哪些流量走机场。保存是整体替换（PUT），会重载 mihomo 并造成约 3–5 秒连接中断；选中的 geosite/geoip 若尚未下载，会先从 MetaCubeX 拉取 .srs。每台节点的白名单各自独立，不要拿另一台的列表覆盖过来。"
      />

      <Card bordered={false} className="mb" title="分流模式" extra={<Tag size="small">{form.mode}</Tag>}>
        <Radio.Group type="button" value={form.mode} onChange={(v) => patch({ mode: v as string })}>
          <Radio value="whitelist">whitelist · 只有命中列表的域名/IP 走机场</Radio>
          <Radio value="overseas">overseas · 所有非 CN 流量走机场</Radio>
        </Radio.Group>
        <div className="dim mt">
          {overseas
            ? 'overseas 模式下下面的匹配列表不参与渲染，但会原样保留在配置里，切回来即恢复。'
            : '未被任何规则命中的域名按国内直连处理。'}
        </div>
      </Card>

      <Row gutter={16} className="mb">
        <Col xs={24} lg={12}>
          <Card
            bordered={false}
            title="域名规则集 · geosite"
            extra={<span className="dim">已选 {form.geosites.length}</span>}
          >
            <Select
              mode="multiple"
              allowClear
              showSearch
              placeholder="搜索并选择 geosite-*"
              value={form.geosites}
              onChange={(v: string[]) => patch({ geosites: v })}
              maxTagCount={6}
            >
              {geoGroups.map((g) => (
                <Select.OptGroup key={g.category} label={g.label}>
                  {g.items.map((e) => (
                    <Select.Option key={e.name} value={e.name}>
                      {e.installed ? e.name : `${e.name} · 未下载`}
                    </Select.Option>
                  ))}
                </Select.OptGroup>
              ))}
            </Select>
            <div className="dim mt small">
              未安装的规则集会在保存时下载。geosite-cn 是路由基建，不在 catalog 中，无需选择。
            </div>
          </Card>
        </Col>
        <Col xs={24} lg={12}>
          <Card
            bordered={false}
            title="IP 规则集 · geoip"
            extra={<span className="dim">已选 {form.geoips.length}</span>}
          >
            <Select
              mode="multiple"
              allowClear
              showSearch
              placeholder="搜索并选择 geoip-*"
              value={form.geoips}
              onChange={(v: string[]) => patch({ geoips: v })}
              maxTagCount={6}
            >
              {ipGroups.map((g) => (
                <Select.OptGroup key={g.category} label={g.label}>
                  {g.items.map((e) => (
                    <Select.Option key={e.name} value={e.name}>
                      {e.installed ? e.name : `${e.name} · 未下载`}
                    </Select.Option>
                  ))}
                </Select.OptGroup>
              ))}
            </Select>
            <div className="dim mt small">
              给不查 DNS 的应用用（例如 Telegram 直接连 IP）。geoip-cn 不在 catalog 中。
            </div>
          </Card>
        </Col>
      </Row>

      <Card bordered={false} className="mb" title="字面量规则">
        <Row gutter={16}>
          <Col xs={24} lg={8}>
            <div className="wl-field">
              <div className="wl-label">
                域名后缀 <span className="dim">domain_suffix</span>
              </div>
              <InputTag
                value={form.domain_suffix}
                onChange={(v: string[]) => patch({ domain_suffix: v })}
                placeholder={domainExamples.slice(0, 2).join(', ') || 'example.com'}
                allowClear
              />
              <div className="dim small">
                裸域名，匹配其所有子域。示例：{domainExamples.slice(0, 4).join('、') || '—'}
              </div>
            </div>
          </Col>
          <Col xs={24} lg={8}>
            <div className="wl-field">
              <div className="wl-label">
                IP / CIDR <span className="dim">ip_cidr</span>
              </div>
              <InputTag
                value={form.ip_cidr}
                onChange={(v: string[]) => patch({ ip_cidr: v })}
                placeholder={ipExamples.slice(0, 2).join(', ') || '149.154.0.0/16'}
                allowClear
              />
              <div className="dim small">
                裸 IP 会补成 /32 或 /128。示例：{ipExamples.slice(0, 3).join('、') || '—'}
              </div>
            </div>
          </Col>
          <Col xs={24} lg={8}>
            <div className="wl-field">
              <div className="wl-label">
                内网域名 <span className="dim">fake_ip_skip</span>
              </div>
              <InputTag
                value={form.fake_ip_skip}
                onChange={(v: string[]) => patch({ fake_ip_skip: v })}
                placeholder="paigod.work"
                allowClear
              />
              <div className="dim small">
                这些后缀走国内 DoH 解析。paigod.work / .paigod.work / +.paigod.work 均可，保存后统一为 +. 前缀。
              </div>
            </div>
          </Col>
        </Row>
      </Card>

      <AdultBlockCard />

      <Card bordered={false} className="mb">
        <Space size={12} wrap>
          <Button type="primary" icon={<IconSave />} loading={saving} disabled={!dirty} onClick={save}>
            保存并重载
          </Button>
          <Button icon={<IconUndo />} disabled={!dirty || saving} onClick={() => saved && setForm(saved)}>
            放弃修改
          </Button>
          <Button icon={<IconRefresh />} loading={loading} onClick={() => void load()}>
            重新读取
          </Button>
          <span className="dim">{dirty ? '有未保存的修改' : saved ? '与节点配置一致' : ''}</span>
        </Space>
        {saveErr && <Alert type="error" className="mt" title="保存失败" content={saveErr} />}
      </Card>

      <ResolvedCard resolved={resolved} err={resolvedErr} onRefresh={loadResolved} />
    </div>
  );
}

function ResolvedCard({
  resolved,
  err,
  onRefresh,
}: {
  resolved: ResolvedWhitelist | null;
  err: string;
  onRefresh: () => Promise<void>;
}) {
  return (
    <Card
      bordered={false}
      title="展开快照"
      extra={
        <Space size={10}>
          {resolved?.stale && <Tag color="orange">已过期</Tag>}
          <Button size="small" icon={<IconRefresh />} onClick={() => void onRefresh()}>
            刷新
          </Button>
        </Space>
      }
    >
      {err ? (
        <Alert type="info" content={`展开快照不可用：${err}（该节点可能未启用 expander）`} />
      ) : !resolved ? (
        <Empty description="还没有展开结果" />
      ) : (
        <div>
          <Row gutter={16} className="mb">
            <Col xs={12} md={6}>
              <Statistic title="展开域名" value={resolved.domains_count} groupSeparator />
            </Col>
            <Col xs={12} md={6}>
              <Statistic title="展开 IP CIDR" value={resolved.ip_cidrs_count} groupSeparator />
            </Col>
            <Col xs={12} md={6}>
              <Statistic
                title="构建于"
                value={ago(resolved.last_built_at) || '—'}
              />
            </Col>
            <Col xs={12} md={6}>
              <Statistic title="数据源" value={resolved.source ? '社区 geosite' : '—'} />
            </Col>
          </Row>
          <div className="dim small">
            飞连「极速模式」消费这份展开结果（只有具体域名 + CIDR，不认规则集 tag）。保存白名单后展开在后台重建，这里的快照可能滞后一轮。
            构建时间：{fmtTime(resolved.last_built_at)}
          </div>
          {resolved.last_error && (
            <Alert type="warning" className="mt" title="上次构建报错" content={resolved.last_error} />
          )}
        </div>
      )}
    </Card>
  );
}
