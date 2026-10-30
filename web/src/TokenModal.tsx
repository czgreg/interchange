/* API token: status, generate, confirm, apply.
 *
 * The token is generated here, in the browser, and is sent to the node only
 * after the operator confirms they saved it — the server switches to it
 * immediately and the old one stops working, so an unsaved token is a
 * lock-out (recoverable only over SSH). Two gates guard that:
 *  - "I saved it" checkbox
 *  - typing the token's last 4 characters, which forces a look at the copy
 *    they actually kept rather than a reflexive click.
 * Closing the modal at any point before 确认生效 discards the token.
 */
import { useEffect, useState } from 'react';
import { Alert, Button, Checkbox, Descriptions, Input, Message, Modal, Space, Tag } from '@arco-design/web-react';
import { IconCopy, IconRefresh } from '@arco-design/web-react/icon';
import * as api from './api';
import type { TokenStatus } from './types';
import { fmtTime } from './format';

interface Props {
  visible: boolean;
  onClose: () => void;
}

const SOURCE_LABEL: Record<string, string> = {
  file: '文件（/var/lib/leap/api-token）',
  yaml: 'gateway.yaml 内联（轮换一次即迁移到文件）',
  none: '未设置',
};

export default function TokenModal({ visible, onClose }: Props) {
  const [status, setStatus] = useState<TokenStatus | null>(null);
  const [statusErr, setStatusErr] = useState('');
  const [draft, setDraft] = useState('');
  const [saved, setSaved] = useState(false);
  const [tail, setTail] = useState('');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  const [done, setDone] = useState<TokenStatus | null>(null);

  useEffect(() => {
    if (!visible) return;
    // Every open starts clean: no token from a previous attempt survives.
    setDraft('');
    setSaved(false);
    setTail('');
    setErr('');
    setDone(null);
    setStatus(null);
    setStatusErr('');
    api.getTokenStatus().then(setStatus, (e: Error) => setStatusErr(e.message));
  }, [visible]);

  const close = () => {
    setDraft('');
    setTail('');
    onClose();
  };

  const generate = () => {
    setDraft(api.generateToken());
    setSaved(false);
    setTail('');
    setErr('');
  };

  const copy = async () => {
    // navigator.clipboard needs a secure context, which http://<ip> is not.
    try {
      await navigator.clipboard.writeText(draft);
      Message.success('已复制');
    } catch {
      Message.info('当前页面不允许脚本写剪贴板，请在输入框里全选后手动复制');
    }
  };

  const apply = async () => {
    setBusy(true);
    setErr('');
    const r = await api.rotateToken(draft);
    setBusy(false);
    if (r.ok) {
      setDone(r.status);
      setStatus(r.status);
      setDraft('');
      setTail('');
      return;
    }
    setErr(r.message);
  };

  const bootstrap = status ? !status.configured : false;
  const bootstrapBlocked = bootstrap && !api.viaLoopback();
  const canApply = !!draft && saved && tail === draft.slice(-4) && !busy && !bootstrapBlocked;

  return (
    <Modal
      title="API Token"
      visible={visible}
      onCancel={close}
      maskClosable={!busy && !draft}
      escToExit={!busy}
      style={{ width: 600 }}
      unmountOnExit
      footer={
        done ? (
          <Button type="primary" onClick={close}>
            完成
          </Button>
        ) : (
          <Space>
            <Button onClick={close} disabled={busy}>
              取消
            </Button>
            <Button type="primary" status="danger" disabled={!canApply} loading={busy} onClick={apply}>
              确认生效
            </Button>
          </Space>
        )
      }
    >
      {statusErr && <Alert type="error" content={'读取状态失败：' + statusErr} />}
      {status && (
        <Descriptions
          column={1}
          size="small"
          border
          data={[
            {
              label: '状态',
              value: status.configured ? <Tag color="green">已设置</Tag> : <Tag color="red">未设置（API 未鉴权）</Tag>,
            },
            { label: '来源', value: SOURCE_LABEL[status.source] || status.source },
            { label: '指纹', value: <span className="mono">{status.fingerprint || '—'}</span> },
            { label: '上次轮换', value: status.rotated_at ? fmtTime(status.rotated_at) : '—' },
          ]}
        />
      )}

      {api.plaintext() && (
        <Alert
          className="mt"
          type="warning"
          content="当前通过明文 HTTP 连接节点，新 token 会明文经过网络。节点 API 已是 HTTPS，请改用 https:// 地址，或先 ssh -L 18080:127.0.0.1:18080 <节点> 再从 https://127.0.0.1:18080/ui/ 操作。"
        />
      )}
      {bootstrapBlocked && (
        <Alert
          className="mt"
          type="error"
          content="节点还没有 token。首次设置只接受来自节点本机的请求：请先 ssh -L 18080:127.0.0.1:18080 <节点>，再从 https://127.0.0.1:18080/ui/ 打开本页设置。"
        />
      )}

      {done ? (
        <Alert
          className="mt"
          type="success"
          title="新 token 已生效"
          content={
            <div>
              <div>
                新指纹 <span className="mono">{done.fingerprint}</span>。旧 token 已失效。
              </div>
              <div>本标签页已切换到新 token；其他已打开的标签页会退回登录页。</div>
              <div>
                记得更新 <span className="mono">local.mk</span> 里的 <span className="mono">LEAP_TOKEN</span>（make / 部署脚本用）。
              </div>
              {done.warning && <div className="err">{done.warning}</div>}
            </div>
          }
        />
      ) : (
        <div className="mt">
          {!draft ? (
            <Button icon={<IconRefresh />} onClick={generate} disabled={!status || bootstrapBlocked}>
              {bootstrap ? '生成 token' : '生成新 token'}
            </Button>
          ) : (
            <Space direction="vertical" style={{ width: '100%' }}>
              <Alert
                type="warning"
                content="这个 token 只显示这一次。点「确认生效」后旧 token 立即失效；没保存就生效，只能 SSH 上节点找回。"
              />
              <Input.Group compact>
                <Input
                  className="mono"
                  readOnly
                  value={draft}
                  style={{ width: 'calc(100% - 96px)' }}
                  onFocus={(e) => e.target.select()}
                  aria-label="新 token"
                />
                <Button icon={<IconCopy />} onClick={copy} style={{ width: 96 }}>
                  复制
                </Button>
              </Input.Group>
              <Button size="mini" type="text" onClick={generate} disabled={busy}>
                重新生成
              </Button>
              <Checkbox checked={saved} onChange={setSaved} disabled={busy}>
                我已把它保存到 local.mk / 密码库
              </Checkbox>
              <Input
                className="mono"
                placeholder="输入 token 的最后 4 位以确认"
                value={tail}
                onChange={setTail}
                maxLength={4}
                disabled={!saved || busy}
                style={{ width: 240 }}
                aria-label="token 末 4 位"
              />
            </Space>
          )}
        </div>
      )}
      {err && <Alert type="error" content={err} className="mt" />}
    </Modal>
  );
}
