import { useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  Space,
  Switch,
  TabPane,
  Tabs,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconCopy,
  IconExternalOpen,
  IconLink,
  IconRefresh,
  IconSync,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type AliyunDriveVerifyResult,
  type BaiduPanVerifyResult,
  type Cloud139QRStartResult,
  type Cloud139VerifyResult,
  type Cloud189VerifyResult,
  type Pan115QRStartResult,
  type Pan115VerifyResult,
  type ProviderOAuthStartResult,
} from '../../lib/api';
import { formatBytes } from '../../lib/format';
import { notify } from '../../lib/notify';
import { copyText } from '../../lib/clipboard';
import { openExternalUrl } from '../../lib/fnosSdk';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import type { DriverAuthState } from './CreateConnectionWizard';

const { Text } = Typography;
const OPENLIST_TOKEN_URL = 'https://api.oplist.org/';

const SECTION_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

const FIELD_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
};

const FIELD_HEADER_STYLE: React.CSSProperties = {
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'space-between',
  gap: 8,
  flexWrap: 'wrap',
};

const LABEL_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
  display: 'inline-flex',
  alignItems: 'center',
  gap: 6,
};

const HINT_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

interface CloudOAuthPanelProps {
  label: string;
  hint: string;
  redirectUri: string;
  onRedirectUriChange: (value: string) => void;
  session: ProviderOAuthStartResult | null;
  starting: boolean;
  exchanging: boolean;
  callbackInput: string;
  onCallbackInputChange: (value: string) => void;
  authorized: boolean;
  onStart: () => void;
  onExchange: () => void;
}

function CloudOAuthPanel({
  label,
  hint,
  redirectUri,
  onRedirectUriChange,
  session,
  starting,
  exchanging,
  callbackInput,
  onCallbackInputChange,
  authorized,
  onStart,
  onExchange,
}: CloudOAuthPanelProps): JSX.Element {
  return (
    <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
      <Banner type="info" closeIcon={null} description={hint} />
      <div style={FIELD_STYLE}>
        <label style={LABEL_STYLE}>回调地址 (redirect_uri)</label>
        <Input
          className="cs-mono"
          value={redirectUri}
          onChange={onRedirectUriChange}
          placeholder="oob（授权页直接显示 code），或应用后台配置的回调 URL"
        />
        <span style={HINT_STYLE}>
          默认使用 `oob`：授权页会直接显示授权码，粘贴到下方即可。若应用后台要求固定回调地址，请填写该地址。
        </span>
      </div>
      <Space wrap spacing={8}>
        <Button
          size="small"
          type={session?.auth_url ? 'tertiary' : 'primary'}
          theme={session?.auth_url ? 'light' : 'solid'}
          icon={session?.auth_url ? <IconRefresh /> : <IconLink />}
          loading={starting}
          onClick={onStart}
        >
          {session?.auth_url ? '重新生成授权链接' : `生成${label}授权链接`}
        </Button>
        {session?.auth_url && (
          <>
            <Button
              size="small"
              type="primary"
              theme="solid"
              icon={<IconExternalOpen />}
              onClick={() => void openExternalUrl(session.auth_url)}
            >
              打开授权页
            </Button>
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconCopy />}
              onClick={async () => {
                const ok = await copyText(session.auth_url);
                if (ok) {
                  notify.success('授权链接已复制');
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
      {session && (
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>粘贴授权码或回调 URL</label>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <Input
              style={{ flex: 1 }}
              className="cs-mono"
              value={callbackInput}
              onChange={onCallbackInputChange}
              placeholder="授权码，或 https://.../?code=...&state=..."
            />
            <Button
              type="primary"
              theme="solid"
              loading={exchanging}
              disabled={!callbackInput.trim()}
              onClick={onExchange}
            >
              换取 Token
            </Button>
          </div>
        </div>
      )}
      {authorized && (
        <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
          Token 已换取并自动填入
        </Tag>
      )}
    </div>
  );
}

export interface CloudDriversAuthFieldsProps {
  driver: 'cloud189' | 'cloud139' | 'pan115' | 'aliyundrive' | 'baidupan';
  state: DriverAuthState;
  onChange: (patch: Partial<DriverAuthState>) => void;
  proxyUrl?: string;
  isEdit?: boolean;
  active?: boolean;
}

export default function CloudDriversAuthFields({
  driver,
  state,
  onChange,
  proxyUrl,
  isEdit = false,
  active = true,
}: CloudDriversAuthFieldsProps): JSX.Element {
  const onChangeRef = useRef(onChange);
  onChangeRef.current = onChange;

  // Cloud189 verify state
  const [c189Verifying, setC189Verifying] = useState(false);
  const [c189VerifyResult, setC189VerifyResult] = useState<Cloud189VerifyResult | null>(null);

  // Cloud139 verify + QR state
  const [c139Verifying, setC139Verifying] = useState(false);
  const [c139VerifyResult, setC139VerifyResult] = useState<Cloud139VerifyResult | null>(null);
  const [c139QrSession, setC139QrSession] = useState<Cloud139QRStartResult | null>(null);
  const [c139QrStarting, setC139QrStarting] = useState(false);
  const [c139QrStatus, setC139QrStatus] = useState<'idle' | 'waiting' | 'scanned' | 'confirmed' | 'expired' | 'error'>('idle');
  const [c139QrMessage, setC139QrMessage] = useState('');
  const [c139QrRemain, setC139QrRemain] = useState(0);
  const c139SidRef = useRef<string | null>(null);

  // Pan115 verify + QR state
  const p115CookieMode = state.p115Tab === 'cookie';
  const { result: p115VerifyResult, testing: p115Verifying, run: runPan115Verify } = useConnectivityTest<Pan115VerifyResult>(
    active && driver === 'pan115'
      ? JSON.stringify([state.p115Tab, p115CookieMode && state.p115Cookie, state.p115RootFolderId, proxyUrl])
      : null,
  );
  const [p115QrSession, setP115QrSession] = useState<Pan115QRStartResult | null>(null);
  const [p115QrStarting, setP115QrStarting] = useState(false);
  const [p115QrStatus, setP115QrStatus] = useState<'idle' | 'waiting' | 'scanned' | 'confirmed' | 'expired' | 'error'>('idle');
  const [p115QrMessage, setP115QrMessage] = useState('');
  const [p115QrRemain, setP115QrRemain] = useState(0);
  const p115SidRef = useRef<string | null>(null);
  const p115QrActive = active && driver === 'pan115' && state.p115Tab === 'qr';
  const p115QrActiveRef = useRef(p115QrActive);
  p115QrActiveRef.current = p115QrActive;

  // AliyunDrive verify state
  const [aliVerifying, setAliVerifying] = useState(false);
  const [aliVerifyResult, setAliVerifyResult] = useState<AliyunDriveVerifyResult | null>(null);

  // BaiduPan verify state
  const [baiduVerifying, setBaiduVerifying] = useState(false);
  const [baiduVerifyResult, setBaiduVerifyResult] = useState<BaiduPanVerifyResult | null>(null);

  // AliyunDrive OAuth state
  const [aliTab, setAliTab] = useState<'oauth' | 'token'>('oauth');
  const [aliRedirectUri, setAliRedirectUri] = useState('oob');
  const [aliOAuthSession, setAliOAuthSession] = useState<ProviderOAuthStartResult | null>(null);
  const [aliOAuthStarting, setAliOAuthStarting] = useState(false);
  const [aliOAuthExchanging, setAliOAuthExchanging] = useState(false);
  const [aliOAuthCallback, setAliOAuthCallback] = useState('');
  const [aliOAuthAuthorized, setAliOAuthAuthorized] = useState(false);

  // BaiduPan OAuth state
  const [baiduTab, setBaiduTab] = useState<'oauth' | 'token'>('oauth');
  const [baiduRedirectUri, setBaiduRedirectUri] = useState('oob');
  const [baiduOAuthSession, setBaiduOAuthSession] = useState<ProviderOAuthStartResult | null>(null);
  const [baiduOAuthStarting, setBaiduOAuthStarting] = useState(false);
  const [baiduOAuthExchanging, setBaiduOAuthExchanging] = useState(false);
  const [baiduOAuthCallback, setBaiduOAuthCallback] = useState('');
  const [baiduOAuthAuthorized, setBaiduOAuthAuthorized] = useState(false);

  useEffect(() => {
    setAliTab('oauth');
    setAliRedirectUri('oob');
    setAliOAuthSession(null);
    setAliOAuthCallback('');
    setAliOAuthAuthorized(false);
    setAliOAuthStarting(false);
    setAliOAuthExchanging(false);
    setBaiduTab('oauth');
    setBaiduRedirectUri('oob');
    setBaiduOAuthSession(null);
    setBaiduOAuthCallback('');
    setBaiduOAuthAuthorized(false);
    setBaiduOAuthStarting(false);
    setBaiduOAuthExchanging(false);
  }, [driver]);

  // Cancel any active QR sessions when unmounting
  useEffect(() => {
    return () => {
      p115QrActiveRef.current = false;
      if (p115SidRef.current) {
        void api.cancelPan115QR(p115SidRef.current).catch(() => {});
        p115SidRef.current = null;
      }
      if (c139SidRef.current) {
        void api.cancelCloud139QR(c139SidRef.current).catch(() => {});
        c139SidRef.current = null;
      }
    };
  }, []);

  useEffect(() => {
    if (p115QrActive || !p115SidRef.current) return;
    void api.cancelPan115QR(p115SidRef.current).catch(() => {});
    p115SidRef.current = null;
    setP115QrSession(null);
    setP115QrStatus('idle');
  }, [p115QrActive]);

  // Poll Cloud139 QR status while waiting/scanned
  useEffect(() => {
    if (!active || driver !== 'cloud139' || !c139QrSession) return;
    if (c139QrStatus !== 'waiting' && c139QrStatus !== 'scanned') return;

    let cancelled = false;
    const sid = c139QrSession.session_id;

    const timer = window.setInterval(async () => {
      try {
        const res = await api.pollCloud139QR(sid);
        if (cancelled) return;
        setC139QrStatus(res.status);
        setC139QrMessage(res.message || '');
        if (res.status === 'confirmed') {
          c139SidRef.current = null;
          onChangeRef.current({
            c139Authorization: res.authorization || '',
            c139TokenExpiresAt: res.token_expires_at || '',
          });
          notify.success(
            res.account
              ? `移动云盘扫码成功（${res.account}），Authorization 已自动填充`
              : '移动云盘扫码登录成功，Authorization 已自动填充',
          );
        } else if (res.status === 'expired' || res.status === 'error') {
          c139SidRef.current = null;
        }
      } catch (err) {
        if (cancelled) return;
        setC139QrStatus('error');
        setC139QrMessage(err instanceof Error ? err.message : '轮询扫码状态失败');
      }
    }, 2200);

    const countdown = window.setInterval(() => {
      setC139QrRemain((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);

    return () => {
      cancelled = true;
      window.clearInterval(timer);
      window.clearInterval(countdown);
    };
  }, [active, driver, c139QrSession, c139QrStatus]);

  // Poll 115 QR status while waiting/scanned
  useEffect(() => {
    if (!p115QrActive || !p115QrSession) return;
    if (p115QrStatus !== 'waiting' && p115QrStatus !== 'scanned') return;

    let cancelled = false;
    const sid = p115QrSession.session_id;

    const timer = window.setInterval(async () => {
      try {
        const res = await api.pollPan115QR(sid);
        if (cancelled || !p115QrActiveRef.current) return;
        setP115QrStatus(res.status);
        setP115QrMessage(res.message || '');
        if (res.status === 'confirmed') {
          p115SidRef.current = null;
          onChangeRef.current({
            p115AccessToken: res.access_token || '',
            p115RefreshToken: res.refresh_token || '',
            p115TokenExpiresAt: res.token_expires_at || '',
          });
          notify.success('115 开放平台扫码授权成功，Token 已自动填充');
        } else if (res.status === 'expired') {
          p115SidRef.current = null;
        }
      } catch (err) {
        if (cancelled) return;
        setP115QrStatus('error');
        setP115QrMessage(err instanceof Error ? err.message : '轮询扫码状态失败');
      }
    }, 2200);

    const countdown = window.setInterval(() => {
      setP115QrRemain((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);

    return () => {
      cancelled = true;
      window.clearInterval(timer);
      window.clearInterval(countdown);
    };
  }, [p115QrActive, p115QrSession, p115QrStatus]);

  const handleStartCloud139QR = async () => {
    if (c139SidRef.current) {
      void api.cancelCloud139QR(c139SidRef.current).catch(() => {});
      c139SidRef.current = null;
    }
    setC139QrStarting(true);
    setC139QrMessage('');
    try {
      const res = await api.startCloud139QR({ proxy_url: proxyUrl });
      c139SidRef.current = res.session_id;
      setC139QrSession(res);
      setC139QrStatus('waiting');
      setC139QrRemain(res.expires_in || 300);
      setC139QrMessage('请使用中国移动云盘 App 或微信扫描二维码');
    } catch (err) {
      setC139QrStatus('error');
      setC139QrMessage(err instanceof Error ? err.message : '生成二维码失败');
      notify.error(err instanceof Error ? err.message : '获取移动云盘扫码二维码失败');
    } finally {
      setC139QrStarting(false);
    }
  };

  const handleVerifyCloud139 = async () => {
    const auth = state.c139Authorization.trim();
    if (!auth) {
      notify.warning('请先扫码登录或填写移动云盘 Authorization');
      return;
    }
    setC139Verifying(true);
    try {
      const res = await api.verifyCloud139({
        authorization: auth,
        root_folder_id: state.c139RootFolderId.trim() || undefined,
        client_type: state.c139ClientType,
        remove_way: state.c139RemoveWay,
        proxy_url: proxyUrl,
      });
      setC139VerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.authorization) patch.c139Authorization = res.authorization;
      if (res.token_expires_at) patch.c139TokenExpiresAt = res.token_expires_at;
      if (Object.keys(patch).length > 0) onChange(patch);
      notify.success('移动云盘凭证校验成功');
    } catch (err) {
      setC139VerifyResult(null);
      notify.error(err instanceof Error ? err.message : '移动云盘校验失败');
    } finally {
      setC139Verifying(false);
    }
  };

  const handleStartPan115QR = async () => {
    const cid = state.p115ClientId.trim();
    if (!cid) {
      notify.warning('请先填写 115 开放平台 AppID (client_id)');
      return;
    }
    if (p115SidRef.current) {
      void api.cancelPan115QR(p115SidRef.current).catch(() => {});
      p115SidRef.current = null;
    }
    setP115QrStarting(true);
    setP115QrMessage('');
    try {
      const res = await api.startPan115QR({ client_id: cid, proxy_url: proxyUrl });
      if (!p115QrActiveRef.current) {
        void api.cancelPan115QR(res.session_id).catch(() => {});
        return;
      }
      p115SidRef.current = res.session_id;
      setP115QrSession(res);
      setP115QrStatus('waiting');
      setP115QrRemain(res.expires_in || 300);
      setP115QrMessage('请使用 115 App 扫描二维码');
    } catch (err) {
      setP115QrStatus('error');
      setP115QrMessage(err instanceof Error ? err.message : '生成二维码失败');
      notify.error(err instanceof Error ? err.message : '获取 115 扫码二维码失败');
    } finally {
      setP115QrStarting(false);
    }
  };

  const handleVerifyCloud189 = async () => {
    setC189Verifying(true);
    try {
      const res = await api.verifyCloud189({
        username: state.c189Username.trim() || undefined,
        password: state.c189Password || undefined,
        sms_code: state.c189SmsCode.trim() || undefined,
        access_token: state.c189AccessToken.trim() || undefined,
        refresh_token: state.c189RefreshToken.trim() || undefined,
        session_key: state.c189SessionKey.trim() || undefined,
        session_secret: state.c189SessionSecret.trim() || undefined,
        device_id: state.c189DeviceId.trim() || undefined,
        user_finger: state.c189UserFinger.trim() || undefined,
        type: state.c189Type,
        family_id: state.c189FamilyId.trim() || undefined,
        root_folder_id: state.c189RootFolderId.trim() || undefined,
        proxy_url: proxyUrl,
      });
      setC189VerifyResult(res);
      if (res.credentials) {
        const patch: Partial<DriverAuthState> = {};
        if (res.credentials.access_token) patch.c189AccessToken = res.credentials.access_token;
        if (res.credentials.refresh_token) patch.c189RefreshToken = res.credentials.refresh_token;
        if (res.credentials.device_id) patch.c189DeviceId = res.credentials.device_id;
        if (res.credentials.session_key) patch.c189SessionKey = res.credentials.session_key;
        if (res.credentials.session_secret) patch.c189SessionSecret = res.credentials.session_secret;
        if (res.credentials.user_finger) patch.c189UserFinger = res.credentials.user_finger;
        if (res.family_id && !state.c189FamilyId.trim()) patch.c189FamilyId = res.family_id;
        if (Object.keys(patch).length > 0) onChange(patch);
      }
      notify.success('天翼云盘凭证校验成功');
    } catch (err) {
      setC189VerifyResult(null);
      notify.error(err instanceof Error ? err.message : '天翼云盘校验失败');
    } finally {
      setC189Verifying(false);
    }
  };

  const handleVerifyPan115 = () => runPan115Verify(
    (signal) => api.verifyPan115({
      login_mode: p115CookieMode ? 'cookie' : 'open',
      ...(p115CookieMode ? { cookie: state.p115Cookie.trim() } : {
        client_id: state.p115ClientId.trim() || undefined,
        client_secret: state.p115ClientSecret.trim() || undefined,
        access_token: state.p115AccessToken.trim() || undefined,
        refresh_token: state.p115RefreshToken.trim() || undefined,
        token_expires_at: state.p115TokenExpiresAt.trim() || undefined,
      }),
      root_folder_id: state.p115RootFolderId.trim() || undefined,
      proxy_url: proxyUrl,
    }, signal),
    (res) => {
      if (!p115CookieMode) {
        onChangeRef.current({
          p115AccessToken: res.access_token || state.p115AccessToken,
          p115RefreshToken: res.refresh_token || state.p115RefreshToken,
          p115TokenExpiresAt: res.token_expires_at || '',
        });
      }
      notify.success('115 网盘校验成功');
    },
    (err) => notify.error(err instanceof Error ? err.message : '115 网盘校验失败'),
  );

  const handleVerifyAliyunDrive = async () => {
    setAliVerifying(true);
    try {
      const res = await api.verifyAliyunDrive({
        drive_type: state.aliDriveType,
        drive_id: state.aliDriveId.trim() || undefined,
        client_id: state.aliClientId.trim() || undefined,
        client_secret: state.aliClientSecret.trim() || undefined,
        refresh_token: state.aliRefreshToken.trim() || undefined,
        access_token: state.aliAccessToken.trim() || undefined,
        api_url_address: state.aliApiUrlAddress.trim() || undefined,
        root_folder_id: state.aliRootFolderId.trim() || undefined,
        remove_way: state.aliRemoveWay,
        proxy_url: proxyUrl,
      });
      setAliVerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.drive_id) patch.aliDriveId = res.drive_id;
      if (res.credentials?.access_token) patch.aliAccessToken = res.credentials.access_token;
      if (res.credentials?.refresh_token) patch.aliRefreshToken = res.credentials.refresh_token;
      if (res.credentials?.token_expires_at) patch.aliTokenExpiresAt = res.credentials.token_expires_at;
      if (Object.keys(patch).length > 0) onChange(patch);
      notify.success('阿里云盘 OpenAPI 校验成功');
    } catch (err) {
      setAliVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '阿里云盘校验失败');
    } finally {
      setAliVerifying(false);
    }
  };

  const handleVerifyBaiduPan = async () => {
    setBaiduVerifying(true);
    try {
      const res = await api.verifyBaiduPan({
        client_id: state.baiduClientId.trim() || undefined,
        client_secret: state.baiduClientSecret.trim() || undefined,
        refresh_token: state.baiduRefreshToken.trim() || undefined,
        access_token: state.baiduAccessToken.trim() || undefined,
        api_url_address: state.baiduApiUrlAddress.trim() || undefined,
        root_path: state.baiduRootPath.trim() || undefined,
        download_api: state.baiduDownloadApi,
        proxy_url: proxyUrl,
      });
      setBaiduVerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.access_token) patch.baiduAccessToken = res.access_token;
      if (res.refresh_token) patch.baiduRefreshToken = res.refresh_token;
      patch.baiduTokenExpiresAt = res.token_expires_at ?? '';
      if (Object.keys(patch).length > 0) onChange(patch);
      notify.success('百度网盘开放平台校验成功');
    } catch (err) {
      setBaiduVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '百度网盘校验失败');
    } finally {
      setBaiduVerifying(false);
    }
  };

  const handleStartAliyunDriveOAuth = async () => {
    const clientID = state.aliClientId.trim();
    const clientSecret = state.aliClientSecret.trim();
    if (!clientID || !clientSecret) {
      notify.warning('请先填写阿里云盘开放平台的 Client ID 和 Client Secret');
      return;
    }
    setAliOAuthStarting(true);
    try {
      const res = await api.startAliyunDriveOAuth({
        client_id: clientID,
        client_secret: clientSecret,
        redirect_uri: aliRedirectUri.trim() || 'oob',
        proxy_url: proxyUrl?.trim() || undefined,
      });
      setAliOAuthSession(res);
      setAliOAuthCallback('');
      setAliOAuthAuthorized(false);
      notify.success('阿里云盘授权链接已生成');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '生成阿里云盘授权链接失败');
    } finally {
      setAliOAuthStarting(false);
    }
  };

  const handleExchangeAliyunDriveOAuth = async () => {
    if (!aliOAuthSession || !aliOAuthCallback.trim()) return;
    setAliOAuthExchanging(true);
    try {
      const res = await api.exchangeAliyunDriveOAuth({
        session_id: aliOAuthSession.session_id,
        callback_input: aliOAuthCallback.trim(),
        proxy_url: proxyUrl?.trim() || undefined,
      });
      const patch: Partial<DriverAuthState> = {};
      if (res.access_token) patch.aliAccessToken = res.access_token;
      if (res.refresh_token) patch.aliRefreshToken = res.refresh_token;
      if (res.expiry) patch.aliTokenExpiresAt = res.expiry;
      if (Object.keys(patch).length > 0) onChange(patch);
      setAliOAuthAuthorized(true);
      setAliVerifyResult(null);
      notify.success('阿里云盘 Token 已换取并自动填入');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '换取阿里云盘 Token 失败');
    } finally {
      setAliOAuthExchanging(false);
    }
  };

  const handleStartBaiduPanOAuth = async () => {
    const clientID = state.baiduClientId.trim();
    const clientSecret = state.baiduClientSecret.trim();
    if (!clientID || !clientSecret) {
      notify.warning('请先填写百度网盘开放平台的 AppKey 和 SecretKey');
      return;
    }
    setBaiduOAuthStarting(true);
    try {
      const res = await api.startBaiduPanOAuth({
        client_id: clientID,
        client_secret: clientSecret,
        redirect_uri: baiduRedirectUri.trim() || 'oob',
        proxy_url: proxyUrl?.trim() || undefined,
      });
      setBaiduOAuthSession(res);
      setBaiduOAuthCallback('');
      setBaiduOAuthAuthorized(false);
      notify.success('百度网盘授权链接已生成');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '生成百度网盘授权链接失败');
    } finally {
      setBaiduOAuthStarting(false);
    }
  };

  const handleExchangeBaiduPanOAuth = async () => {
    if (!baiduOAuthSession || !baiduOAuthCallback.trim()) return;
    setBaiduOAuthExchanging(true);
    try {
      const res = await api.exchangeBaiduPanOAuth({
        session_id: baiduOAuthSession.session_id,
        callback_input: baiduOAuthCallback.trim(),
        proxy_url: proxyUrl?.trim() || undefined,
      });
      const patch: Partial<DriverAuthState> = {};
      if (res.access_token) patch.baiduAccessToken = res.access_token;
      if (res.refresh_token) patch.baiduRefreshToken = res.refresh_token;
      patch.baiduTokenExpiresAt = res.expiry ?? '';
      onChange(patch);
      setBaiduOAuthAuthorized(true);
      setBaiduVerifyResult(null);
      notify.success('百度网盘 Token 已换取并自动填入');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '换取百度网盘 Token 失败');
    } finally {
      setBaiduOAuthExchanging(false);
    }
  };

  // ==================== 1. Cloud189 (天翼云盘) ====================
  if (driver === 'cloud189') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>空间类型</label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={c189Verifying}
              onClick={() => void handleVerifyCloud189()}
            >
              校验账号并获取会话
            </Button>
          </div>
          <RadioGroup
            type="button"
            value={state.c189Type}
            onChange={(e) => {
              onChange({ c189Type: e.target.value as 'personal' | 'family' });
              setC189VerifyResult(null);
            }}
          >
            <Radio value="personal">个人云</Radio>
            <Radio value="family">家庭云</Radio>
          </RadioGroup>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>天翼账号（手机号 / 邮箱）</label>
            <Input
              value={state.c189Username}
              onChange={(val) => {
                onChange({ c189Username: val });
                setC189VerifyResult(null);
              }}
              placeholder={isEdit ? '留空保持不变' : '请输入天翼云盘手机号或账号'}
            />
          </div>
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>登录密码{isEdit ? '（留空不变）' : ''}</label>
              {isEdit && state.c189HasPassword && (
                <Tag size="small" color="grey" type="light">已配置</Tag>
              )}
            </div>
            <Input
              mode="password"
              value={state.c189Password}
              onChange={(val) => {
                onChange({ c189Password: val });
                setC189VerifyResult(null);
              }}
              placeholder={isEdit ? '留空保持原有密码' : '请输入登录密码'}
            />
          </div>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>Refresh Token（可选，替代账号密码）</label>
              {isEdit && state.c189HasRefreshToken && (
                <Tag size="small" color="grey" type="light">已配置</Tag>
              )}
            </div>
            <Input
              mode="password"
              className="cs-mono"
              value={state.c189RefreshToken}
              onChange={(val) => onChange({ c189RefreshToken: val })}
              placeholder="校验登录成功后会自动保存并续期"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>短信验证码 / 设备 ID</label>
            <Input
              value={state.c189SmsCode}
              onChange={(val) => onChange({ c189SmsCode: val })}
              placeholder="首次异地登录要求短信验证时填入"
            />
          </div>
        </div>

        {c189VerifyResult && (
          <Banner
            type="success"
            fullMode={false}
            closeIcon={null}
            description={
              <Text size="small">
                账号 <b>{c189VerifyResult.account || c189VerifyResult.login_name || '已验证'}</b>
                {' · '}
                {c189VerifyResult.type === 'family' ? '家庭云' : '个人云'}
                {c189VerifyResult.total_space > 0
                  ? ` · 已用 ${formatBytes(c189VerifyResult.used_space)} / ${formatBytes(c189VerifyResult.total_space)}`
                  : ''}
              </Text>
            }
          />
        )}

        <Card bodyStyle={{ padding: '12px 14px' }}>
          <div className="cs-grid-2">
            {state.c189Type === 'family' && (
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>家庭云 ID (family_id)</label>
                <Input
                  className="cs-mono"
                  value={state.c189FamilyId}
                  onChange={(val) => onChange({ c189FamilyId: val })}
                  placeholder="留空则自动选择默认家庭云"
                />
              </div>
            )}
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 ID（可选，个人云默认 -11）</label>
              <Input
                className="cs-mono"
                value={state.c189RootFolderId}
                onChange={(val) => onChange({ c189RootFolderId: val })}
                placeholder="-11"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~8)</label>
              <InputNumber
                min={1}
                max={8}
                value={state.c189UploadConcurrency}
                onChange={(v) => onChange({ c189UploadConcurrency: Number(v) || 3 })}
                style={{ width: '100%' }}
              />
            </div>
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>启用秒传 (Rapid Upload)</label>
                <Switch
                  size="small"
                  checked={state.c189RapidUpload}
                  onChange={(checked) => onChange({ c189RapidUpload: checked })}
                />
              </div>
              <span style={HINT_STYLE}>相同内容文件免重复上传，显著加速备份</span>
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 1.5. Cloud139 (中国移动云盘 · 新个人云) ====================
  if (driver === 'cloud139') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_HEADER_STYLE}>
          <Text size="small" type="tertiary">
            新个人云协议 · 支持 30 天令牌自动续期、秒传、并行分片与断点续传
          </Text>
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={c139Verifying}
            disabled={!state.c139Authorization.trim()}
            onClick={() => void handleVerifyCloud139()}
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
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 10, flexWrap: 'wrap' }}>
                <Button
                  type="primary"
                  icon={c139QrSession ? <IconRefresh /> : <IconSync />}
                  loading={c139QrStarting}
                  onClick={() => void handleStartCloud139QR()}
                >
                  {c139QrSession ? '刷新二维码' : '获取移动云盘扫码二维码'}
                </Button>
                {state.c139Authorization.trim() && (
                  <Tag size="small" color="green" type="light">
                    已获取 Authorization
                  </Tag>
                )}
                {isEdit && state.c139HasAuthorization && !state.c139Authorization.trim() && (
                  <Tag size="small" color="grey" type="light">
                    当前已配置（留空保持不变）
                  </Tag>
                )}
              </div>

              {c139QrSession && (
                <Card bodyStyle={{ padding: 14, display: 'flex', alignItems: 'center', gap: 16 }}>
                  <img
                    src={c139QrSession.qr_code_image}
                    alt="移动云盘扫码登录二维码"
                    style={{
                      width: 144,
                      height: 144,
                      borderRadius: 8,
                      border: '1px solid var(--semi-color-border)',
                      background: '#fff',
                      opacity: c139QrStatus === 'expired' ? 0.3 : 1,
                    }}
                  />
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <Tag
                      color={
                        c139QrStatus === 'confirmed'
                          ? 'green'
                          : c139QrStatus === 'scanned'
                            ? 'blue'
                            : c139QrStatus === 'expired' || c139QrStatus === 'error'
                              ? 'red'
                              : 'orange'
                      }
                    >
                      {c139QrStatus === 'confirmed'
                        ? '已登录'
                        : c139QrStatus === 'scanned'
                          ? '已扫码，请在手机上确认'
                          : c139QrStatus === 'expired'
                            ? '已过期'
                            : c139QrStatus === 'error'
                              ? '出错'
                              : `等待扫码（剩余 ${c139QrRemain}s）`}
                    </Tag>
                    <Text size="small">{c139QrMessage}</Text>
                  </div>
                </Card>
              )}
            </div>
          </TabPane>

          <TabPane tab="手动填写 Authorization" itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>
                    Authorization 令牌{isEdit ? '（留空保持不变）' : ' *'}
                  </label>
                  {isEdit && state.c139HasAuthorization && (
                    <Tag size="small" color="grey" type="light">
                      已配置
                    </Tag>
                  )}
                </div>
                <Input
                  mode="password"
                  className="cs-mono"
                  value={state.c139Authorization}
                  onChange={(val) => {
                    onChange({ c139Authorization: val });
                    setC139VerifyResult(null);
                  }}
                  placeholder={
                    isEdit
                      ? '留空保持原有 Authorization'
                      : '粘贴网页请求头中的 Authorization（可带 Basic 前缀或纯 Base64）'
                  }
                />
                <span style={HINT_STYLE}>
                  打开 yun.139.com 并登录 → 浏览器开发者工具（F12）→ 网络 → 任意个人云接口请求头复制 Authorization；驱动会在剩余不足 15 天时自动续期。
                </span>
              </div>
            </div>
          </TabPane>
        </Tabs>

        {c139VerifyResult && (
          <Banner
            type="success"
            fullMode={false}
            closeIcon={null}
            description={
              <Text size="small">
                账号 <b>{c139VerifyResult.account || '已验证'}</b>
                {c139VerifyResult.total_space > 0
                  ? ` · 已用 ${formatBytes(c139VerifyResult.used_space)} / ${formatBytes(c139VerifyResult.total_space)}`
                  : ''}
                {c139VerifyResult.token_expires_at
                  ? ` · 令牌有效期至 ${c139VerifyResult.token_expires_at.slice(0, 10)}`
                  : ''}
              </Text>
            }
          />
        )}

        <Card bodyStyle={{ padding: '12px 14px' }}>
          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 ID（默认 /）</label>
              <Input
                className="cs-mono"
                value={state.c139RootFolderId}
                onChange={(val) => onChange({ c139RootFolderId: val })}
                placeholder="/"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~6)</label>
              <InputNumber
                min={1}
                max={6}
                value={state.c139UploadConcurrency}
                onChange={(v) => onChange({ c139UploadConcurrency: Number(v) || 2 })}
                style={{ width: '100%' }}
              />
              <span style={HINT_STYLE}>&gt;1 自动启用官方并行分片与 SHA-256 中间态校验</span>
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>单文件上限模式</label>
              <RadioGroup
                type="button"
                value={state.c139ClientType}
                onChange={(e) => onChange({ c139ClientType: e.target.value as 'pc' | 'web' })}
              >
                <Radio value="pc">PC 协议 (500GB)</Radio>
                <Radio value="web">网页协议 (50GB)</Radio>
              </RadioGroup>
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>删除文件方式</label>
              <RadioGroup
                type="button"
                value={state.c139RemoveWay}
                onChange={(e) => onChange({ c139RemoveWay: e.target.value as 'trash' | 'delete' })}
              >
                <Radio value="trash">移入回收站</Radio>
                <Radio value="delete">永久删除</Radio>
              </RadioGroup>
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 2. Pan115 ====================
  if (driver === 'pan115') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_HEADER_STYLE}>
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
            onClick={() => void handleVerifyPan115()}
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
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label htmlFor="pan115-cookie" style={LABEL_STYLE}>Cookie（CK）</label>
                  {isEdit && state.p115HasCookie && (
                    <Tag size="small" color="grey" type="light">已配置</Tag>
                  )}
                </div>
                <Input
                  id="pan115-cookie"
                  mode="password"
                  className="cs-mono"
                  value={state.p115Cookie}
                  onChange={(val) => onChange({ p115Cookie: val })}
                  placeholder={state.p115HasCookie ? '留空保留已保存的 Cookie' : 'UID=…; CID=…; SEID=…'}
                  autoComplete="off"
                />
                <Text size="small" type="tertiary">
                  登录 115 网页版后，从浏览器开发者工具的网络请求头复制 Cookie。需包含 UID、CID、SEID，有 KID 时一并粘贴。
                </Text>
              </div>
            </div>
          </TabPane>
          <TabPane tab="115 App 扫码授权（PKCE）" itemKey="qr">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>115 开放平台 AppID (client_id) *</label>
                <div style={{ display: 'flex', gap: 8 }}>
                  <Input
                    className="cs-mono"
                    value={state.p115ClientId}
                    onChange={(val) => onChange({ p115ClientId: val })}
                    placeholder="填写 115 开放平台应用的 AppID"
                  />
                  <Button
                    type="primary"
                    icon={p115QrSession ? <IconRefresh /> : <IconSync />}
                    loading={p115QrStarting}
                    disabled={p115Verifying}
                    onClick={() => void handleStartPan115QR()}
                  >
                    {p115QrSession ? '刷新二维码' : '获取扫码二维码'}
                  </Button>
                </div>
              </div>

              {p115QrSession && (
                <Card bodyStyle={{ padding: 14, display: 'flex', alignItems: 'center', gap: 16 }}>
                  <img
                    src={p115QrSession.qr_code_image}
                    alt="115 扫码授权二维码"
                    style={{
                      width: 144,
                      height: 144,
                      borderRadius: 8,
                      border: '1px solid var(--semi-color-border)',
                      background: '#fff',
                      opacity: p115QrStatus === 'expired' ? 0.3 : 1,
                    }}
                  />
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <Tag
                      color={
                        p115QrStatus === 'confirmed'
                          ? 'green'
                          : p115QrStatus === 'scanned'
                            ? 'blue'
                            : p115QrStatus === 'expired' || p115QrStatus === 'error'
                              ? 'red'
                              : 'orange'
                      }
                    >
                      {p115QrStatus === 'confirmed'
                        ? '已授权'
                        : p115QrStatus === 'scanned'
                          ? '已扫码，等待手机确认'
                          : p115QrStatus === 'expired'
                            ? '已过期'
                            : p115QrStatus === 'error'
                              ? '出错'
                              : `等待扫码（剩余 ${p115QrRemain}s）`}
                    </Tag>
                    <Text size="small">{p115QrMessage}</Text>
                  </div>
                </Card>
              )}
            </div>
          </TabPane>

          <TabPane tab="手动填写 Token" itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_HEADER_STYLE}>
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
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label htmlFor="pan115-refresh-token" style={LABEL_STYLE}>Refresh Token</label>
                  {isEdit && state.p115HasRefreshToken && (
                    <Tag size="small" color="grey" type="light">已配置</Tag>
                  )}
                </div>
                <Input
                  id="pan115-refresh-token"
                  mode="password"
                  className="cs-mono"
                  value={state.p115RefreshToken}
                  disabled={p115Verifying}
                  onChange={(val) => onChange({ p115RefreshToken: val, p115TokenExpiresAt: '' })}
                  placeholder={state.p115HasRefreshToken ? '留空保持原有 Refresh Token' : '粘贴 115 开放平台 Refresh Token'}
                />
              </div>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label htmlFor="pan115-access-token" style={LABEL_STYLE}>Access Token</label>
                  {isEdit && state.p115HasAccessToken && (
                    <Tag size="small" color="grey" type="light">已配置</Tag>
                  )}
                </div>
                <Input
                  id="pan115-access-token"
                  mode="password"
                  className="cs-mono"
                  value={state.p115AccessToken}
                  disabled={p115Verifying}
                  onChange={(val) => onChange({ p115AccessToken: val, p115TokenExpiresAt: '' })}
                  placeholder={state.p115HasAccessToken ? '留空保持原有 Access Token' : '粘贴 115 开放平台 Access Token'}
                />
                <Text size="small" type="tertiary">
                  填写至少一种 Token。Refresh Token 可自动续期，仅填 Access Token 时过期后需手动更新。
                </Text>
              </div>
            </div>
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
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 CID（默认 0）</label>
              <Input
                className="cs-mono"
                value={state.p115RootFolderId}
                onChange={(val) => onChange({ p115RootFolderId: val })}
                placeholder="0"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~6)</label>
              <InputNumber
                min={1}
                max={6}
                value={state.p115UploadConcurrency}
                onChange={(v) => onChange({ p115UploadConcurrency: Number(v) || 2 })}
                style={{ width: '100%' }}
              />
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 3. AliyunDrive (阿里云盘 OpenAPI) ====================
  if (driver === 'aliyundrive') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>网盘空间</label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={aliVerifying}
              disabled={!state.aliRefreshToken.trim() && !state.aliAccessToken.trim()}
              onClick={() => void handleVerifyAliyunDrive()}
            >
              校验 Token 并发现 Drive ID
            </Button>
          </div>
          <RadioGroup
            type="button"
            value={state.aliDriveType}
            onChange={(e) => {
              onChange({ aliDriveType: e.target.value as 'resource' | 'backup' | 'default', aliDriveId: '' });
              setAliVerifyResult(null);
            }}
          >
            <Radio value="resource">资源库（推荐）</Radio>
            <Radio value="backup">备份盘</Radio>
            <Radio value="default">默认盘</Radio>
          </RadioGroup>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>Client ID{aliTab === 'oauth' ? ' *' : '（可选）'}</label>
            <Input
              className="cs-mono"
              value={state.aliClientId}
              onChange={(val) => {
                onChange({ aliClientId: val });
                setAliOAuthSession(null);
                setAliOAuthAuthorized(false);
              }}
              placeholder={aliTab === 'oauth' ? '开放平台应用 Client ID' : '使用在线刷新服务时可留空'}
            />
          </div>
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>Client Secret{aliTab === 'oauth' ? ' *' : '（可选）'}</label>
              {isEdit && state.aliHasClientSecret && (
                <Tag size="small" color="grey" type="light">已配置</Tag>
              )}
            </div>
            <Input
              mode="password"
              className="cs-mono"
              value={state.aliClientSecret}
              onChange={(val) => {
                onChange({ aliClientSecret: val });
                setAliOAuthSession(null);
                setAliOAuthAuthorized(false);
              }}
              placeholder={isEdit ? '留空保持不变' : '开放平台应用密钥'}
            />
          </div>
        </div>

        <Tabs
          type="card"
          activeKey={aliTab}
          onChange={(key) => setAliTab(key as 'oauth' | 'token')}
        >
          <TabPane tab="阿里云盘网页授权（推荐）" itemKey="oauth">
            <CloudOAuthPanel
              label="阿里云盘"
              hint="在阿里云盘开放平台创建应用，填写同一应用的 Client ID / Client Secret。默认使用 oob：授权页会直接显示授权码，粘贴回下方即可；也可填写应用后台配置的回调地址。"
              redirectUri={aliRedirectUri}
              onRedirectUriChange={(value) => {
                setAliRedirectUri(value);
                setAliOAuthSession(null);
                setAliOAuthAuthorized(false);
              }}
              session={aliOAuthSession}
              starting={aliOAuthStarting}
              exchanging={aliOAuthExchanging}
              callbackInput={aliOAuthCallback}
              onCallbackInputChange={setAliOAuthCallback}
              authorized={aliOAuthAuthorized}
              onStart={() => void handleStartAliyunDriveOAuth()}
              onExchange={() => void handleExchangeAliyunDriveOAuth()}
            />
          </TabPane>

          <TabPane tab="手动 Token / 在线刷新" itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>Refresh Token *</label>
                  {isEdit && state.aliHasRefreshToken && (
                    <Tag size="small" color="grey" type="light">已配置</Tag>
                  )}
                </div>
                <Input
                  mode="password"
                  className="cs-mono"
                  value={state.aliRefreshToken}
                  onChange={(val) => {
                    onChange({ aliRefreshToken: val });
                    setAliVerifyResult(null);
                  }}
                  placeholder={isEdit ? '留空保持原有 Refresh Token' : '阿里云盘 OpenAPI Refresh Token'}
                />
                <span style={HINT_STYLE}>
                  使用上方网页授权后会自动填入；也可粘贴自行获取的 Refresh Token。
                </span>
              </div>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>在线 Token 刷新地址</label>
                <Input
                  className="cs-mono"
                  value={state.aliApiUrlAddress}
                  onChange={(val) => onChange({ aliApiUrlAddress: val })}
                  placeholder="https://api.oplist.org/alicloud/renewapi"
                />
                <span style={HINT_STYLE}>
                  使用上面的 Client ID / Client Secret 时留空即可；仅使用在线刷新服务时填写。
                </span>
              </div>
            </div>
          </TabPane>
        </Tabs>

        {aliVerifyResult && (
          <Banner
            type="success"
            fullMode={false}
            closeIcon={null}
            description={
              <Text size="small">
                账号 <b>{aliVerifyResult.nick_name || aliVerifyResult.user_name || aliVerifyResult.user_id}</b>
                {' · '}Drive ID: <Text code size="small">{aliVerifyResult.drive_id}</Text>
              </Text>
            }
          />
        )}

        <Card bodyStyle={{ padding: '12px 14px' }}>
          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 File ID（默认 root）</label>
              <Input
                className="cs-mono"
                value={state.aliRootFolderId}
                onChange={(val) => onChange({ aliRootFolderId: val })}
                placeholder="root"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>删除方式</label>
              <RadioGroup
                type="button"
                value={state.aliRemoveWay}
                onChange={(e) => onChange({ aliRemoveWay: e.target.value as 'trash' | 'delete' })}
              >
                <Radio value="trash">移入回收站</Radio>
                <Radio value="delete">彻底删除</Radio>
              </RadioGroup>
            </div>
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>启用秒传 (SHA1 + proof_code)</label>
                <Switch
                  size="small"
                  checked={state.aliRapidUpload}
                  onChange={(checked) => onChange({ aliRapidUpload: checked })}
                />
              </div>
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~6)</label>
              <InputNumber
                min={1}
                max={6}
                value={state.aliUploadConcurrency}
                onChange={(v) => onChange({ aliUploadConcurrency: Number(v) || 2 })}
                style={{ width: '100%' }}
              />
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 4. BaiduPan (百度网盘 OpenAPI) ====================
  const vipLabel = (vip: number) => (vip === 2 ? 'SVIP' : vip === 1 ? 'VIP' : '普通用户');
  return (
    <div style={SECTION_STYLE}>
      <div style={FIELD_HEADER_STYLE}>
        <label style={LABEL_STYLE}>百度网盘开放平台 (xpan OpenAPI)</label>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={baiduVerifying}
          disabled={!state.baiduRefreshToken.trim() && !state.baiduAccessToken.trim()}
          onClick={() => void handleVerifyBaiduPan()}
        >
          校验 Token 并查看账号
        </Button>
      </div>

      <div className="cs-grid-2">
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>AppKey / Client ID{baiduTab === 'oauth' ? ' *' : '（可选）'}</label>
          <Input
            className="cs-mono"
            value={state.baiduClientId}
            onChange={(val) => {
              onChange({ baiduClientId: val });
              setBaiduOAuthSession(null);
              setBaiduOAuthAuthorized(false);
            }}
            placeholder={baiduTab === 'oauth' ? '百度开放平台应用 AppKey' : '使用在线刷新服务时可留空'}
          />
        </div>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>SecretKey / Client Secret{baiduTab === 'oauth' ? ' *' : '（可选）'}</label>
            {isEdit && state.baiduHasClientSecret && (
              <Tag size="small" color="grey" type="light">已配置</Tag>
            )}
          </div>
          <Input
            mode="password"
            className="cs-mono"
            value={state.baiduClientSecret}
            onChange={(val) => {
              onChange({ baiduClientSecret: val });
              setBaiduOAuthSession(null);
              setBaiduOAuthAuthorized(false);
            }}
            placeholder={isEdit ? '留空保持不变' : '百度开放平台应用 SecretKey'}
          />
        </div>
      </div>

      <Tabs
        type="card"
        activeKey={baiduTab}
        onChange={(key) => setBaiduTab(key as 'oauth' | 'token')}
      >
        <TabPane tab="百度网盘网页授权（推荐）" itemKey="oauth">
          <CloudOAuthPanel
            label="百度网盘"
            hint="在百度网盘开放平台创建应用，填写同一应用的 AppKey / SecretKey。默认使用 oob：授权页会直接显示授权码，粘贴回下方即可；也可填写应用后台配置的回调地址。"
            redirectUri={baiduRedirectUri}
            onRedirectUriChange={(value) => {
              setBaiduRedirectUri(value);
              setBaiduOAuthSession(null);
              setBaiduOAuthAuthorized(false);
            }}
            session={baiduOAuthSession}
            starting={baiduOAuthStarting}
            exchanging={baiduOAuthExchanging}
            callbackInput={baiduOAuthCallback}
            onCallbackInputChange={setBaiduOAuthCallback}
            authorized={baiduOAuthAuthorized}
            onStart={() => void handleStartBaiduPanOAuth()}
            onExchange={() => void handleExchangeBaiduPanOAuth()}
          />
        </TabPane>

        <TabPane tab="手动 Token / 在线刷新" itemKey="token">
          <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>Refresh Token *</label>
                {isEdit && state.baiduHasRefreshToken && (
                  <Tag size="small" color="grey" type="light">已配置</Tag>
                )}
              </div>
              <Input
                mode="password"
                className="cs-mono"
                value={state.baiduRefreshToken}
                onChange={(val) => {
                  onChange({ baiduRefreshToken: val, baiduAccessToken: '', baiduTokenExpiresAt: '' });
                  setBaiduVerifyResult(null);
                }}
                placeholder={isEdit ? '留空保持原有 Refresh Token' : '百度网盘开放平台 OAuth Refresh Token'}
              />
              <span style={HINT_STYLE}>
                使用上方网页授权后会自动填入；也可粘贴自行获取的 Refresh Token。Token 与 AppKey/SecretKey 必须来自同一个百度应用。
              </span>
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>在线 Token 刷新地址</label>
              <Input
                className="cs-mono"
                value={state.baiduApiUrlAddress}
                onChange={(val) => onChange({ baiduApiUrlAddress: val })}
                placeholder="https://api.oplist.org/baiduyun/renewapi"
              />
              <span style={HINT_STYLE}>
                使用上面的 AppKey / SecretKey 时留空即可；仅使用在线刷新服务时填写。
              </span>
            </div>
          </div>
        </TabPane>
      </Tabs>

      {baiduVerifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              账号 <b>{baiduVerifyResult.netdisk_name || baiduVerifyResult.baidu_name}</b>
              {' · '}
              {vipLabel(baiduVerifyResult.vip_type)}
              {' · '}根目录 <Text code size="small">{baiduVerifyResult.root_path || '/'}</Text>
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>同步根路径（默认 /，应用目录如 /apps/xxx）</label>
            <Input
              className="cs-mono"
              value={state.baiduRootPath}
              onChange={(val) => onChange({ baiduRootPath: val })}
              placeholder="/"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>下载接口模式</label>
            <RadioGroup
              type="button"
              value={state.baiduDownloadApi}
              onChange={(e) => onChange({ baiduDownloadApi: e.target.value as 'official' | 'crack' })}
            >
              <Radio value="official">官方接口</Radio>
              <Radio value="crack">直链模式</Radio>
            </RadioGroup>
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>分片上传并发数 (1~8)</label>
            <InputNumber
              min={1}
              max={8}
              value={state.baiduUploadConcurrency}
              onChange={(v) => onChange({ baiduUploadConcurrency: Number(v) || 3 })}
              style={{ width: '100%' }}
            />
          </div>
          {state.baiduDownloadApi === 'crack' && (
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>自定义下载 User-Agent</label>
              <Input
                className="cs-mono"
                value={state.baiduCustomCrackUa}
                onChange={(val) => onChange({ baiduCustomCrackUa: val })}
                placeholder="netdisk"
              />
            </div>
          )}
        </div>
      </Card>
    </div>
  );
}
