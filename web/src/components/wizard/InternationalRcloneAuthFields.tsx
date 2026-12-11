import { useEffect, useState, type ReactNode } from 'react';
import {
  Banner,
  Button,
  Card,
  Input,
  Radio,
  RadioGroup,
  Select,
  Space,
  Switch,
  TabPane,
  Tabs,
  Tag,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconCopy,
  IconExternalOpen,
  IconLink,
  IconRefresh,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type ICloudDriveAuthStartResult,
  type ICloudDriveAuthStep,
  type ProviderOAuthStartResult,
} from '../../lib/api';
import { notify } from '../../lib/notify';
import { openExternalUrl } from '../../lib/fnosSdk';
import { copyText } from '../../lib/clipboard';

const { Text } = Typography;

export type InternationalRcloneDriver = 'dropbox' | 'mega' | 'pcloud' | 'iclouddrive';

export interface InternationalRcloneAuthState {
  dropboxToken: string;
  dropboxClientId: string;
  dropboxClientSecret: string;
  dropboxChunkSize: string;
  dropboxSharedFiles: boolean;
  dropboxSharedFolders: boolean;
  megaUser: string;
  megaPass: string;
  mega2FA: string;
  megaHardDelete: boolean;
  megaUseHTTPS: boolean;
  pcloudToken: string;
  pcloudAuthMode: 'token' | 'password';
  pcloudUsername: string;
  pcloudPassword: string;
  pcloudHostname: 'api.pcloud.com' | 'eapi.pcloud.com';
  pcloudRootFolderId: string;
  icloudAppleId: string;
  icloudPassword: string;
  icloudTrustToken: string;
  icloudCookies: string;
  icloudClientId: string;
  icloudRegion: 'global' | 'china';
}

export interface InternationalRcloneAuthFieldsProps {
  driver: InternationalRcloneDriver;
  state: InternationalRcloneAuthState;
  onChange: (patch: Partial<InternationalRcloneAuthState>) => void;
  isEdit?: boolean;
  proxyUrl?: string;
  insecureSkipVerify?: boolean;
}

const SECTION_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

const FIELD_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
  minWidth: 0,
};

const LABEL_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
};

const HINT_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

export function defaultInternationalRcloneAuthState(): InternationalRcloneAuthState {
  return {
    dropboxToken: '',
    dropboxClientId: '',
    dropboxClientSecret: '',
    dropboxChunkSize: '48Mi',
    dropboxSharedFiles: false,
    dropboxSharedFolders: false,
    megaUser: '',
    megaPass: '',
    mega2FA: '',
    megaHardDelete: false,
    megaUseHTTPS: false,
    pcloudToken: '',
    pcloudAuthMode: 'token',
    pcloudUsername: '',
    pcloudPassword: '',
    pcloudHostname: 'api.pcloud.com',
    pcloudRootFolderId: 'd0',
    icloudAppleId: '',
    icloudPassword: '',
    icloudTrustToken: '',
    icloudCookies: '',
    icloudClientId: '',
    icloudRegion: 'global',
  };
}

function extractTokenJSON(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const start = trimmed.indexOf('{');
  const end = trimmed.lastIndexOf('}');
  if (start < 0 || end < start) return null;
  try {
    const parsed = JSON.parse(trimmed.slice(start, end + 1));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    if (!parsed.access_token && !parsed.refresh_token) return null;
    return JSON.stringify(parsed);
  } catch {
    return null;
  }
}

function parseDropboxChunkSizeBytes(raw: string): number | null {
  const trimmed = raw.trim();
  const match = /^(\d+(?:\.\d+)?)([KMGTP]i?)?$/i.exec(trimmed);
  if (!match) return null;
  const value = Number(match[1]);
  if (!Number.isFinite(value) || value <= 0) return null;
  const suffix = (match[2] ?? '').toLowerCase();
  const multiplier =
    suffix === ''
      ? 1024
      : suffix === 'k' || suffix === 'ki'
        ? 1024
        : suffix === 'm' || suffix === 'mi'
          ? 1024 ** 2
          : suffix === 'g' || suffix === 'gi'
            ? 1024 ** 3
            : suffix === 't' || suffix === 'ti'
              ? 1024 ** 4
              : 1024 ** 5;
  return value * multiplier;
}

function normalizePCloudRoot(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return 'd0';
  if (/^\d+$/.test(trimmed)) return `d${trimmed}`;
  return trimmed;
}

function isMaskedSecret(value: string | undefined): boolean {
  return !value || value === '********';
}

export function buildInternationalRcloneConfig(
  driver: InternationalRcloneDriver,
  state: InternationalRcloneAuthState,
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  if (driver === 'dropbox') {
    const token = extractTokenJSON(state.dropboxToken) ?? (existingConfig.token || null);
    if (!token) return { error: '请粘贴 rclone authorize "dropbox" 输出的完整 token JSON' };
    if (state.dropboxSharedFiles && state.dropboxSharedFolders) {
      return { error: 'shared_files 与 shared_folders 不能同时启用' };
    }
    const chunkSize = state.dropboxChunkSize.trim() || '48Mi';
    const chunkSizeBytes = parseDropboxChunkSizeBytes(chunkSize);
    if (chunkSizeBytes === null) {
      return { error: '分片大小格式无效，例如 48Mi' };
    }
    if (chunkSizeBytes > 150 * 1024 ** 2) {
      return { error: 'Dropbox 分片大小不能超过 150MiB' };
    }
    const config: Record<string, string> = {
      chunk_size: chunkSize,
      shared_files: state.dropboxSharedFiles ? 'true' : 'false',
      shared_folders: state.dropboxSharedFolders ? 'true' : 'false',
    };
    if (state.dropboxToken.trim()) config.token = token;
    if (state.dropboxClientId.trim()) config.client_id = state.dropboxClientId.trim();
    if (state.dropboxClientSecret.trim()) config.client_secret = state.dropboxClientSecret.trim();
    if (!state.dropboxClientId.trim() && existingConfig.client_id) config.client_id = '';
    if (!state.dropboxClientId.trim() && existingConfig.client_secret) config.client_secret = '';
    return { config };
  }

  if (driver === 'mega') {
    const user = state.megaUser.trim() || existingConfig.user || '';
    const pass = state.megaPass;
    if (!user) return { error: '请填写 MEGA 账号邮箱' };
    if (!pass && !existingConfig.pass) return { error: '请填写 MEGA 账号密码' };
    const config: Record<string, string> = {
      user,
      hard_delete: state.megaHardDelete ? 'true' : 'false',
      use_https: state.megaUseHTTPS ? 'true' : 'false',
    };
    if (pass) config.pass = pass;
    if (state.mega2FA.trim()) config['2fa'] = state.mega2FA.trim();
    return { config };
  }

  if (driver === 'pcloud') {
    const username = state.pcloudUsername.trim() || existingConfig.username || '';
    const mode = state.pcloudAuthMode;
    const regionChanged = Boolean(existingConfig.hostname) && existingConfig.hostname !== state.pcloudHostname;
    const config: Record<string, string> = {
      hostname: state.pcloudHostname,
      root_folder_id: normalizePCloudRoot(state.pcloudRootFolderId),
      auth_mode: mode,
    };
    if (mode === 'token') {
      const typed = state.pcloudToken.trim();
      const parsed = typed ? extractTokenJSON(typed) : null;
      if (typed && !parsed) {
        return { error: 'pCloud Token JSON 格式无效，请粘贴完整 token JSON' };
      }
      const tokenPresent = !regionChanged && Boolean(existingConfig.token);
      if (!parsed && !tokenPresent) {
        return { error: '请填写 pCloud Token JSON，或切换到账号密码模式' };
      }
      if (parsed) config.token = parsed;
      else if (!isMaskedSecret(existingConfig.token)) config.token = existingConfig.token;
    } else {
      const passwordPresent = !regionChanged && Boolean(existingConfig.password);
      const password = state.pcloudPassword || (passwordPresent ? existingConfig.password : '');
      if (!username) return { error: '请填写 pCloud 账号邮箱' };
      if (!password) return { error: '请填写 pCloud 账号密码' };
      if (existingConfig.username && username !== existingConfig.username && !state.pcloudPassword) {
        return { error: '更换 pCloud 账号后需要重新填写密码' };
      }
      config.username = username;
      if (state.pcloudPassword) config.password = state.pcloudPassword;
    }
    return { config };
  }

  const appleId = state.icloudAppleId.trim() || existingConfig.apple_id || '';
  if (!appleId) return { error: '请填写 Apple ID' };
  if (!state.icloudPassword && !existingConfig.password) return { error: '请填写 Apple ID 密码' };
  if (!state.icloudTrustToken.trim() && !existingConfig.trust_token) return { error: '请填写 iCloud trust_token' };
  const config: Record<string, string> = {
    service: 'drive',
    apple_id: appleId,
    region: state.icloudRegion,
  };
  if (state.icloudPassword) config.password = state.icloudPassword;
  if (state.icloudTrustToken.trim()) config.trust_token = state.icloudTrustToken.trim();
  if (state.icloudCookies.trim()) config.cookies = state.icloudCookies.trim();
  if (state.icloudClientId.trim() || existingConfig.client_id) config.client_id = state.icloudClientId.trim();
  return { config };
}

function Field({
  label,
  hint,
  required = false,
  children,
}: {
  label: string;
  hint?: string;
  required?: boolean;
  children: ReactNode;
}): JSX.Element {
  return (
    <div style={FIELD_STYLE}>
      <span style={LABEL_STYLE}>
        {label}
        {required ? <Text type="danger"> *</Text> : null}
      </span>
      {children}
      {hint ? <span style={HINT_STYLE}>{hint}</span> : null}
    </div>
  );
}

export default function InternationalRcloneAuthFields({
  driver,
  state,
  onChange,
  isEdit = false,
  proxyUrl,
  insecureSkipVerify,
}: InternationalRcloneAuthFieldsProps): JSX.Element {
  const [dropboxTab, setDropboxTab] = useState<'oauth' | 'token'>('oauth');
  const [dropboxSession, setDropboxSession] = useState<ProviderOAuthStartResult | null>(null);
  const [dropboxAuthStarting, setDropboxAuthStarting] = useState(false);
  const [dropboxExchanging, setDropboxExchanging] = useState(false);
  const [dropboxCallback, setDropboxCallback] = useState('');
  const [dropboxAuthorized, setDropboxAuthorized] = useState(false);

  const [icloudTab, setIcloudTab] = useState<'oauth' | 'manual'>('oauth');
  const [icloudSession, setIcloudSession] = useState<ICloudDriveAuthStartResult | null>(null);
  const [icloudStep, setIcloudStep] = useState<ICloudDriveAuthStep | null>(null);
  const [icloudResult, setIcloudResult] = useState('');
  const [icloudStarting, setIcloudStarting] = useState(false);
  const [icloudStepping, setIcloudStepping] = useState(false);
  const [icloudAuthorized, setIcloudAuthorized] = useState(false);
  const [icloudError, setIcloudError] = useState('');

  useEffect(() => {
    setDropboxTab('oauth');
    setDropboxSession(null);
    setDropboxCallback('');
    setDropboxAuthorized(false);
    setDropboxAuthStarting(false);
    setDropboxExchanging(false);
    setIcloudTab('oauth');
    setIcloudSession(null);
    setIcloudStep(null);
    setIcloudResult('');
    setIcloudStarting(false);
    setIcloudStepping(false);
    setIcloudAuthorized(false);
    setIcloudError('');
  }, [driver]);

  const handleStartDropboxOAuth = async () => {
    const clientID = state.dropboxClientId.trim();
    if (!clientID) {
      notify.warning('请先填写 Dropbox App Key（Client ID）');
      return;
    }
    setDropboxAuthStarting(true);
    try {
      const res = await api.startDropboxOAuth({
        client_id: clientID,
        client_secret: state.dropboxClientSecret.trim() || undefined,
        proxy_url: proxyUrl?.trim() || undefined,
      });
      setDropboxSession(res);
      setDropboxCallback('');
      setDropboxAuthorized(false);
      notify.success('Dropbox 授权链接已生成');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '生成 Dropbox 授权链接失败');
    } finally {
      setDropboxAuthStarting(false);
    }
  };

  const handleExchangeDropboxOAuth = async () => {
    if (!dropboxSession || !dropboxCallback.trim()) return;
    setDropboxExchanging(true);
    try {
      const res = await api.exchangeDropboxOAuth({
        session_id: dropboxSession.session_id,
        callback_input: dropboxCallback.trim(),
        proxy_url: proxyUrl?.trim() || undefined,
      });
      onChange({ dropboxToken: res.token_json });
      setDropboxAuthorized(true);
      notify.success(
        res.expiry
          ? `Dropbox 授权成功，Token 已填入（有效期至 ${res.expiry}）`
          : 'Dropbox 授权成功，Token 已自动填入',
      );
    } catch (err) {
      notify.error(err instanceof Error ? err.message : 'Dropbox Token 换取失败');
    } finally {
      setDropboxExchanging(false);
    }
  };

  const applyICloudStep = (step: ICloudDriveAuthStep) => {
    setIcloudStep(step);
    if (step.done) {
      const patch: Partial<InternationalRcloneAuthState> = {};
      if (step.trust_token) patch.icloudTrustToken = step.trust_token;
      patch.icloudCookies = step.cookies ?? '';
      if (step.apple_id) patch.icloudAppleId = step.apple_id;
      if (step.client_id) patch.icloudClientId = step.client_id;
      if (step.region) patch.icloudRegion = step.region;
      onChange(patch);
      setIcloudAuthorized(true);
      setIcloudSession(null);
      setIcloudStep(null);
      setIcloudResult('');
      notify.success('iCloud 授权成功，trust token 与 cookies 已自动填入');
      return;
    }
    setIcloudResult(step.options?.[0]?.value ?? '');
  };

  const resetICloudFlow = () => {
    setIcloudSession(null);
    setIcloudStep(null);
    setIcloudResult('');
    setIcloudAuthorized(false);
    setIcloudError('');
  };

  const handleStartICloudAuth = async () => {
    if (!state.icloudAppleId.trim() || !state.icloudPassword) {
      notify.warning('请先填写 Apple ID 和主密码');
      return;
    }
    setIcloudStarting(true);
    setIcloudError('');
    setIcloudAuthorized(false);
    setIcloudSession(null);
    setIcloudStep(null);
    try {
      const res = await api.startICloudDriveAuth({
        apple_id: state.icloudAppleId.trim(),
        password: state.icloudPassword,
        client_id: state.icloudClientId.trim() || undefined,
        region: state.icloudRegion,
        proxy_url: proxyUrl?.trim() || undefined,
        insecure_skip_verify: insecureSkipVerify,
      });
      setIcloudSession(res);
      applyICloudStep(res.step);
      if (!res.step.done) {
        notify.info('请按提示完成 Apple 双重认证');
      }
    } catch (err) {
      setIcloudError(err instanceof Error ? err.message : 'iCloud 授权失败');
      notify.error(err instanceof Error ? err.message : 'iCloud 授权失败');
    } finally {
      setIcloudStarting(false);
    }
  };

  const handleStepICloudAuth = async (value?: string) => {
    if (!icloudSession) {
      notify.warning('请先点击「开始 iCloud 授权」');
      return;
    }
    const result = (value ?? icloudResult).trim();
    if (!result) {
      notify.warning('请输入验证码或选择验证方式');
      return;
    }
    setIcloudStepping(true);
    setIcloudError('');
    try {
      const res = await api.stepICloudDriveAuth({
        session_id: icloudSession.session_id,
        result,
      });
      applyICloudStep(res.step);
    } catch (err) {
      setIcloudError(err instanceof Error ? err.message : 'iCloud 验证失败');
      notify.error(err instanceof Error ? err.message : 'iCloud 验证失败');
    } finally {
      setIcloudStepping(false);
    }
  };

  if (driver === 'dropbox') {
    return (
      <div style={SECTION_STYLE}>
        <Tabs
          type="card"
          activeKey={dropboxTab}
          onChange={(key) => setDropboxTab(key as 'oauth' | 'token')}
        >
          <TabPane tab="Dropbox 网页授权（推荐）" itemKey="oauth">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Banner
                type="info"
                closeIcon={null}
                description="在 Dropbox App Console 创建 Scoped App，并把回调地址配置为 http://127.0.0.1:53682/。如果 App 未启用 Client Secret，可只填 App Key 使用 PKCE。"
              />
              <div className="cs-grid-2">
                <Field label="App Key（Client ID）" required>
                  <Input
                    value={state.dropboxClientId}
                    autoComplete="off"
                    placeholder="Dropbox App Console 中的 App key"
                    onChange={(value) => {
                      onChange({ dropboxClientId: value });
                      setDropboxSession(null);
                      setDropboxAuthorized(false);
                    }}
                  />
                </Field>
                <Field
                  label="App Secret（可留空）"
                  hint={isEdit ? '留空表示沿用已保存的 Secret；重新授权时如需刷新 Token，请填写。' : '公开客户端可留空并使用 PKCE；机密客户端请填写。'}
                >
                  <Input
                    mode="password"
                    value={state.dropboxClientSecret}
                    autoComplete="new-password"
                    placeholder="Dropbox App secret"
                    onChange={(value) => {
                      onChange({ dropboxClientSecret: value });
                      setDropboxSession(null);
                      setDropboxAuthorized(false);
                    }}
                  />
                </Field>
              </div>

              <Space wrap spacing={8}>
                <Button
                  size="small"
                  type={dropboxSession?.auth_url ? 'tertiary' : 'primary'}
                  theme={dropboxSession?.auth_url ? 'light' : 'solid'}
                  icon={dropboxSession?.auth_url ? <IconRefresh /> : <IconLink />}
                  loading={dropboxAuthStarting}
                  onClick={() => void handleStartDropboxOAuth()}
                >
                  {dropboxSession?.auth_url ? '重新生成授权链接' : '生成 Dropbox 授权链接'}
                </Button>
                {dropboxSession?.auth_url && (
                  <>
                    <Button
                      size="small"
                      type="primary"
                      theme="solid"
                      icon={<IconExternalOpen />}
                      onClick={() => void openExternalUrl(dropboxSession.auth_url)}
                    >
                      打开 Dropbox 授权页
                    </Button>
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={async () => {
                        const ok = await copyText(dropboxSession.auth_url);
                        if (ok) {
                          notify.success('Dropbox 授权链接已复制');
                        } else {
                          notify.warning('复制失败，请手动选中授权链接复制');
                        }
                      }}
                    >
                      复制链接
                    </Button>
                  </>
                )}
              </Space>

              {dropboxSession && (
                <>
                  <span style={HINT_STYLE}>
                    回调地址：<Text code size="small">{dropboxSession.redirect_uri}</Text>
                    （授权后浏览器提示无法连接属正常现象，复制地址栏完整 URL 粘贴到下方）
                  </span>
                  <div style={FIELD_STYLE}>
                    <label style={LABEL_STYLE}>粘贴回调 URL（或授权码）并换取 Token</label>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                      <Input
                        style={{ flex: 1 }}
                        value={dropboxCallback}
                        onChange={setDropboxCallback}
                        placeholder="http://127.0.0.1:53682/?code=...&state=..."
                      />
                      <Button
                        type="primary"
                        theme="solid"
                        loading={dropboxExchanging}
                        disabled={!dropboxCallback.trim()}
                        onClick={() => void handleExchangeDropboxOAuth()}
                      >
                        换取 Token
                      </Button>
                    </div>
                  </div>
                </>
              )}

              {dropboxAuthorized && (
                <Tag size="small" color="green" type="light" prefixIcon={<IconCheckCircleStroked />}>
                  Dropbox Token 已换取并自动填入
                </Tag>
              )}
            </div>
          </TabPane>

          <TabPane tab="导入 rclone Token" itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Banner
                type="info"
                closeIcon={null}
                description='备用方式：在可联网电脑执行 rclone authorize "dropbox"，把完整 JSON 粘贴到下方。Token 会原样交给 rclone，不做二次 obscure。'
              />
              <div className="cs-grid-2">
                <Field label="BYOC App Key（可选）" hint="仅当 Token 来自自建 Dropbox App 时填写。">
                  <Input
                    value={state.dropboxClientId}
                    autoComplete="off"
                    onChange={(value) => onChange({ dropboxClientId: value })}
                  />
                </Field>
                <Field label="BYOC App Secret（可选）" hint="与自建 App Key 配套；公开客户端可留空。">
                  <Input
                    mode="password"
                    value={state.dropboxClientSecret}
                    autoComplete="new-password"
                    onChange={(value) => onChange({ dropboxClientSecret: value })}
                  />
                </Field>
              </div>
              <Field
                label="Token JSON"
                required
                hint={isEdit ? '留空表示沿用已保存凭据；修改时请粘贴完整新 token。' : '需要 access_token 或 refresh_token。'}
              >
                <TextArea
                  rows={5}
                  value={state.dropboxToken}
                  placeholder='{"access_token":"...","token_type":"bearer","refresh_token":"...","expiry":"..."}'
                  onChange={(value) => onChange({ dropboxToken: value })}
                />
              </Field>
            </div>
          </TabPane>
        </Tabs>
        <Field
          label="分片大小"
          hint="Dropbox 大于该大小的文件会分片上传；rclone 默认 48Mi，最大建议不超过 150Mi。"
        >
          <Input
            value={state.dropboxChunkSize}
            placeholder="48Mi"
            onChange={(value) => onChange({ dropboxChunkSize: value })}
          />
        </Field>
        <Field label="共享模式" hint="共享模式仅适合浏览或单向读取，rclone 在该模式下限制写入、移动与删除。">
          <div style={{ display: 'flex', gap: 24, flexWrap: 'wrap' }}>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.dropboxSharedFiles}
                onChange={(checked) => onChange({ dropboxSharedFiles: checked })}
              />
              <Text>共享文件 shared_files</Text>
            </span>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.dropboxSharedFolders}
                onChange={(checked) => onChange({ dropboxSharedFolders: checked })}
              />
              <Text>共享文件夹 shared_folders</Text>
            </span>
          </div>
        </Field>
      </div>
    );
  }

  if (driver === 'mega') {
    return (
      <div style={SECTION_STYLE}>
        <Banner
          type="warning"
          title="MEGA 接口非官方"
          description="rclone 通过社区维护的 go-mega 客户端接入 MEGA，不是 MEGA 官方开放 API。协议变化、特殊密码字符或高频登录可能导致兼容问题，极端情况下账号会被临时拒绝登录。"
        />
        <Field label="账号邮箱" required>
          <Input
            value={state.megaUser}
            autoComplete="username"
            onChange={(value) => onChange({ megaUser: value })}
          />
        </Field>
        <Field label="密码" required hint="保存时会使用 rclone obscure 加密，后续不会以明文回传到前端。">
          <Input
            mode="password"
            value={state.megaPass}
            autoComplete="new-password"
            onChange={(value) => onChange({ megaPass: value })}
          />
        </Field>
        <Field label="两步验证码" hint="仅首次登录需要；如账号未启用 2FA 请留空。一次性验证码会随配置加密保存。">
          <Input
            value={state.mega2FA}
            autoComplete="one-time-code"
            maxLength={16}
            onChange={(value) => onChange({ mega2FA: value })}
          />
        </Field>
        <Field label="删除行为">
          <div style={{ display: 'flex', gap: 24, flexWrap: 'wrap' }}>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.megaHardDelete}
                onChange={(checked) => onChange({ megaHardDelete: checked })}
              />
              <Text>永久删除 hard_delete</Text>
            </span>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.megaUseHTTPS}
                onChange={(checked) => onChange({ megaUseHTTPS: checked })}
              />
              <Text>传输使用 HTTPS</Text>
            </span>
          </div>
        </Field>
      </div>
    );
  }

  if (driver === 'pcloud') {
    const tokenMode = state.pcloudAuthMode === 'token';
    return (
      <div style={SECTION_STYLE}>
        <Banner
          type="info"
          title="pCloud Token 与账号密码二选一"
          description="美国账号连接 api.pcloud.com，欧洲账号连接 eapi.pcloud.com。Token 模式直接使用已有授权；账号密码模式由后端调用 pCloud userinfo?getauth=1 换取 token 并保存。切换区域会清除旧区域的凭据。"
        />
        <Field label="认证方式" required>
          <RadioGroup
            value={state.pcloudAuthMode}
            onChange={(event) =>
              onChange({ pcloudAuthMode: event.target.value as InternationalRcloneAuthState['pcloudAuthMode'] })
            }
          >
            <Radio value="token">Token</Radio>
            <Radio value="password">账号密码</Radio>
          </RadioGroup>
        </Field>
        {tokenMode ? (
          <Field
            label="Token JSON"
            hint="执行 rclone authorize pcloud 后粘贴完整 JSON；编辑已有连接时留空表示沿用已保存的 token。"
          >
            <TextArea
              rows={5}
              value={state.pcloudToken}
              placeholder='{"access_token":"...","token_type":"bearer","expiry":"..."}'
              onChange={(value) => onChange({ pcloudToken: value })}
            />
          </Field>
        ) : (
          <div className="cs-grid-2">
            <Field label="账号邮箱" required>
              <Input
                value={state.pcloudUsername}
                autoComplete="username"
                placeholder="user@example.com"
                onChange={(value) => onChange({ pcloudUsername: value })}
              />
            </Field>
            <Field label="账号密码" required hint="仅用于换取 token 与 cleanup，保存时加密。">
              <Input
                mode="password"
                value={state.pcloudPassword}
                autoComplete="new-password"
                placeholder={isEdit ? '留空保留已保存密码' : ''}
                onChange={(value) => onChange({ pcloudPassword: value })}
              />
            </Field>
          </div>
        )}
        <Field label="数据区域" required>
          <Select
            value={state.pcloudHostname}
            optionList={[
              { value: 'api.pcloud.com', label: '美国 / 全球（api.pcloud.com）' },
              { value: 'eapi.pcloud.com', label: '欧洲（eapi.pcloud.com）' },
            ]}
            onChange={(value) =>
              onChange({
                pcloudHostname: value as InternationalRcloneAuthState['pcloudHostname'],
                pcloudToken: '',
                pcloudPassword: '',
              })
            }
          />
        </Field>
        <Field label="根目录 ID" hint="默认 d0。填写数字时会自动补上 rclone 的 d 前缀。">
          <Input
            value={state.pcloudRootFolderId}
            placeholder="d0"
            onChange={(value) => onChange({ pcloudRootFolderId: value })}
          />
        </Field>
      </div>
    );
  }

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="warning"
        title="iCloud Drive 需要定期重新授权"
        description="rclone 使用 Apple 网页接口，不是公开的第三方 Drive API。trust token 通常约 30 天失效，届时必须重新完成 2FA 授权；本功能只接 iCloud Drive，不接 iCloud Photos，也不承诺长期无人值守双向同步。"
      />
      <div className="cs-grid-2">
        <Field label="Apple ID" required>
          <Input
            value={state.icloudAppleId}
            autoComplete="username"
            onChange={(value) => {
              onChange({ icloudAppleId: value });
              resetICloudFlow();
            }}
          />
        </Field>
        <Field
          label="Apple ID 密码"
          required
          hint="必须使用 Apple ID 主密码，不能使用 App 专用密码。仅用于本次授权，保存时加密。"
        >
          <Input
            mode="password"
            value={state.icloudPassword}
            autoComplete="new-password"
            onChange={(value) => {
              onChange({ icloudPassword: value });
              resetICloudFlow();
            }}
          />
        </Field>
      </div>
      <div className="cs-grid-2">
        <Field label="Client ID" hint="高级项，通常留空使用 rclone 默认值。">
          <Input
            value={state.icloudClientId}
            autoComplete="off"
            onChange={(value) => {
              onChange({ icloudClientId: value });
              resetICloudFlow();
            }}
          />
        </Field>
        <Field label="区域" hint="中国大陆（云上贵州）账号可直接使用中国区端点。">
          <Select
            value={state.icloudRegion}
            optionList={[
              { value: 'global', label: '自动识别（从全球端点开始）' },
              { value: 'china', label: '中国大陆（云上贵州）' },
            ]}
            onChange={(value) => {
              onChange({ icloudRegion: value as InternationalRcloneAuthState['icloudRegion'] });
              resetICloudFlow();
            }}
          />
        </Field>
      </div>

      <Tabs
        type="card"
        activeKey={icloudTab}
        onChange={(key) => setIcloudTab(key as 'oauth' | 'manual')}
      >
        <TabPane tab="Apple 网页授权（推荐）" itemKey="oauth">
          <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
            <Banner
              type="info"
              closeIcon={null}
              description="OpenSync 会直接调用 Apple 登录接口完成 SRP 登录，并根据账号情况提示设备推送、短信验证码或选择受信任手机号。无需安装命令行 rclone。"
            />
            <Space wrap spacing={8}>
              <Button
                type="primary"
                theme="solid"
                icon={icloudStarting || icloudStepping ? <IconRefresh /> : <IconLink />}
                loading={icloudStarting}
                disabled={icloudStepping}
                onClick={() => void handleStartICloudAuth()}
              >
                {icloudAuthorized ? '重新授权' : '开始 iCloud 授权'}
              </Button>
              {icloudAuthorized && (
                <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
                  trust token 已获取
                </Tag>
              )}
            </Space>

            {icloudError && (
              <Banner type="danger" closeIcon={null} description={icloudError} />
            )}

            {icloudStep && (
              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
              >
                <Text strong>{icloudStep.prompt || '请完成 Apple 双重认证'}</Text>
                {icloudStep.options && icloudStep.options.length > 0 ? (
                  <Select
                    style={{ width: '100%' }}
                    value={icloudResult}
                    optionList={icloudStep.options.map((option) => ({
                      value: option.value,
                      label: option.help ? `${option.help}（${option.value}）` : option.value,
                    }))}
                    onChange={(value) => setIcloudResult(String(value ?? ''))}
                  />
                ) : (
                  <Input
                    value={icloudResult}
                    autoComplete="one-time-code"
                    placeholder="输入 6 位验证码"
                    onChange={setIcloudResult}
                  />
                )}
                <Space wrap spacing={8}>
                  <Button
                    type="primary"
                    theme="solid"
                    loading={icloudStepping}
                    disabled={icloudStepping || !icloudResult.trim()}
                    onClick={() => void handleStepICloudAuth()}
                  >
                    继续
                  </Button>
                  {icloudStep.state === '2fa_do' && (
                    <Button
                      theme="light"
                      type="tertiary"
                      loading={icloudStepping}
                      disabled={icloudStepping}
                      onClick={() => void handleStepICloudAuth('sms')}
                    >
                      改用短信验证码
                    </Button>
                  )}
                </Space>
                <Text size="small" type="tertiary">
                  当前步骤：{icloudStep.state || '等待验证'}
                </Text>
              </Card>
            )}

            <span style={HINT_STYLE}>
              trust token 约 30 天失效；如果开启高级数据保护，Apple 还可能要求受信设备批准 PCS 访问。
            </span>
          </div>
        </TabPane>

        <TabPane tab="手动 Token 导入" itemKey="manual">
          <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
            <Field
              label="Trust Token"
              required={!isEdit}
              hint={
                isEdit
                  ? '留空表示沿用已保存的 trust token；约 30 天后失效，需要重新 2FA。'
                  : '从 rclone config 生成的 iCloud 配置中获取；约 30 天后失效，需要重新 2FA。'
              }
            >
              <TextArea
                rows={3}
                value={state.icloudTrustToken}
                placeholder={isEdit ? '留空沿用已保存的 trust token' : '粘贴 trust_token'}
                onChange={(value) => onChange({ icloudTrustToken: value })}
              />
            </Field>
            <Field
              label="Cookies"
              hint={
                isEdit
                  ? '可选。留空沿用已保存的 cookies；修改时粘贴完整 Cookie 字符串。'
                  : '可选。从 rclone 配置复制完整 cookies，可减少首次请求的重新认证。'
              }
            >
              <TextArea
                rows={3}
                value={state.icloudCookies}
                placeholder={isEdit ? '留空沿用已保存的 cookies' : '可选'}
                onChange={(value) => onChange({ icloudCookies: value })}
              />
            </Field>
          </div>
        </TabPane>
      </Tabs>
    </div>
  );
}
