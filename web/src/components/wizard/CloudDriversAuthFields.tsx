import { useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  Switch,
  TabPane,
  Tabs,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconExternalOpen,
} from '@douyinfe/semi-icons';
import {
  api,
  type AliyunDriveVerifyResult,
  type BaiduPanVerifyResult,
  type Cloud139QRPollResult,
  type Cloud139QRStartResult,
  type Cloud139VerifyResult,
  type Cloud189VerifyResult,
  type Pan115QRPollResult,
  type Pan115QRStartResult,
  type Pan115VerifyResult,
  type ProviderOAuthExchangeResult,
  type ProviderOAuthStartResult,
} from '../../lib/api';
import { formatBytes } from '../../lib/format';
import { notify } from '../../lib/notify';
import { openExternalUrl } from '../../lib/fnosSdk';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import {
  AUTH_FIELD_HEADER_STYLE,
  AUTH_HINT_STYLE,
  AUTH_LABEL_STYLE,
  AuthField,
  AuthSection,
  SavedSecretTag,
} from './shared/AuthFormPrimitives';
import OAuthCodeFlowPanel from './shared/OAuthCodeFlowPanel';
import QrLoginCard from './shared/QrLoginCard';
import { useOAuthCodeFlow } from './shared/useOAuthCodeFlow';
import { useQrAuthSession } from './shared/useQrAuthSession';
import type { DriverAuthState } from './providers/DriverAuthHost';

const { Text } = Typography;
const OPENLIST_TOKEN_URL = 'https://api.oplist.org/';

export interface CloudDriversAuthFieldsProps {
  driver: 'cloud189' | 'cloud139' | 'pan115' | 'aliyundrive' | 'baidupan';
  state: DriverAuthState;
  onChange: (patch: Partial<DriverAuthState>) => void;
  proxyUrl?: string;
  isEdit?: boolean;
  active?: boolean;
}

interface SubDriverProps {
  state: DriverAuthState;
  onChange: (patch: Partial<DriverAuthState>) => void;
  proxyUrl?: string;
  isEdit: boolean;
  active: boolean;
}

function useActiveVerifyGuard(active: boolean) {
  const mountedRef = useRef(true);
  const activeRef = useRef(active);
  const genRef = useRef(0);
  activeRef.current = active;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      genRef.current += 1;
    };
  }, []);

  useEffect(() => {
    if (!active) {
      genRef.current += 1;
    }
  }, [active]);

  const isCurrent = (gen: number) =>
    mountedRef.current && activeRef.current && gen === genRef.current;

  return { genRef, isCurrent };
}

/* ==================== 1. Cloud189 (天翼云盘) ==================== */

function Cloud189Fields({ state, onChange, proxyUrl, isEdit, active }: SubDriverProps): JSX.Element {
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<Cloud189VerifyResult | null>(null);
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  stateRef.current = state;
  onChangeRef.current = onChange;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerifyResult(null);
    }
  }, [active]);

  const clearVerify = () => {
    genRef.current += 1;
    setVerifying(false);
    setVerifyResult(null);
  };

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyCloud189({
        username: submitted.c189Username.trim() || undefined,
        password: submitted.c189Password || undefined,
        sms_code: submitted.c189SmsCode.trim() || undefined,
        access_token: submitted.c189AccessToken.trim() || undefined,
        refresh_token: submitted.c189RefreshToken.trim() || undefined,
        session_key: submitted.c189SessionKey.trim() || undefined,
        session_secret: submitted.c189SessionSecret.trim() || undefined,
        device_id: submitted.c189DeviceId.trim() || undefined,
        user_finger: submitted.c189UserFinger.trim() || undefined,
        type: submitted.c189Type,
        family_id: submitted.c189FamilyId.trim() || undefined,
        root_folder_id: submitted.c189RootFolderId.trim() || undefined,
        proxy_url: proxyUrl,
      });
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      if (res.credentials) {
        const patch: Partial<DriverAuthState> = {};
        if (res.credentials.access_token) patch.c189AccessToken = res.credentials.access_token;
        if (res.credentials.refresh_token) patch.c189RefreshToken = res.credentials.refresh_token;
        if (res.credentials.device_id) patch.c189DeviceId = res.credentials.device_id;
        if (res.credentials.session_key) patch.c189SessionKey = res.credentials.session_key;
        if (res.credentials.session_secret) patch.c189SessionSecret = res.credentials.session_secret;
        if (res.credentials.user_finger) patch.c189UserFinger = res.credentials.user_finger;
        if (res.family_id && !stateRef.current.c189FamilyId.trim()) patch.c189FamilyId = res.family_id;
        if (Object.keys(patch).length > 0) onChangeRef.current(patch);
      }
      notify.success('天翼云盘凭证校验成功');
    } catch (err) {
      if (!isCurrent(gen)) return;
      setVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '天翼云盘校验失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  return (
    <AuthSection>
      <AuthField
        label="空间类型"
        extra={
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={verifying}
            onClick={() => void handleVerify()}
          >
            校验账号并获取会话
          </Button>
        }
      >
        <RadioGroup
          type="button"
          value={state.c189Type}
          onChange={(e) => {
            onChange({ c189Type: e.target.value as 'personal' | 'family' });
            clearVerify();
          }}
        >
          <Radio value="personal">个人云</Radio>
          <Radio value="family">家庭云</Radio>
        </RadioGroup>
      </AuthField>

      <div className="cs-grid-2">
        <AuthField label="天翼账号（手机号 / 邮箱）">
          <Input
            value={state.c189Username}
            onChange={(val) => {
              onChange({ c189Username: val });
              clearVerify();
            }}
            placeholder={isEdit ? '留空保持不变' : '请输入天翼云盘手机号或账号'}
          />
        </AuthField>
        <AuthField
          label={`登录密码${isEdit ? '（留空不变）' : ''}`}
          extra={<SavedSecretTag show={isEdit && state.c189HasPassword} />}
        >
          <Input
            mode="password"
            value={state.c189Password}
            onChange={(val) => {
              onChange({ c189Password: val });
              clearVerify();
            }}
            placeholder={isEdit ? '留空保持原有密码' : '请输入登录密码'}
          />
        </AuthField>
      </div>

      <div className="cs-grid-2">
        <AuthField
          label="Refresh Token（可选，替代账号密码）"
          extra={<SavedSecretTag show={isEdit && state.c189HasRefreshToken} />}
        >
          <Input
            mode="password"
            className="cs-mono"
            value={state.c189RefreshToken}
            onChange={(val) => onChange({ c189RefreshToken: val })}
            placeholder="校验登录成功后会自动保存并续期"
          />
        </AuthField>
        <AuthField label="短信验证码 / 设备 ID">
          <Input
            value={state.c189SmsCode}
            onChange={(val) => onChange({ c189SmsCode: val })}
            placeholder="首次异地登录要求短信验证时填入"
          />
        </AuthField>
      </div>

      {verifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              账号 <b>{verifyResult.account || verifyResult.login_name || '已验证'}</b>
              {' · '}
              {verifyResult.type === 'family' ? '家庭云' : '个人云'}
              {verifyResult.total_space > 0
                ? ` · 已用 ${formatBytes(verifyResult.used_space)} / ${formatBytes(verifyResult.total_space)}`
                : ''}
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          {state.c189Type === 'family' && (
            <AuthField label="家庭云 ID (family_id)">
              <Input
                className="cs-mono"
                value={state.c189FamilyId}
                onChange={(val) => onChange({ c189FamilyId: val })}
                placeholder="留空则自动选择默认家庭云"
              />
            </AuthField>
          )}
          <AuthField label="根目录 ID（可选，个人云默认 -11）">
            <Input
              className="cs-mono"
              value={state.c189RootFolderId}
              onChange={(val) => onChange({ c189RootFolderId: val })}
              placeholder="-11"
            />
          </AuthField>
          <AuthField label="分片上传并发数 (1~8)">
            <InputNumber
              min={1}
              max={8}
              value={state.c189UploadConcurrency}
              onChange={(v) => onChange({ c189UploadConcurrency: Number(v) || 3 })}
              style={{ width: '100%' }}
            />
          </AuthField>
          <AuthField
            label="启用秒传 (Rapid Upload)"
            extra={
              <Switch
                size="small"
                checked={state.c189RapidUpload}
                onChange={(checked) => onChange({ c189RapidUpload: checked })}
              />
            }
            hint="相同内容文件免重复上传，显著加速备份"
          >
            {null}
          </AuthField>
        </div>
      </Card>
    </AuthSection>
  );
}

/* ==================== 2. Cloud139 (中国移动云盘 · 新个人云) ==================== */

function Cloud139Fields({ state, onChange, proxyUrl, isEdit, active }: SubDriverProps): JSX.Element {
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<Cloud139VerifyResult | null>(null);
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  stateRef.current = state;
  onChangeRef.current = onChange;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerifyResult(null);
    }
  }, [active]);

  const clearVerify = () => {
    genRef.current += 1;
    setVerifying(false);
    setVerifyResult(null);
  };

  const qr = useQrAuthSession<Cloud139QRStartResult, Cloud139QRPollResult>({
    active: active && state.c139Tab === 'qr',
    pollIntervalMs: 2200,
    defaultExpiresInSec: 300,
    minExpiresInSec: 30,
    initialMessage: '请使用中国移动云盘 App 或微信扫描二维码',
    expiredMessage: '二维码已过期，请点击「刷新二维码」重新获取',
    startErrorMessage: '获取移动云盘扫码二维码失败',
    startSession: () => api.startCloud139QR({ proxy_url: proxyUrl }),
    pollSession: (sid) => api.pollCloud139QR(sid),
    cancelSession: (sid) => api.cancelCloud139QR(sid),
    evaluatePoll: (res) => {
      if (res.status === 'confirmed') {
        return { kind: 'confirmed', message: res.message || '扫码登录成功，Authorization 已自动填充' };
      }
      if (res.status === 'expired') {
        return { kind: 'expired', message: res.message || '二维码已过期，请重新获取' };
      }
      if (res.status === 'error') {
        return { kind: 'error', fatal: true, message: res.message || '扫码登录出错，请重试' };
      }
      return {
        kind: 'continue',
        status: res.status === 'scanned' ? 'scanned' : 'waiting',
        message: res.message || (res.status === 'scanned' ? '已扫码，请在手机上确认' : '请使用中国移动云盘 App 或微信扫描二维码'),
      };
    },
    onConfirmed: (res) => {
      clearVerify();
      onChangeRef.current({
        c139Authorization: res.authorization || '',
        c139TokenExpiresAt: res.token_expires_at || '',
      });
      notify.success(
        res.account
          ? `移动云盘扫码成功（${res.account}），Authorization 已自动填充`
          : '移动云盘扫码登录成功，Authorization 已自动填充',
      );
    },
    onStartError: (_err, msg) => notify.error(msg),
    onPollError: (err) => ({
      status: 'error',
      stop: true,
      message: err instanceof Error ? err.message : '轮询扫码状态失败',
    }),
  });

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const auth = submitted.c139Authorization.trim();
    if (!auth) {
      notify.warning('请先扫码登录或填写移动云盘 Authorization');
      return;
    }
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyCloud139({
        authorization: auth,
        root_folder_id: submitted.c139RootFolderId.trim() || undefined,
        client_type: submitted.c139ClientType,
        remove_way: submitted.c139RemoveWay,
        proxy_url: proxyUrl,
      });
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.authorization) patch.c139Authorization = res.authorization;
      if (res.token_expires_at) patch.c139TokenExpiresAt = res.token_expires_at;
      if (Object.keys(patch).length > 0) onChangeRef.current(patch);
      notify.success('移动云盘凭证校验成功');
    } catch (err) {
      if (!isCurrent(gen)) return;
      setVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '移动云盘校验失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  return (
    <AuthSection>
      <div style={AUTH_FIELD_HEADER_STYLE}>
        <Text size="small" type="tertiary">
          新个人云协议 · 支持 30 天令牌自动续期、秒传、并行分片与断点续传
        </Text>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={verifying}
          disabled={!state.c139Authorization.trim()}
          onClick={() => void handleVerify()}
        >
          校验凭证并查看容量
        </Button>
      </div>

      <Tabs
        type="card"
        activeKey={state.c139Tab}
        onChange={(k) => onChange({ c139Tab: k as 'qr' | 'token' })}
      >
        <TabPane tab="扫码登录（推荐）" itemKey="qr">
          <AuthSection style={{ paddingTop: 10 }}>
            <QrLoginCard
              title="移动云盘扫码登录"
              titleExtra={
                <>
                  {state.c139Authorization.trim() && (
                    <Tag size="small" color="green" type="light">
                      已获取 Authorization
                    </Tag>
                  )}
                  <SavedSecretTag show={isEdit && state.c139HasAuthorization && !state.c139Authorization.trim()}>
                    当前已配置（留空保持不变）
                  </SavedSecretTag>
                </>
              }
              qrImage={qr.session?.qr_code_image}
              qrAlt="移动云盘扫码登录二维码"
              starting={qr.starting}
              status={qr.status}
              message={qr.message}
              remainingSec={qr.remainingSec}
              idleDescription="点击「获取移动云盘扫码二维码」开始登录。切换标签或离开驱动会自动取消会话。"
              scanGuide="打开中国移动云盘 App 或微信扫一扫，扫描左侧二维码并在手机端确认登录。"
              startLabel="获取移动云盘扫码二维码"
              onStart={() => void qr.start()}
              confirmedSlot={
                <Text size="small" type="success">
                  Authorization 令牌已自动填入，可点击上方「校验凭证并查看容量」确认。
                </Text>
              }
            />
          </AuthSection>
        </TabPane>

        <TabPane tab="手动填写 Authorization" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
              label={`Authorization 令牌${isEdit ? '（留空保持不变）' : ''}`}
              required={!isEdit}
              extra={<SavedSecretTag show={isEdit && state.c139HasAuthorization} />}
              hint="打开 yun.139.com 并登录 → 浏览器开发者工具（F12）→ 网络 → 任意个人云接口请求头复制 Authorization；驱动会在剩余不足 15 天时自动续期。"
            >
              <Input
                mode="password"
                className="cs-mono"
                value={state.c139Authorization}
                onChange={(val) => {
                  onChange({ c139Authorization: val });
                  clearVerify();
                }}
                placeholder={
                  isEdit
                    ? '留空保持原有 Authorization'
                    : '粘贴网页请求头中的 Authorization（可带 Basic 前缀或纯 Base64）'
                }
              />
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>

      {verifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              账号 <b>{verifyResult.account || '已验证'}</b>
              {verifyResult.total_space > 0
                ? ` · 已用 ${formatBytes(verifyResult.used_space)} / ${formatBytes(verifyResult.total_space)}`
                : ''}
              {verifyResult.token_expires_at
                ? ` · 令牌有效期至 ${verifyResult.token_expires_at.slice(0, 10)}`
                : ''}
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          <AuthField label="根目录 ID（默认 /）">
            <Input
              className="cs-mono"
              value={state.c139RootFolderId}
              onChange={(val) => onChange({ c139RootFolderId: val })}
              placeholder="/"
            />
          </AuthField>
          <AuthField
            label="分片上传并发数 (1~6)"
            hint=">1 自动启用官方并行分片与 SHA-256 中间态校验"
          >
            <InputNumber
              min={1}
              max={6}
              value={state.c139UploadConcurrency}
              onChange={(v) => onChange({ c139UploadConcurrency: Number(v) || 2 })}
              style={{ width: '100%' }}
            />
          </AuthField>
          <AuthField label="单文件上限模式">
            <RadioGroup
              type="button"
              value={state.c139ClientType}
              onChange={(e) => onChange({ c139ClientType: e.target.value as 'pc' | 'web' })}
            >
              <Radio value="pc">PC 协议 (500GB)</Radio>
              <Radio value="web">网页协议 (50GB)</Radio>
            </RadioGroup>
          </AuthField>
          <AuthField label="删除文件方式">
            <RadioGroup
              type="button"
              value={state.c139RemoveWay}
              onChange={(e) => onChange({ c139RemoveWay: e.target.value as 'trash' | 'delete' })}
            >
              <Radio value="trash">移入回收站</Radio>
              <Radio value="delete">永久删除</Radio>
            </RadioGroup>
          </AuthField>
        </div>
      </Card>
    </AuthSection>
  );
}

/* ==================== 3. Pan115 (115 网盘) ==================== */

function Pan115Fields({ state, onChange, proxyUrl, isEdit, active }: SubDriverProps): JSX.Element {
  const p115CookieMode = state.p115Tab === 'cookie';
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  stateRef.current = state;
  onChangeRef.current = onChange;

  const { result: p115VerifyResult, testing: p115Verifying, run: runPan115Verify } = useConnectivityTest<Pan115VerifyResult>(
    active
      ? JSON.stringify([state.p115Tab, p115CookieMode && state.p115Cookie, state.p115RootFolderId, proxyUrl])
      : null,
  );

  const qr = useQrAuthSession<Pan115QRStartResult, Pan115QRPollResult>({
    active: active && state.p115Tab === 'qr',
    pollIntervalMs: 2200,
    defaultExpiresInSec: 300,
    minExpiresInSec: 30,
    initialMessage: '请使用 115 App 扫描二维码',
    expiredMessage: '二维码已过期，请点击「刷新二维码」重新获取',
    startErrorMessage: '获取 115 扫码二维码失败',
    startSession: () => {
      const cid = stateRef.current.p115ClientId.trim();
      if (!cid) {
        return Promise.reject(new Error('请先填写 115 开放平台 AppID (client_id)'));
      }
      return api.startPan115QR({ client_id: cid, proxy_url: proxyUrl });
    },
    pollSession: (sid) => api.pollPan115QR(sid),
    cancelSession: (sid) => api.cancelPan115QR(sid),
    evaluatePoll: (res) => {
      if (res.status === 'confirmed') {
        return { kind: 'confirmed', message: res.message || '115 开放平台扫码授权成功，Token 已自动填充' };
      }
      if (res.status === 'expired') {
        return { kind: 'expired', message: res.message || '二维码已过期，请重新获取' };
      }
      return {
        kind: 'continue',
        status: res.status === 'scanned' ? 'scanned' : 'waiting',
        message: res.message || (res.status === 'scanned' ? '已扫码，等待手机确认' : '请使用 115 App 扫描二维码'),
      };
    },
    onConfirmed: (res) => {
      onChangeRef.current({
        p115AccessToken: res.access_token || '',
        p115RefreshToken: res.refresh_token || '',
        p115TokenExpiresAt: res.token_expires_at || '',
      });
      notify.success('115 开放平台扫码授权成功，Token 已自动填充');
    },
    onStartError: (_err, msg) => notify.error(msg),
    onPollError: (err) => ({
      status: 'error',
      stop: true,
      message: err instanceof Error ? err.message : '轮询扫码状态失败',
    }),
  });

  const handleStartQR = () => {
    if (!stateRef.current.p115ClientId.trim()) {
      notify.warning('请先填写 115 开放平台 AppID (client_id)');
      return;
    }
    void qr.start();
  };

  const handleVerify = () => {
    const submitted = stateRef.current;
    const cookieMode = submitted.p115Tab === 'cookie';
    return runPan115Verify(
      (signal) =>
        api.verifyPan115(
          {
            login_mode: cookieMode ? 'cookie' : 'open',
            ...(cookieMode
              ? { cookie: submitted.p115Cookie.trim() }
              : {
                  client_id: submitted.p115ClientId.trim() || undefined,
                  access_token: submitted.p115AccessToken.trim() || undefined,
                  refresh_token: submitted.p115RefreshToken.trim() || undefined,
                  token_expires_at: submitted.p115TokenExpiresAt.trim() || undefined,
                }),
            root_folder_id: submitted.p115RootFolderId.trim() || undefined,
            proxy_url: proxyUrl,
          },
          signal,
        ),
      (res) => {
        if (!cookieMode) {
          onChangeRef.current({
            p115AccessToken: res.access_token || stateRef.current.p115AccessToken,
            p115RefreshToken: res.refresh_token || stateRef.current.p115RefreshToken,
            p115TokenExpiresAt: res.token_expires_at || '',
          });
        }
        notify.success('115 网盘校验成功');
      },
      (err) => notify.error(err instanceof Error ? err.message : '115 网盘校验失败'),
    );
  };

  return (
    <AuthSection>
      <div style={AUTH_FIELD_HEADER_STYLE}>
        <Text size="small" type="tertiary">
          {p115CookieMode ? '使用本人 115 账号的 Cookie' : '使用 115 开放平台授权'}
        </Text>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={p115Verifying}
          disabled={p115CookieMode ? !state.p115Cookie.trim() : !state.p115AccessToken.trim() && !state.p115RefreshToken.trim()}
          onClick={() => void handleVerify()}
        >
          {p115CookieMode ? '校验 Cookie 并查看容量' : '校验 Token 并查看容量'}
        </Button>
      </div>

      <Tabs
        type="card"
        activeKey={state.p115Tab}
        onChange={(k) => onChange({ p115Tab: k as DriverAuthState['p115Tab'] })}
      >
        <TabPane tab="个人 Cookie（CK）" itemKey="cookie">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
              label="Cookie（CK）"
              htmlFor="pan115-cookie"
              extra={<SavedSecretTag show={isEdit && state.p115HasCookie} />}
              hint="登录 115 网页版后，从浏览器开发者工具的网络请求头复制 Cookie。需包含 UID、CID、SEID，有 KID 时一并粘贴。"
            >
              <Input
                id="pan115-cookie"
                mode="password"
                className="cs-mono"
                value={state.p115Cookie}
                onChange={(val) => onChange({ p115Cookie: val })}
                placeholder={state.p115HasCookie ? '留空保留已保存的 Cookie' : 'UID=…; CID=…; SEID=…'}
                autoComplete="off"
              />
            </AuthField>
          </AuthSection>
        </TabPane>

        <TabPane tab="115 App 扫码授权（PKCE）" itemKey="qr">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField label="115 开放平台 AppID (client_id)" required>
              <Input
                className="cs-mono"
                value={state.p115ClientId}
                onChange={(val) => onChange({ p115ClientId: val })}
                placeholder="填写 115 开放平台应用的 AppID"
              />
            </AuthField>
            <QrLoginCard
              title="115 开放平台扫码授权"
              qrImage={qr.session?.qr_code_image}
              qrAlt="115 扫码授权二维码"
              starting={qr.starting}
              disabled={p115Verifying}
              status={qr.status}
              message={qr.message}
              remainingSec={qr.remainingSec}
              confirmedLabel="已授权"
              idleDescription="填写上方 AppID 后点击「获取扫码二维码」开始授权。切换标签或离开驱动会自动取消会话。"
              scanGuide="打开 115 App 扫描左侧二维码，并在手机端确认授权。"
              startLabel="获取扫码二维码"
              onStart={handleStartQR}
              confirmedSlot={
                <Text size="small" type="success">
                  开放平台 Token 已自动填入，可点击上方「校验 Token 并查看容量」确认。
                </Text>
              }
            />
          </AuthSection>
        </TabPane>

        <TabPane tab="手动填写 Token" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <div style={AUTH_FIELD_HEADER_STYLE}>
              <Text size="small" type="tertiary">在 OpenList Token 页面选择 115 网盘授权，随后粘贴令牌。</Text>
              <Button
                size="small"
                theme="light"
                icon={<IconExternalOpen />}
                onClick={() => void openExternalUrl(OPENLIST_TOKEN_URL)}
              >
                获取 Token
              </Button>
            </div>
            <AuthField
              label="Refresh Token"
              htmlFor="pan115-refresh-token"
              extra={<SavedSecretTag show={isEdit && state.p115HasRefreshToken} />}
            >
              <Input
                id="pan115-refresh-token"
                mode="password"
                className="cs-mono"
                value={state.p115RefreshToken}
                disabled={p115Verifying}
                onChange={(val) => onChange({ p115RefreshToken: val, p115TokenExpiresAt: '' })}
                placeholder={state.p115HasRefreshToken ? '留空保持原有 Refresh Token' : '粘贴 115 开放平台 Refresh Token'}
              />
            </AuthField>
            <AuthField
              label="Access Token"
              htmlFor="pan115-access-token"
              extra={<SavedSecretTag show={isEdit && state.p115HasAccessToken} />}
              hint="填写至少一种 Token。Refresh Token 可自动续期，仅填 Access Token 时过期后需手动更新。"
            >
              <Input
                id="pan115-access-token"
                mode="password"
                className="cs-mono"
                value={state.p115AccessToken}
                disabled={p115Verifying}
                onChange={(val) => onChange({ p115AccessToken: val, p115TokenExpiresAt: '' })}
                placeholder={state.p115HasAccessToken ? '留空保持原有 Access Token' : '粘贴 115 开放平台 Access Token'}
              />
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>

      {p115VerifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              用户 <b>{p115VerifyResult.user_name || p115VerifyResult.user_id}</b>
              {p115VerifyResult.vip_level ? ` (${p115VerifyResult.vip_level})` : ''}
              {p115VerifyResult.total_space > 0
                ? ` · 已用 ${formatBytes(p115VerifyResult.used_space)} / ${formatBytes(p115VerifyResult.total_space)}`
                : ''}
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          <AuthField label="根目录 CID（默认 0）">
            <Input
              className="cs-mono"
              value={state.p115RootFolderId}
              onChange={(val) => onChange({ p115RootFolderId: val })}
              placeholder="0"
            />
          </AuthField>
          <AuthField label="分片上传并发数 (1~6)">
            <InputNumber
              min={1}
              max={6}
              value={state.p115UploadConcurrency}
              onChange={(v) => onChange({ p115UploadConcurrency: Number(v) || 2 })}
              style={{ width: '100%' }}
            />
          </AuthField>
        </div>
      </Card>
    </AuthSection>
  );
}

/* ==================== 4. AliyunDrive (阿里云盘 OpenAPI) ==================== */

function AliyunDriveFields({ state, onChange, proxyUrl, isEdit, active }: SubDriverProps): JSX.Element {
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<AliyunDriveVerifyResult | null>(null);
  const [aliTab, setAliTab] = useState<'oauth' | 'token'>('oauth');
  const [redirectUri, setRedirectUri] = useState('oob');

  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const redirectUriRef = useRef(redirectUri);
  stateRef.current = state;
  onChangeRef.current = onChange;
  redirectUriRef.current = redirectUri;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerifyResult(null);
    }
  }, [active]);

  const clearVerify = () => {
    genRef.current += 1;
    setVerifying(false);
    setVerifyResult(null);
  };

  const oauth = useOAuthCodeFlow<ProviderOAuthStartResult, ProviderOAuthExchangeResult>({
    active: active && aliTab === 'oauth',
    validateStart: () => {
      if (!stateRef.current.aliClientId.trim() || !stateRef.current.aliClientSecret.trim()) {
        notify.warning('请先填写阿里云盘开放平台的 Client ID 和 Client Secret');
        return false;
      }
      return true;
    },
    startRequest: () =>
      api.startAliyunDriveOAuth({
        client_id: stateRef.current.aliClientId.trim(),
        client_secret: stateRef.current.aliClientSecret.trim(),
        redirect_uri: redirectUriRef.current.trim() || 'oob',
        proxy_url: proxyUrl?.trim() || undefined,
      }),
    exchangeRequest: (session, callbackInput) =>
      api.exchangeAliyunDriveOAuth({
        session_id: session.session_id,
        callback_input: callbackInput,
        proxy_url: proxyUrl?.trim() || undefined,
      }),
    onStarted: () => notify.success('阿里云盘授权链接已生成'),
    onExchanged: (res) => {
      const patch: Partial<DriverAuthState> = {};
      if (res.access_token) patch.aliAccessToken = res.access_token;
      if (res.refresh_token) patch.aliRefreshToken = res.refresh_token;
      if (res.expiry) patch.aliTokenExpiresAt = res.expiry;
      if (Object.keys(patch).length > 0) onChangeRef.current(patch);
      clearVerify();
      notify.success('阿里云盘 Token 已换取并自动填入');
    },
    onStartError: (err) => notify.error(err instanceof Error ? err.message : '生成阿里云盘授权链接失败'),
    onExchangeError: (err) => notify.error(err instanceof Error ? err.message : '换取阿里云盘 Token 失败'),
  });

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyAliyunDrive({
        drive_type: submitted.aliDriveType,
        drive_id: submitted.aliDriveId.trim() || undefined,
        client_id: submitted.aliClientId.trim() || undefined,
        client_secret: submitted.aliClientSecret.trim() || undefined,
        refresh_token: submitted.aliRefreshToken.trim() || undefined,
        access_token: submitted.aliAccessToken.trim() || undefined,
        api_url_address: submitted.aliApiUrlAddress.trim() || undefined,
        root_folder_id: submitted.aliRootFolderId.trim() || undefined,
        remove_way: submitted.aliRemoveWay,
        proxy_url: proxyUrl,
      });
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.drive_id) patch.aliDriveId = res.drive_id;
      if (res.credentials?.access_token) patch.aliAccessToken = res.credentials.access_token;
      if (res.credentials?.refresh_token) patch.aliRefreshToken = res.credentials.refresh_token;
      if (res.credentials?.token_expires_at) patch.aliTokenExpiresAt = res.credentials.token_expires_at;
      if (Object.keys(patch).length > 0) onChangeRef.current(patch);
      notify.success('阿里云盘 OpenAPI 校验成功');
    } catch (err) {
      if (!isCurrent(gen)) return;
      setVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '阿里云盘校验失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  return (
    <AuthSection>
      <AuthField
        label="网盘空间"
        extra={
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={verifying}
            disabled={!state.aliRefreshToken.trim() && !state.aliAccessToken.trim()}
            onClick={() => void handleVerify()}
          >
            校验 Token 并发现 Drive ID
          </Button>
        }
      >
        <RadioGroup
          type="button"
          value={state.aliDriveType}
          onChange={(e) => {
            onChange({ aliDriveType: e.target.value as 'resource' | 'backup' | 'default', aliDriveId: '' });
            clearVerify();
          }}
        >
          <Radio value="resource">资源库（推荐）</Radio>
          <Radio value="backup">备份盘</Radio>
          <Radio value="default">默认盘</Radio>
        </RadioGroup>
      </AuthField>

      <div className="cs-grid-2">
        <AuthField label={`Client ID${aliTab === 'oauth' ? '' : '（可选）'}`} required={aliTab === 'oauth'}>
          <Input
            className="cs-mono"
            value={state.aliClientId}
            onChange={(val) => {
              onChange({ aliClientId: val });
              oauth.reset();
            }}
            placeholder={aliTab === 'oauth' ? '开放平台应用 Client ID' : '使用在线刷新服务时可留空'}
          />
        </AuthField>
        <AuthField
          label={`Client Secret${aliTab === 'oauth' ? '' : '（可选）'}`}
          required={aliTab === 'oauth'}
          extra={<SavedSecretTag show={isEdit && state.aliHasClientSecret} />}
        >
          <Input
            mode="password"
            className="cs-mono"
            value={state.aliClientSecret}
            onChange={(val) => {
              onChange({ aliClientSecret: val });
              oauth.reset();
            }}
            placeholder={isEdit ? '留空保持不变' : '开放平台应用密钥'}
          />
        </AuthField>
      </div>

      <Tabs
        type="card"
        activeKey={aliTab}
        onChange={(key) => setAliTab(key as 'oauth' | 'token')}
      >
        <TabPane tab="阿里云盘网页授权（推荐）" itemKey="oauth">
          <OAuthCodeFlowPanel
            banner="在阿里云盘开放平台创建应用，填写同一应用的 Client ID / Client Secret。默认使用 oob：授权页会直接显示授权码，粘贴回下方即可；也可填写应用后台配置的回调地址。"
            redirectUri={redirectUri}
            onRedirectUriChange={(value) => {
              setRedirectUri(value);
              oauth.reset();
            }}
            session={oauth.session}
            starting={oauth.starting}
            exchanging={oauth.exchanging}
            callbackInput={oauth.callbackInput}
            onCallbackInputChange={oauth.setCallbackInput}
            authorized={oauth.authorized}
            expiry={oauth.expiry}
            startLabel="生成阿里云盘授权链接"
            onStart={() => void oauth.start()}
            onExchange={() => void oauth.exchange()}
          />
        </TabPane>

        <TabPane tab="手动 Token / 在线刷新" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
              label="Refresh Token"
              required
              extra={<SavedSecretTag show={isEdit && state.aliHasRefreshToken} />}
              hint="使用上方网页授权后会自动填入；也可粘贴自行获取的 Refresh Token。"
            >
              <Input
                mode="password"
                className="cs-mono"
                value={state.aliRefreshToken}
                onChange={(val) => {
                  onChange({ aliRefreshToken: val });
                  clearVerify();
                }}
                placeholder={isEdit ? '留空保持原有 Refresh Token' : '阿里云盘 OpenAPI Refresh Token'}
              />
            </AuthField>
            <AuthField
              label="在线 Token 刷新地址"
              hint="使用上面的 Client ID / Client Secret 时留空即可；仅使用在线刷新服务时填写。"
            >
              <Input
                className="cs-mono"
                value={state.aliApiUrlAddress}
                onChange={(val) => onChange({ aliApiUrlAddress: val })}
                placeholder="https://api.oplist.org/alicloud/renewapi"
              />
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>

      {verifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              账号 <b>{verifyResult.nick_name || verifyResult.user_name || verifyResult.user_id}</b>
              {' · '}Drive ID: <Text code size="small">{verifyResult.drive_id}</Text>
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          <AuthField label="根目录 File ID（默认 root）">
            <Input
              className="cs-mono"
              value={state.aliRootFolderId}
              onChange={(val) => onChange({ aliRootFolderId: val })}
              placeholder="root"
            />
          </AuthField>
          <AuthField label="删除方式">
            <RadioGroup
              type="button"
              value={state.aliRemoveWay}
              onChange={(e) => onChange({ aliRemoveWay: e.target.value as 'trash' | 'delete' })}
            >
              <Radio value="trash">移入回收站</Radio>
              <Radio value="delete">彻底删除</Radio>
            </RadioGroup>
          </AuthField>
          <div style={AUTH_FIELD_HEADER_STYLE}>
            <label style={AUTH_LABEL_STYLE}>启用秒传 (SHA1 + proof_code)</label>
            <Switch
              size="small"
              checked={state.aliRapidUpload}
              onChange={(checked) => onChange({ aliRapidUpload: checked })}
            />
          </div>
          <AuthField label="分片上传并发数 (1~6)">
            <InputNumber
              min={1}
              max={6}
              value={state.aliUploadConcurrency}
              onChange={(v) => onChange({ aliUploadConcurrency: Number(v) || 2 })}
              style={{ width: '100%' }}
            />
          </AuthField>
        </div>
      </Card>
    </AuthSection>
  );
}

/* ==================== 5. BaiduPan (百度网盘 OpenAPI) ==================== */

function BaiduPanFields({ state, onChange, proxyUrl, isEdit, active }: SubDriverProps): JSX.Element {
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<BaiduPanVerifyResult | null>(null);
  const [baiduTab, setBaiduTab] = useState<'oauth' | 'token'>('oauth');
  const [redirectUri, setRedirectUri] = useState('oob');

  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const redirectUriRef = useRef(redirectUri);
  stateRef.current = state;
  onChangeRef.current = onChange;
  redirectUriRef.current = redirectUri;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerifyResult(null);
    }
  }, [active]);

  const clearVerify = () => {
    genRef.current += 1;
    setVerifying(false);
    setVerifyResult(null);
  };

  const oauth = useOAuthCodeFlow<ProviderOAuthStartResult, ProviderOAuthExchangeResult>({
    active: active && baiduTab === 'oauth',
    validateStart: () => {
      if (!stateRef.current.baiduClientId.trim() || !stateRef.current.baiduClientSecret.trim()) {
        notify.warning('请先填写百度网盘开放平台的 AppKey 和 SecretKey');
        return false;
      }
      return true;
    },
    startRequest: () =>
      api.startBaiduPanOAuth({
        client_id: stateRef.current.baiduClientId.trim(),
        client_secret: stateRef.current.baiduClientSecret.trim(),
        redirect_uri: redirectUriRef.current.trim() || 'oob',
        proxy_url: proxyUrl?.trim() || undefined,
      }),
    exchangeRequest: (session, callbackInput) =>
      api.exchangeBaiduPanOAuth({
        session_id: session.session_id,
        callback_input: callbackInput,
        proxy_url: proxyUrl?.trim() || undefined,
      }),
    onStarted: () => notify.success('百度网盘授权链接已生成'),
    onExchanged: (res) => {
      const patch: Partial<DriverAuthState> = { baiduTokenExpiresAt: res.expiry ?? '' };
      if (res.access_token) patch.baiduAccessToken = res.access_token;
      if (res.refresh_token) patch.baiduRefreshToken = res.refresh_token;
      onChangeRef.current(patch);
      clearVerify();
      notify.success('百度网盘 Token 已换取并自动填入');
    },
    onStartError: (err) => notify.error(err instanceof Error ? err.message : '生成百度网盘授权链接失败'),
    onExchangeError: (err) => notify.error(err instanceof Error ? err.message : '换取百度网盘 Token 失败'),
  });

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyBaiduPan({
        client_id: submitted.baiduClientId.trim() || undefined,
        client_secret: submitted.baiduClientSecret.trim() || undefined,
        refresh_token: submitted.baiduRefreshToken.trim() || undefined,
        access_token: submitted.baiduAccessToken.trim() || undefined,
        api_url_address: submitted.baiduApiUrlAddress.trim() || undefined,
        root_path: submitted.baiduRootPath.trim() || undefined,
        download_api: submitted.baiduDownloadApi,
        proxy_url: proxyUrl,
      });
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      const patch: Partial<DriverAuthState> = { baiduTokenExpiresAt: res.token_expires_at ?? '' };
      if (res.access_token) patch.baiduAccessToken = res.access_token;
      if (res.refresh_token) patch.baiduRefreshToken = res.refresh_token;
      onChangeRef.current(patch);
      notify.success('百度网盘开放平台校验成功');
    } catch (err) {
      if (!isCurrent(gen)) return;
      setVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '百度网盘校验失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  const vipLabel = (vip: number) => (vip === 2 ? 'SVIP' : vip === 1 ? 'VIP' : '普通用户');

  return (
    <AuthSection>
      <div style={AUTH_FIELD_HEADER_STYLE}>
        <label style={AUTH_LABEL_STYLE}>百度网盘开放平台 (xpan OpenAPI)</label>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={verifying}
          disabled={!state.baiduRefreshToken.trim() && !state.baiduAccessToken.trim()}
          onClick={() => void handleVerify()}
        >
          校验 Token 并查看账号
        </Button>
      </div>

      <div className="cs-grid-2">
        <AuthField label={`AppKey / Client ID${baiduTab === 'oauth' ? '' : '（可选）'}`} required={baiduTab === 'oauth'}>
          <Input
            className="cs-mono"
            value={state.baiduClientId}
            onChange={(val) => {
              onChange({ baiduClientId: val });
              oauth.reset();
            }}
            placeholder={baiduTab === 'oauth' ? '百度开放平台应用 AppKey' : '使用在线刷新服务时可留空'}
          />
        </AuthField>
        <AuthField
          label={`SecretKey / Client Secret${baiduTab === 'oauth' ? '' : '（可选）'}`}
          required={baiduTab === 'oauth'}
          extra={<SavedSecretTag show={isEdit && state.baiduHasClientSecret} />}
        >
          <Input
            mode="password"
            className="cs-mono"
            value={state.baiduClientSecret}
            onChange={(val) => {
              onChange({ baiduClientSecret: val });
              oauth.reset();
            }}
            placeholder={isEdit ? '留空保持不变' : '百度开放平台应用 SecretKey'}
          />
        </AuthField>
      </div>

      <Tabs
        type="card"
        activeKey={baiduTab}
        onChange={(key) => setBaiduTab(key as 'oauth' | 'token')}
      >
        <TabPane tab="百度网盘网页授权（推荐）" itemKey="oauth">
          <OAuthCodeFlowPanel
            banner="在百度网盘开放平台创建应用，填写同一应用的 AppKey / SecretKey。默认使用 oob：授权页会直接显示授权码，粘贴回下方即可；也可填写应用后台配置的回调地址。"
            redirectUri={redirectUri}
            onRedirectUriChange={(value) => {
              setRedirectUri(value);
              oauth.reset();
            }}
            session={oauth.session}
            starting={oauth.starting}
            exchanging={oauth.exchanging}
            callbackInput={oauth.callbackInput}
            onCallbackInputChange={oauth.setCallbackInput}
            authorized={oauth.authorized}
            expiry={oauth.expiry}
            startLabel="生成百度网盘授权链接"
            onStart={() => void oauth.start()}
            onExchange={() => void oauth.exchange()}
          />
        </TabPane>

        <TabPane tab="手动 Token / 在线刷新" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
              label="Refresh Token"
              required
              extra={<SavedSecretTag show={isEdit && state.baiduHasRefreshToken} />}
              hint={
                <span style={AUTH_HINT_STYLE}>
                  使用上方网页授权后会自动填入；也可粘贴自行获取的 Refresh Token。Token 与 AppKey/SecretKey 必须来自同一个百度应用。
                </span>
              }
            >
              <Input
                mode="password"
                className="cs-mono"
                value={state.baiduRefreshToken}
                onChange={(val) => {
                  onChange({ baiduRefreshToken: val, baiduAccessToken: '', baiduTokenExpiresAt: '' });
                  clearVerify();
                }}
                placeholder={isEdit ? '留空保持原有 Refresh Token' : '百度网盘开放平台 OAuth Refresh Token'}
              />
            </AuthField>
            <AuthField
              label="在线 Token 刷新地址"
              hint="使用上面的 AppKey / SecretKey 时留空即可；仅使用在线刷新服务时填写。"
            >
              <Input
                className="cs-mono"
                value={state.baiduApiUrlAddress}
                onChange={(val) => onChange({ baiduApiUrlAddress: val })}
                placeholder="https://api.oplist.org/baiduyun/renewapi"
              />
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>

      {verifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              账号 <b>{verifyResult.netdisk_name || verifyResult.baidu_name}</b>
              {' · '}
              {vipLabel(verifyResult.vip_type)}
              {' · '}根目录 <Text code size="small">{verifyResult.root_path || '/'}</Text>
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          <AuthField label="同步根路径（默认 /，应用目录如 /apps/xxx）">
            <Input
              className="cs-mono"
              value={state.baiduRootPath}
              onChange={(val) => onChange({ baiduRootPath: val })}
              placeholder="/"
            />
          </AuthField>
          <AuthField label="下载接口模式">
            <RadioGroup
              type="button"
              value={state.baiduDownloadApi}
              onChange={(e) => onChange({ baiduDownloadApi: e.target.value as 'official' | 'crack' })}
            >
              <Radio value="official">官方接口</Radio>
              <Radio value="crack">直链模式</Radio>
            </RadioGroup>
          </AuthField>
          <AuthField label="分片上传并发数 (1~8)">
            <InputNumber
              min={1}
              max={8}
              value={state.baiduUploadConcurrency}
              onChange={(v) => onChange({ baiduUploadConcurrency: Number(v) || 3 })}
              style={{ width: '100%' }}
            />
          </AuthField>
          {state.baiduDownloadApi === 'crack' && (
            <AuthField label="自定义下载 User-Agent">
              <Input
                className="cs-mono"
                value={state.baiduCustomCrackUa}
                onChange={(val) => onChange({ baiduCustomCrackUa: val })}
                placeholder="netdisk"
              />
            </AuthField>
          )}
        </div>
      </Card>
    </AuthSection>
  );
}

export default function CloudDriversAuthFields({
  driver,
  state,
  onChange,
  proxyUrl,
  isEdit = false,
  active = true,
}: CloudDriversAuthFieldsProps): JSX.Element {
  if (driver === 'cloud189') {
    return (
      <Cloud189Fields key="cloud189" state={state} onChange={onChange} proxyUrl={proxyUrl} isEdit={isEdit} active={active} />
    );
  }
  if (driver === 'cloud139') {
    return (
      <Cloud139Fields key="cloud139" state={state} onChange={onChange} proxyUrl={proxyUrl} isEdit={isEdit} active={active} />
    );
  }
  if (driver === 'pan115') {
    return (
      <Pan115Fields key="pan115" state={state} onChange={onChange} proxyUrl={proxyUrl} isEdit={isEdit} active={active} />
    );
  }
  if (driver === 'aliyundrive') {
    return (
      <AliyunDriveFields key="aliyundrive" state={state} onChange={onChange} proxyUrl={proxyUrl} isEdit={isEdit} active={active} />
    );
  }
  return (
    <BaiduPanFields key="baidupan" state={state} onChange={onChange} proxyUrl={proxyUrl} isEdit={isEdit} active={active} />
  );
}
