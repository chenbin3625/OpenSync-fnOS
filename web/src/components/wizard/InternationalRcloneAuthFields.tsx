import { useEffect, useRef, useState } from 'react';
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
import { IconLink, IconRefresh, IconTickCircle } from '@douyinfe/semi-icons';
import {
  api,
  type ICloudDriveAuthStartResult,
  type ICloudDriveAuthStep,
  type ProviderOAuthExchangeResult,
  type ProviderOAuthStartResult,
} from '../../lib/api';
import { notify } from '../../lib/notify';
import { AuthField, AuthSection, AUTH_HINT_STYLE } from './shared/AuthFormPrimitives';
import OAuthCodeFlowPanel from './shared/OAuthCodeFlowPanel';
import { useOAuthCodeFlow } from './shared/useOAuthCodeFlow';
import {
  buildInternationalRcloneConfig,
  defaultInternationalRcloneAuthState,
  type InternationalRcloneAuthState,
  type InternationalRcloneDriver,
} from './providers/extraDriverConfigs';

export {
  buildInternationalRcloneConfig,
  defaultInternationalRcloneAuthState,
  type InternationalRcloneAuthState,
  type InternationalRcloneDriver,
};

const { Text } = Typography;

export interface InternationalRcloneAuthFieldsProps {
  driver: InternationalRcloneDriver;
  state: InternationalRcloneAuthState;
  onChange: (patch: Partial<InternationalRcloneAuthState>) => void;
  isEdit?: boolean;
  active?: boolean;
  proxyUrl?: string;
  insecureSkipVerify?: boolean;
}

function DropboxFields({
  state,
  onChange,
  isEdit,
  active,
  proxyUrl,
}: {
  state: InternationalRcloneAuthState;
  onChange: (patch: Partial<InternationalRcloneAuthState>) => void;
  isEdit: boolean;
  active: boolean;
  proxyUrl?: string;
}) {
  const [dropboxTab, setDropboxTab] = useState<'oauth' | 'token'>('oauth');
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  stateRef.current = state;
  onChangeRef.current = onChange;

  const oauth = useOAuthCodeFlow<ProviderOAuthStartResult, ProviderOAuthExchangeResult>({
    active: active && dropboxTab === 'oauth',
    validateStart: () => {
      if (!stateRef.current.dropboxClientId.trim()) {
        notify.warning('请先填写 Dropbox App Key（Client ID）');
        return false;
      }
      return true;
    },
    startRequest: () =>
      api.startDropboxOAuth({
        client_id: stateRef.current.dropboxClientId.trim(),
        client_secret: stateRef.current.dropboxClientSecret.trim() || undefined,
        proxy_url: proxyUrl?.trim() || undefined,
      }),
    exchangeRequest: (session, callbackInput) =>
      api.exchangeDropboxOAuth({
        session_id: session.session_id,
        callback_input: callbackInput,
        proxy_url: proxyUrl?.trim() || undefined,
      }),
    onStarted: () => {
      notify.success('Dropbox 授权链接已生成');
    },
    onExchanged: (res) => {
      onChangeRef.current({ dropboxToken: res.token_json });
      notify.success(
        res.expiry
          ? `Dropbox 授权成功，Token 已填入（有效期至 ${res.expiry}）`
          : 'Dropbox 授权成功，Token 已自动填入',
      );
    },
    onStartError: (err) => {
      notify.error(err instanceof Error ? err.message : '生成 Dropbox 授权链接失败');
    },
    onExchangeError: (err) => {
      notify.error(err instanceof Error ? err.message : 'Dropbox Token 换取失败');
    },
  });

  return (
    <AuthSection>
      <Tabs
        type="card"
        activeKey={dropboxTab}
        onChange={(key) => setDropboxTab(key as 'oauth' | 'token')}
      >
        <TabPane tab="Dropbox 网页授权（推荐）" itemKey="oauth">
          <OAuthCodeFlowPanel
            banner="在 Dropbox App Console 创建 Scoped App，并把回调地址配置为 http://127.0.0.1:53682/。如果 App 未启用 Client Secret，可只填 App Key 使用 PKCE。"
            headerSlot={
              <div className="cs-grid-2">
                <AuthField label="App Key（Client ID）" required>
                  <Input
                    value={state.dropboxClientId}
                    autoComplete="off"
                    placeholder="Dropbox App Console 中的 App key"
                    onChange={(value) => {
                      onChange({ dropboxClientId: value });
                      oauth.reset();
                    }}
                  />
                </AuthField>
                <AuthField
                  label="App Secret（可留空）"
                  hint={
                    isEdit
                      ? '留空表示沿用已保存的 Secret；重新授权时如需刷新 Token，请填写。'
                      : '公开客户端可留空并使用 PKCE；机密客户端请填写。'
                  }
                >
                  <Input
                    mode="password"
                    value={state.dropboxClientSecret}
                    autoComplete="new-password"
                    placeholder="Dropbox App secret"
                    onChange={(value) => {
                      onChange({ dropboxClientSecret: value });
                      oauth.reset();
                    }}
                  />
                </AuthField>
              </div>
            }
            session={oauth.session}
            starting={oauth.starting}
            exchanging={oauth.exchanging}
            callbackInput={oauth.callbackInput}
            onCallbackInputChange={oauth.setCallbackInput}
            callbackLabel="粘贴回调 URL（或授权码）并换取 Token"
            callbackPlaceholder="http://127.0.0.1:53682/?code=...&state=..."
            callbackHint="（授权后浏览器提示无法连接属正常现象，复制地址栏完整 URL 粘贴到下方）"
            authorized={oauth.authorized}
            authorizedLabel="Dropbox Token 已换取并自动填入"
            expiry={oauth.expiry}
            startLabel="生成 Dropbox 授权链接"
            openLabel="打开 Dropbox 授权页"
            copySuccessMessage="Dropbox 授权链接已复制"
            onStart={() => void oauth.start()}
            onExchange={() => void oauth.exchange()}
          />
        </TabPane>

        <TabPane tab="导入 rclone Token" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <Banner
              type="info"
              closeIcon={null}
              description='备用方式：在可联网电脑执行 rclone authorize "dropbox"，把完整 JSON 粘贴到下方。Token 会原样交给 rclone，不做二次 obscure。'
            />
            <div className="cs-grid-2">
              <AuthField label="BYOC App Key（可选）" hint="仅当 Token 来自自建 Dropbox App 时填写。">
                <Input
                  value={state.dropboxClientId}
                  autoComplete="off"
                  onChange={(value) => onChange({ dropboxClientId: value })}
                />
              </AuthField>
              <AuthField label="BYOC App Secret（可选）" hint="与自建 App Key 配套；公开客户端可留空。">
                <Input
                  mode="password"
                  value={state.dropboxClientSecret}
                  autoComplete="new-password"
                  onChange={(value) => onChange({ dropboxClientSecret: value })}
                />
              </AuthField>
            </div>
            <AuthField
              label="Token JSON"
              required
              hint={
                isEdit
                  ? '留空表示沿用已保存凭据；修改时请粘贴完整新 token。'
                  : '需要 access_token 或 refresh_token。'
              }
            >
              <TextArea
                rows={5}
                value={state.dropboxToken}
                placeholder='{"access_token":"...","token_type":"bearer","refresh_token":"...","expiry":"..."}'
                onChange={(value) => onChange({ dropboxToken: value })}
              />
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>
      <AuthField
        label="分片大小"
        hint="Dropbox 大于该大小的文件会分片上传；rclone 默认 48Mi，最大建议不超过 150Mi。"
      >
        <Input
          value={state.dropboxChunkSize}
          placeholder="48Mi"
          onChange={(value) => onChange({ dropboxChunkSize: value })}
        />
      </AuthField>
      <AuthField label="共享模式" hint="共享模式仅适合浏览或单向读取，rclone 在该模式下限制写入、移动与删除。">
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
      </AuthField>
    </AuthSection>
  );
}

function ICloudDriveFields({
  state,
  onChange,
  isEdit,
  active,
  proxyUrl,
  insecureSkipVerify,
}: {
  state: InternationalRcloneAuthState;
  onChange: (patch: Partial<InternationalRcloneAuthState>) => void;
  isEdit: boolean;
  active: boolean;
  proxyUrl?: string;
  insecureSkipVerify?: boolean;
}) {
  const [icloudTab, setIcloudTab] = useState<'oauth' | 'manual'>('oauth');
  const [icloudSession, setIcloudSession] = useState<ICloudDriveAuthStartResult | null>(null);
  const [icloudStep, setIcloudStep] = useState<ICloudDriveAuthStep | null>(null);
  const [icloudResult, setIcloudResult] = useState('');
  const [icloudStarting, setIcloudStarting] = useState(false);
  const [icloudStepping, setIcloudStepping] = useState(false);
  const [icloudAuthorized, setIcloudAuthorized] = useState(false);
  const [icloudError, setIcloudError] = useState('');

  const mountedRef = useRef(true);
  const activeRef = useRef(active);
  const genRef = useRef(0);
  const onChangeRef = useRef(onChange);
  activeRef.current = active;
  onChangeRef.current = onChange;

  const isCurrent = (gen: number) =>
    mountedRef.current && activeRef.current && gen === genRef.current;

  const resetICloudFlow = () => {
    genRef.current += 1;
    setIcloudSession(null);
    setIcloudStep(null);
    setIcloudResult('');
    setIcloudStarting(false);
    setIcloudStepping(false);
    setIcloudAuthorized(false);
    setIcloudError('');
  };

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      genRef.current += 1;
    };
  }, []);

  useEffect(() => {
    if (!active) {
      resetICloudFlow();
    }
  }, [active]);

  const applyICloudStep = (step: ICloudDriveAuthStep) => {
    setIcloudStep(step);
    if (step.done) {
      const patch: Partial<InternationalRcloneAuthState> = {};
      if (step.trust_token) patch.icloudTrustToken = step.trust_token;
      patch.icloudCookies = step.cookies ?? '';
      if (step.apple_id) patch.icloudAppleId = step.apple_id;
      if (step.client_id) patch.icloudClientId = step.client_id;
      if (step.region) patch.icloudRegion = step.region;
      onChangeRef.current(patch);
      setIcloudAuthorized(true);
      setIcloudSession(null);
      setIcloudStep(null);
      setIcloudResult('');
      notify.success('iCloud 授权成功，trust token 与 cookies 已自动填入');
      return;
    }
    setIcloudResult(step.options?.[0]?.value ?? '');
  };

  const handleStartICloudAuth = async () => {
    if (!state.icloudAppleId.trim() || !state.icloudPassword) {
      notify.warning('请先填写 Apple ID 和主密码');
      return;
    }
    const gen = ++genRef.current;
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
      if (!isCurrent(gen)) return;
      setIcloudSession(res);
      applyICloudStep(res.step);
      if (!res.step.done) {
        notify.info('请按提示完成 Apple 双重认证');
      }
    } catch (err) {
      if (!isCurrent(gen)) return;
      const msg = err instanceof Error ? err.message : 'iCloud 授权失败';
      setIcloudError(msg);
      notify.error(msg);
    } finally {
      if (mountedRef.current && gen === genRef.current) {
        setIcloudStarting(false);
      }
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
    const gen = ++genRef.current;
    setIcloudStepping(true);
    setIcloudError('');
    try {
      const res = await api.stepICloudDriveAuth({
        session_id: icloudSession.session_id,
        result,
      });
      if (!isCurrent(gen)) return;
      applyICloudStep(res.step);
    } catch (err) {
      if (!isCurrent(gen)) return;
      const msg = err instanceof Error ? err.message : 'iCloud 验证失败';
      setIcloudError(msg);
      notify.error(msg);
    } finally {
      if (mountedRef.current && gen === genRef.current) {
        setIcloudStepping(false);
      }
    }
  };

  return (
    <AuthSection>
      <Banner
        type="warning"
        title="iCloud Drive 需要定期重新授权"
        description="rclone 使用 Apple 网页接口，不是公开的第三方 Drive API。trust token 通常约 30 天失效，届时必须重新完成 2FA 授权；本功能只接 iCloud Drive，不接 iCloud Photos，也不承诺长期无人值守双向同步。"
      />
      <div className="cs-grid-2">
        <AuthField label="Apple ID" required>
          <Input
            value={state.icloudAppleId}
            autoComplete="username"
            onChange={(value) => {
              onChange({ icloudAppleId: value });
              resetICloudFlow();
            }}
          />
        </AuthField>
        <AuthField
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
        </AuthField>
      </div>
      <div className="cs-grid-2">
        <AuthField label="Client ID" hint="高级项，通常留空使用 rclone 默认值。">
          <Input
            value={state.icloudClientId}
            autoComplete="off"
            onChange={(value) => {
              onChange({ icloudClientId: value });
              resetICloudFlow();
            }}
          />
        </AuthField>
        <AuthField label="区域" hint="中国大陆（云上贵州）账号可直接使用中国区端点。">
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
        </AuthField>
      </div>

      <Tabs
        type="card"
        activeKey={icloudTab}
        onChange={(key) => setIcloudTab(key as 'oauth' | 'manual')}
      >
        <TabPane tab="Apple 网页授权（推荐）" itemKey="oauth">
          <AuthSection style={{ paddingTop: 10 }}>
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

            <span style={AUTH_HINT_STYLE}>
              trust token 约 30 天失效；如果开启高级数据保护，Apple 还可能要求受信设备批准 PCS 访问。
            </span>
          </AuthSection>
        </TabPane>

        <TabPane tab="手动 Token 导入" itemKey="manual">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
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
            </AuthField>
            <AuthField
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
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>
    </AuthSection>
  );
}

export default function InternationalRcloneAuthFields({
  driver,
  state,
  onChange,
  isEdit = false,
  active = true,
  proxyUrl,
  insecureSkipVerify,
}: InternationalRcloneAuthFieldsProps): JSX.Element {
  if (driver === 'dropbox') {
    return (
      <DropboxFields
        key="dropbox"
        state={state}
        onChange={onChange}
        isEdit={isEdit}
        active={active}
        proxyUrl={proxyUrl}
      />
    );
  }

  if (driver === 'mega') {
    return (
      <AuthSection>
        <Banner
          type="warning"
          title="MEGA 接口非官方"
          description="rclone 通过社区维护的 go-mega 客户端接入 MEGA，不是 MEGA 官方开放 API。协议变化、特殊密码字符或高频登录可能导致兼容问题，极端情况下账号会被临时拒绝登录。"
        />
        <AuthField label="账号邮箱" required>
          <Input
            value={state.megaUser}
            autoComplete="username"
            onChange={(value) => onChange({ megaUser: value })}
          />
        </AuthField>
        <AuthField label="密码" required hint="保存时会使用 rclone obscure 加密，后续不会以明文回传到前端。">
          <Input
            mode="password"
            value={state.megaPass}
            autoComplete="new-password"
            onChange={(value) => onChange({ megaPass: value })}
          />
        </AuthField>
        <AuthField label="两步验证码" hint="仅首次登录需要；如账号未启用 2FA 请留空。一次性验证码会随配置加密保存。">
          <Input
            value={state.mega2FA}
            autoComplete="one-time-code"
            maxLength={16}
            onChange={(value) => onChange({ mega2FA: value })}
          />
        </AuthField>
        <AuthField label="删除行为">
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
        </AuthField>
      </AuthSection>
    );
  }

  if (driver === 'pcloud') {
    const tokenMode = state.pcloudAuthMode === 'token';
    return (
      <AuthSection>
        <Banner
          type="info"
          title="pCloud Token 与账号密码二选一"
          description="美国账号连接 api.pcloud.com，欧洲账号连接 eapi.pcloud.com。Token 模式直接使用已有授权；账号密码模式由后端调用 pCloud userinfo?getauth=1 换取 token 并保存。切换区域会清除旧区域的凭据。"
        />
        <AuthField label="认证方式" required>
          <RadioGroup
            value={state.pcloudAuthMode}
            onChange={(event) =>
              onChange({ pcloudAuthMode: event.target.value as InternationalRcloneAuthState['pcloudAuthMode'] })
            }
          >
            <Radio value="token">Token</Radio>
            <Radio value="password">账号密码</Radio>
          </RadioGroup>
        </AuthField>
        {tokenMode ? (
          <AuthField
            label="Token JSON"
            hint="执行 rclone authorize pcloud 后粘贴完整 JSON；编辑已有连接时留空表示沿用已保存的 token。"
          >
            <TextArea
              rows={5}
              value={state.pcloudToken}
              placeholder='{"access_token":"...","token_type":"bearer","expiry":"..."}'
              onChange={(value) => onChange({ pcloudToken: value })}
            />
          </AuthField>
        ) : (
          <div className="cs-grid-2">
            <AuthField label="账号邮箱" required>
              <Input
                value={state.pcloudUsername}
                autoComplete="username"
                placeholder="user@example.com"
                onChange={(value) => onChange({ pcloudUsername: value })}
              />
            </AuthField>
            <AuthField label="账号密码" required hint="仅用于换取 token 与 cleanup，保存时加密。">
              <Input
                mode="password"
                value={state.pcloudPassword}
                autoComplete="new-password"
                placeholder={isEdit ? '留空保留已保存密码' : ''}
                onChange={(value) => onChange({ pcloudPassword: value })}
              />
            </AuthField>
          </div>
        )}
        <AuthField label="数据区域" required>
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
        </AuthField>
        <AuthField label="根目录 ID" hint="默认 d0。填写数字时会自动补上 rclone 的 d 前缀。">
          <Input
            value={state.pcloudRootFolderId}
            placeholder="d0"
            onChange={(value) => onChange({ pcloudRootFolderId: value })}
          />
        </AuthField>
      </AuthSection>
    );
  }

  return (
    <ICloudDriveFields
      key="iclouddrive"
      state={state}
      onChange={onChange}
      isEdit={isEdit}
      active={active}
      proxyUrl={proxyUrl}
      insecureSkipVerify={insecureSkipVerify}
    />
  );
}
