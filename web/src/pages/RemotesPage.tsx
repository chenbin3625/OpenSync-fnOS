import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Checkbox,
  Divider,
  Empty,
  Input,
  InputNumber,
  Modal,
  Popconfirm,
  Progress,
  Radio,
  RadioGroup,
  Select,
  Spin,
  Steps,
  Switch,
  TabPane,
  Tabs,
  Tag,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconCloud,
  IconCopy,
  IconDelete,
  IconEdit,
  IconExternalOpen,
  IconGlobe,
  IconKey,
  IconLink,
  IconLock,
  IconPlus,
  IconQrCode,
  IconRefresh,
  IconShield,
  IconTerminal,
  IconTickCircle,
  IconUnlock,
  IconWifi,
} from '@douyinfe/semi-icons';
import {
  api,
  type GDriveAuthStartResult,
  type OneDriveAuthStartResult,
  type OneDriveDevicePollResult,
  type OneDriveDeviceStartResult,
  type Pan123VerifyPayload,
  type Pan123VerifyResult,
  type QuarkQRStartResult,
  type QuarkVerifyResult,
  type RemoteItem,
  type RemoteTestResult,
  type S3VerifyPayload,
  type S3VerifyResult,
  type SFTPHostKeyResult,
} from '../lib/api';
import { copyText } from '../lib/clipboard';
import { openExternalUrl } from '../lib/fnosSdk';
import { notify } from '../lib/notify';
import {
  DRIVER_META,
  formatBytes,
  formatTimestamp,
  getStatusTagMeta,
  type DriverKey,
} from '../lib/format';

const { Text } = Typography;

const GDRIVE_REDIRECT_URI = 'http://127.0.0.1:53682/';
const ONEDRIVE_REDIRECT_URI = 'http://localhost:53682/';
const DRIVER_ORDER: DriverKey[] = [
  'webdav',
  'quark',
  'uc',
  'pan123',
  'onedrive',
  'gdrive',
  'sftp',
  'smb',
  's3',
];

const S3_PROVIDER_OPTIONS = [
  { value: 'AWS', label: 'AWS S3' },
  { value: 'Cloudflare', label: 'Cloudflare R2' },
  { value: 'Minio', label: 'MinIO / 自建对象存储' },
  { value: 'Alibaba', label: '阿里云 OSS' },
  { value: 'TencentCOS', label: '腾讯云 COS' },
  { value: 'Backblaze', label: 'Backblaze B2' },
  { value: 'Other', label: '其他 S3 兼容' },
];

const S3_PROVIDER_HINTS: Record<string, { endpointPlaceholder: string; regionPlaceholder: string }> = {
  AWS: {
    endpointPlaceholder: '留空使用标准 AWS 节点（s3.<region>.amazonaws.com）',
    regionPlaceholder: 'us-east-1',
  },
  Cloudflare: {
    endpointPlaceholder: 'https://<account_id>.r2.cloudflarestorage.com',
    regionPlaceholder: 'auto',
  },
  Minio: {
    endpointPlaceholder: 'http://192.168.1.100:9000',
    regionPlaceholder: 'us-east-1',
  },
  Alibaba: {
    endpointPlaceholder: 'https://oss-cn-hangzhou.aliyuncs.com',
    regionPlaceholder: 'oss-cn-hangzhou',
  },
  TencentCOS: {
    endpointPlaceholder: 'https://cos.ap-shanghai.myqcloud.com',
    regionPlaceholder: 'ap-shanghai',
  },
  Backblaze: {
    endpointPlaceholder: 'https://s3.us-west-004.backblazeb2.com',
    regionPlaceholder: 'us-west-004',
  },
  Other: {
    endpointPlaceholder: 'https://s3.example.com',
    regionPlaceholder: 'us-east-1',
  },
};

function isValidPortString(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed) return true;
  if (!/^\d+$/.test(trimmed)) return false;
  const n = Number(trimmed);
  return Number.isInteger(n) && n >= 1 && n <= 65535;
}

function isDirectByDefaultDriver(drv: DriverKey): boolean {
  return drv === 'quark' || drv === 'uc' || drv === 'pan123' || drv === 'sftp' || drv === 'smb';
}

function showQuickDirectProxy(drv: DriverKey): boolean {
  return isDirectByDefaultDriver(drv) || drv === 's3';
}

function getDefaultProxyForDriver(drv: DriverKey): string {
  return isDirectByDefaultDriver(drv) ? 'direct' : '';
}

function getDefaultQpsForDriver(drv: DriverKey): number {
  if (drv === 'quark' || drv === 'uc') return 2.0;
  if (drv === 'pan123') return 3.0;
  return 0;
}

function getQpsHintForDriver(drv: DriverKey): string {
  if (drv === 'quark') return '夸克默认 2.0 QPS，过高易触发风控';
  if (drv === 'uc') return 'UC 网盘默认 2.0 QPS，过高易触发风控';
  if (drv === 'pan123') return '123 云盘默认 3.0 QPS，建议保持 2~5 QPS';
  if (drv === 'sftp') return '0 表示不限速（局域网 / 自建 SSH 建议保持 0）';
  if (drv === 'smb') return '0 表示不限速（局域网共享建议保持 0）';
  if (drv === 's3') return '0 表示按默认速率（可按对象存储配额设置限频）';
  return '0 表示按默认速率';
}

type QuarkQRStatus = 'idle' | 'waiting' | 'confirmed' | 'expired' | 'error';

interface UseQuarkQROptions {
  active: boolean;
  getProxyUrl: () => string;
  onConfirmed: (cookie: string, nickname?: string) => void;
}

function useQuarkQRSession({ active, getProxyUrl, onConfirmed }: UseQuarkQROptions) {
  const [session, setSession] = useState<QuarkQRStartResult | null>(null);
  const [starting, setStarting] = useState(false);
  const [status, setStatus] = useState<QuarkQRStatus>('idle');
  const [message, setMessage] = useState('');
  const [nickname, setNickname] = useState('');
  const [remainingSec, setRemainingSec] = useState(0);

  const activeSessionIdRef = useRef<string | null>(null);
  const startSeqRef = useRef(0);
  const pollInFlightRef = useRef(false);
  const getProxyUrlRef = useRef(getProxyUrl);
  const onConfirmedRef = useRef(onConfirmed);
  getProxyUrlRef.current = getProxyUrl;
  onConfirmedRef.current = onConfirmed;

  const cancelActiveSession = useCallback(() => {
    const sid = activeSessionIdRef.current;
    if (sid) {
      activeSessionIdRef.current = null;
      void api.cancelQuarkQR(sid).catch(() => {});
    }
  }, []);

  const reset = useCallback(() => {
    startSeqRef.current += 1;
    cancelActiveSession();
    setSession(null);
    setStarting(false);
    setStatus('idle');
    setMessage('');
    setNickname('');
    setRemainingSec(0);
    pollInFlightRef.current = false;
  }, [cancelActiveSession]);

  const cancelIfWaiting = useCallback(() => {
    if (activeSessionIdRef.current || starting) {
      startSeqRef.current += 1;
      cancelActiveSession();
      setSession(null);
      setStarting(false);
      setStatus('idle');
      setMessage('');
      setRemainingSec(0);
      pollInFlightRef.current = false;
    }
  }, [cancelActiveSession, starting]);

  const start = useCallback(async () => {
    const seq = ++startSeqRef.current;
    cancelActiveSession();
    setStarting(true);
    setSession(null);
    setStatus('idle');
    setMessage('');
    setNickname('');
    setRemainingSec(0);
    pollInFlightRef.current = false;
    try {
      const proxy = getProxyUrlRef.current().trim();
      const res = await api.startQuarkQR({
        proxy_url: proxy || undefined,
      });
      if (seq !== startSeqRef.current) {
        void api.cancelQuarkQR(res.session_id).catch(() => {});
        return;
      }
      activeSessionIdRef.current = res.session_id;
      setSession(res);
      setStatus('waiting');
      setRemainingSec(Math.max(30, res.expires_in || 180));
      setMessage('请使用夸克 App 扫描二维码并在手机上确认');
    } catch (err) {
      if (seq !== startSeqRef.current) return;
      const msg = err instanceof Error ? err.message : '获取夸克登录二维码失败';
      setStatus('error');
      setMessage(msg);
      notify.error(msg);
    } finally {
      if (seq === startSeqRef.current) {
        setStarting(false);
      }
    }
  }, [cancelActiveSession]);

  const isPolling = Boolean(active && session && status === 'waiting');

  // Countdown timer
  useEffect(() => {
    if (!isPolling) return;
    const timer = window.setInterval(() => {
      setRemainingSec((prev) => {
        if (prev <= 1) {
          cancelActiveSession();
          setStatus('expired');
          setMessage('二维码已过期，请点击「刷新二维码」重新获取');
          return 0;
        }
        return prev - 1;
      });
    }, 1000);
    return () => window.clearInterval(timer);
  }, [isPolling, cancelActiveSession]);

  // Automatic 2s polling
  useEffect(() => {
    if (!isPolling || !session) return;
    const sessionId = session.session_id;
    let disposed = false;

    const pollOnce = async () => {
      if (disposed || pollInFlightRef.current) return;
      pollInFlightRef.current = true;
      try {
        const res = await api.pollQuarkQR(sessionId);
        if (disposed) return;
        if (res.status === 'confirmed') {
          activeSessionIdRef.current = null;
          setStatus('confirmed');
          setNickname(res.nickname || '');
          setMessage(
            res.message ||
              (res.nickname
                ? `已扫码确认登录：${res.nickname}，Cookie 已自动填入`
                : '扫码登录成功，Cookie 已自动填入'),
          );
          onConfirmedRef.current(res.cookie || '', res.nickname);
        } else if (res.status === 'expired') {
          activeSessionIdRef.current = null;
          setStatus('expired');
          setMessage(res.message || '二维码已过期，请点击「刷新二维码」重新获取');
          notify.warning('夸克登录二维码已过期，请点击刷新重试');
        } else if (res.message) {
          setMessage(res.message);
        }
      } catch (err) {
        if (!disposed) {
          setMessage(err instanceof Error ? `轮询暂遇异常：${err.message}` : '轮询暂遇异常，稍后重试…');
        }
      } finally {
        pollInFlightRef.current = false;
      }
    };

    const intervalId = window.setInterval(() => {
      void pollOnce();
    }, 2000);

    return () => {
      disposed = true;
      window.clearInterval(intervalId);
      pollInFlightRef.current = false;
    };
  }, [isPolling, session]);

  // Best-effort cleanup on unmount
  useEffect(() => {
    return () => {
      startSeqRef.current += 1;
      const sid = activeSessionIdRef.current;
      if (sid) {
        activeSessionIdRef.current = null;
        void api.cancelQuarkQR(sid).catch(() => {});
      }
    };
  }, []);

  return {
    session,
    starting,
    status,
    message,
    nickname,
    remainingSec,
    start,
    reset,
    cancelIfWaiting,
  };
}

function extractOAuthCode(input: string): string | null {
  const trimmed = input.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    const code = parsed.searchParams.get('code');
    if (code) return code;
  } catch {
    // Raw authorization code pasted directly
  }
  return null;
}

function extractTokenJsonString(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const start = trimmed.indexOf('{');
  const end = trimmed.lastIndexOf('}');
  if (start < 0 || end < start) return null;
  const candidate = trimmed.slice(start, end + 1);
  try {
    const parsed = JSON.parse(candidate);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    return candidate;
  } catch {
    return null;
  }
}

interface OneDriveDriveMeta {
  drive_name?: string;
  owner_name?: string;
  used_bytes?: number;
  total_bytes?: number;
}

function formatCountdown(sec: number): string {
  const safe = Math.max(0, Math.floor(sec));
  const m = Math.floor(safe / 60);
  const s = safe % 60;
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
}

function isMaskedPlaceholder(value: string | undefined): boolean {
  if (!value) return true;
  const trimmed = value.trim();
  return trimmed === '' || /^\*+$/.test(trimmed) || trimmed === '******' || trimmed === '[REDACTED]';
}

function remoteSummary(rm: RemoteItem): { primary: string; secondary?: string; hostKeyPinned?: boolean } | null {
  const cfg = rm.config ?? {};
  if (rm.driver === 'sftp') {
    const host = (cfg.host || '').trim();
    const port = (cfg.port || '22').trim();
    const user = !isMaskedPlaceholder(cfg.user) ? (cfg.user || '').trim() : '';
    const primary = host
      ? `sftp://${user ? `${user}@` : ''}${host}:${port}`
      : 'sftp://未配置主机';
    const hostKeyPinned = Boolean(cfg.host_keys && cfg.host_keys.trim());
    return { primary, hostKeyPinned };
  }
  if (rm.driver === 'smb') {
    const host = (cfg.host || '').trim();
    const port = (cfg.port || '445').trim();
    const domain = !isMaskedPlaceholder(cfg.domain) ? (cfg.domain || '').trim() : '';
    const user = !isMaskedPlaceholder(cfg.user) ? (cfg.user || '').trim() : '';
    const primary = host
      ? `smb://${host}:${port}${domain ? ` (${domain})` : ''}`
      : 'smb://未配置服务器';
    return {
      primary,
      secondary: user ? `user: ${user}` : undefined,
    };
  }
  if (rm.driver === 's3') {
    const provider = (cfg.provider || 'S3').trim();
    const bucket = (cfg.bucket || '').trim();
    const region = (cfg.region || '').trim();
    const endpoint = (cfg.endpoint || '').trim();
    const detail = [region, endpoint].filter(Boolean).join(' / ');
    return {
      primary: `${provider} · ${bucket || '未配置存储桶'}${detail ? ` (${detail})` : ''}`,
    };
  }
  return null;
}

interface CryptGuideCommand {
  step: string;
  desc: string;
  cmd: string;
}

function buildRcloneCryptGuide(rm: RemoteItem): {
  filenameEnc: string;
  dirNameEnc: string;
  hasSalt: boolean;
  rcloneConf: string;
  commands: CryptGuideCommand[];
} {
  const filenameEnc = rm.crypt_config?.filename_encryption || 'standard';
  const dirNameEnc = rm.crypt_config?.directory_name_encryption || 'true';
  const hasSalt = Boolean(rm.crypt_config?.password2);
  const cfg = rm.config ?? {};

  let baseSection: string;
  let cryptRemoteTarget: string;

  if (rm.driver === 'webdav') {
    const vendor =
      cfg.vendor === 'nextcloud' || cfg.vendor === 'owncloud' ? cfg.vendor : 'other';
    baseSection = [
      '[myremote]',
      'type = webdav',
      `url = ${cfg.url || 'https://dav.example.com/'}`,
      `vendor = ${vendor}`,
      `user = ${cfg.user || '<你的 WebDAV 用户名>'}`,
      'pass = <用 rclone obscure 生成的 WebDAV 密码>',
    ].join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'onedrive') {
    baseSection = [
      '[myremote]',
      'type = onedrive',
      `region = ${cfg.region === 'cn' ? 'cn' : 'global'}`,
      'token = <运行 rclone authorize "onedrive" 获取的 Token JSON>',
    ].join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'gdrive') {
    baseSection = [
      '[myremote]',
      'type = drive',
      'scope = drive',
      'token = <运行 rclone authorize "drive" 获取的 Token JSON>',
    ].join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'sftp') {
    const lines = [
      '[myremote]',
      'type = sftp',
      `host = ${cfg.host || 'sftp.example.com'}`,
      `port = ${cfg.port || '22'}`,
      `user = ${cfg.user || '<你的 SSH 用户名>'}`,
    ];
    if (cfg.key_pem) {
      lines.push('key_file = /path/to/your_private_key');
      if (cfg.key_file_pass) {
        lines.push('key_file_pass = <用 rclone obscure 生成的私钥口令>');
      }
      if (cfg.pass) {
        lines.push('pass = <用 rclone obscure 生成的 SSH 密码>');
      }
    } else {
      lines.push('pass = <用 rclone obscure 生成的 SSH 密码>');
      lines.push('# key_file = /path/to/your_private_key');
    }
    if (cfg.host_keys && !isMaskedPlaceholder(cfg.host_keys)) {
      lines.push(`host_keys = ${cfg.host_keys}`);
    }
    baseSection = lines.join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'smb') {
    const lines = [
      '[myremote]',
      'type = smb',
      `host = ${cfg.host || '192.168.1.100'}`,
      `port = ${cfg.port || '445'}`,
      `user = ${cfg.user || '<你的 SMB 用户名>'}`,
      'pass = <用 rclone obscure 生成的 SMB 密码>',
      `domain = ${cfg.domain || 'WORKGROUP'}`,
    ];
    if (cfg.spn && !isMaskedPlaceholder(cfg.spn)) {
      lines.push(`spn = ${cfg.spn}`);
    }
    if (cfg.hide_special_share === 'false') {
      lines.push('hide_special_share = false');
    }
    if (cfg.case_insensitive === 'false') {
      lines.push('case_insensitive = false');
    }
    baseSection = lines.join('\n');
    cryptRemoteTarget = 'myremote:<共享名>/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 's3') {
    const accessKey =
      cfg.access_key_id && !isMaskedPlaceholder(cfg.access_key_id)
        ? cfg.access_key_id
        : '<你的 Access Key ID>';
    const lines = [
      '[myremote]',
      'type = s3',
      `provider = ${cfg.provider || 'Other'}`,
      `access_key_id = ${accessKey}`,
      'secret_access_key = <你的 Secret Access Key>',
      `region = ${cfg.region || 'us-east-1'}`,
    ];
    if (cfg.endpoint) {
      lines.push(`endpoint = ${cfg.endpoint}`);
    }
    if (cfg.force_path_style === 'true' || cfg.force_path_style === 'false') {
      lines.push(`force_path_style = ${cfg.force_path_style}`);
    }
    if (cfg.storage_class) {
      lines.push(`storage_class = ${cfg.storage_class}`);
    }
    if (cfg.server_side_encryption) {
      lines.push(`server_side_encryption = ${cfg.server_side_encryption}`);
    }
    baseSection = lines.join('\n');
    cryptRemoteTarget = `myremote:${cfg.bucket || '<你的存储桶名>'}/<你在同步任务中配置的远端目录>`;
  } else {
    const drvLabel = DRIVER_META[rm.driver]?.label ?? rm.driver;
    baseSection = [
      '[myremote]',
      `# 开源 rclone 暂未内置${drvLabel}驱动：可先将云端加密目录下载至本地 ./encrypted/ 再离线解密`,
      'type = local',
    ].join('\n');
    cryptRemoteTarget = 'myremote:./encrypted';
  }

  const password2Line = hasSalt
    ? 'password2 = <用 rclone obscure 生成的盐值密文（此网盘已配置盐值）>'
    : 'password2 = <可选盐值密文>';

  const cryptSection = [
    '[myremote-crypt]',
    'type = crypt',
    `remote = ${cryptRemoteTarget}`,
    `filename_encryption = ${filenameEnc}`,
    `directory_name_encryption = ${dirNameEnc}`,
    'password = <用 rclone obscure 生成的密文>',
    password2Line,
  ].join('\n');

  const commands: CryptGuideCommand[] = [
    {
      step: 'Step 1',
      desc: '将加密密码转换为 rclone.conf 所需的 obscure 密文（如配置了盐值请同样执行）',
      cmd: 'rclone obscure "你的密码"',
    },
    {
      step: 'Step 2',
      desc: '列出并核对解密后的远端目录与明文文件名',
      cmd: 'rclone ls myremote-crypt:/',
    },
    {
      step: 'Step 3',
      desc: '将密文完整解密并恢复到本地 ./decrypted/ 目录',
      cmd: 'rclone copy myremote-crypt:/ ./decrypted/',
    },
  ];

  return {
    filenameEnc,
    dirNameEnc,
    hasSalt,
    rcloneConf: `${baseSection}\n\n${cryptSection}`,
    commands,
  };
}

export default function RemotesPage() {
  const queryClient = useQueryClient();
  const [modalOpen, setModalOpen] = useState(false);

  // Common fields (Add Modal)
  const [driver, setDriver] = useState<DriverKey>('webdav');
  const [name, setName] = useState('');
  const [proxyUrl, setProxyUrl] = useState('');
  const [rateLimitQps, setRateLimitQps] = useState<number>(0);

  // WebDAV fields (Add Modal)
  const [wdUrl, setWdUrl] = useState('');
  const [wdVendor, setWdVendor] = useState('standard');
  const [wdUser, setWdUser] = useState('');
  const [wdPass, setWdPass] = useState('');
  const [wdInsecure, setWdInsecure] = useState(false);

  // Quark fields (Add Modal)
  const [quarkTab, setQuarkTab] = useState<'qr' | 'cookie'>('qr');
  const [quarkCookie, setQuarkCookie] = useState('');
  const [quarkRootFolderId, setQuarkRootFolderId] = useState('');
  const [quarkVerifying, setQuarkVerifying] = useState(false);
  const [quarkVerifyResult, setQuarkVerifyResult] = useState<QuarkVerifyResult | null>(null);

  // UC Pan fields (Add Modal)
  const [ucCookie, setUcCookie] = useState('');
  const [ucRootFolderId, setUcRootFolderId] = useState('');
  const [ucVerifying, setUcVerifying] = useState(false);
  const [ucVerifyResult, setUcVerifyResult] = useState<QuarkVerifyResult | null>(null);

  // 123Pan fields (Add Modal)
  const [p123Protocol, setP123Protocol] = useState<'open_api' | 'web'>('open_api');
  const [p123ClientId, setP123ClientId] = useState('');
  const [p123ClientSecret, setP123ClientSecret] = useState('');
  const [p123AccessToken, setP123AccessToken] = useState('');
  const [p123TokenExpiresAt, setP123TokenExpiresAt] = useState('');
  const [p123WebUser, setP123WebUser] = useState('');
  const [p123WebPassword, setP123WebPassword] = useState('');
  const [p123RootFolderId, setP123RootFolderId] = useState('');
  const [p123UploadConcurrency, setP123UploadConcurrency] = useState(3);
  const [p123UseDirectLink, setP123UseDirectLink] = useState(false);
  const [p123DirectLinkKey, setP123DirectLinkKey] = useState('');
  const [p123DirectLinkTtl, setP123DirectLinkTtl] = useState(30);
  const [p123Verifying, setP123Verifying] = useState(false);
  const [p123VerifyResult, setP123VerifyResult] = useState<Pan123VerifyResult | null>(null);

  // OneDrive fields & OAuth / Device Code Flow state (Add Modal)
  const [odTab, setOdTab] = useState<'auth_code' | 'device_code' | 'rclone_token'>('auth_code');
  const [odRegion, setOdRegion] = useState<'global' | 'cn'>('global');
  const [odClientId, setOdClientId] = useState('');
  const [odClientSecret, setOdClientSecret] = useState('');
  const [odTenantId, setOdTenantId] = useState('common');
  const [odRedirectUri, setOdRedirectUri] = useState(ONEDRIVE_REDIRECT_URI);
  const [odAuthStarting, setOdAuthStarting] = useState(false);
  const [odAuthSession, setOdAuthSession] = useState<OneDriveAuthStartResult | null>(null);
  const [odCallbackInput, setOdCallbackInput] = useState('');
  const [odExchanging, setOdExchanging] = useState(false);
  const [odTokenExpiry, setOdTokenExpiry] = useState('');
  const [odDriveId, setOdDriveId] = useState('');
  const [odDriveType, setOdDriveType] = useState('');
  const [odDriveMeta, setOdDriveMeta] = useState<OneDriveDriveMeta | null>(null);
  const [odTokenJson, setOdTokenJson] = useState('');
  const [odSession, setOdSession] = useState<OneDriveDeviceStartResult | null>(null);
  const [odStarting, setOdStarting] = useState(false);
  const [odPollStatus, setOdPollStatus] = useState<OneDriveDevicePollResult['status'] | null>(null);
  const [odPollMessage, setOdPollMessage] = useState('');
  const [odPollIntervalSec, setOdPollIntervalSec] = useState(5);
  const [odRemainingSec, setOdRemainingSec] = useState(0);
  const [odAuthorized, setOdAuthorized] = useState(false);
  const odPollInFlightRef = useRef(false);

  // Google Drive fields & PKCE BYOC flow state (Add Modal)
  const [gdTab, setGdTab] = useState<'byoc' | 'token'>('byoc');
  const [gdClientId, setGdClientId] = useState('');
  const [gdClientSecret, setGdClientSecret] = useState('');
  const [gdAuthStarting, setGdAuthStarting] = useState(false);
  const [gdSession, setGdSession] = useState<GDriveAuthStartResult | null>(null);
  const [gdCallbackInput, setGdCallbackInput] = useState('');
  const [gdExchanging, setGdExchanging] = useState(false);
  const [gdExchangedToken, setGdExchangedToken] = useState('');
  const [gdTokenExpiry, setGdTokenExpiry] = useState('');
  const [gdRcloneToken, setGdRcloneToken] = useState('');

  // SFTP fields (Add Modal)
  const [sftpHost, setSftpHost] = useState('');
  const [sftpPort, setSftpPort] = useState('22');
  const [sftpUser, setSftpUser] = useState('');
  const [sftpAuthMode, setSftpAuthMode] = useState<'password' | 'key' | 'both'>('password');
  const [sftpPass, setSftpPass] = useState('');
  const [sftpKeyPem, setSftpKeyPem] = useState('');
  const [sftpKeyFilePass, setSftpKeyFilePass] = useState('');
  const [sftpHostKeys, setSftpHostKeys] = useState('');
  const [sftpHostKeyLoading, setSftpHostKeyLoading] = useState(false);
  const [sftpHostKeyInfo, setSftpHostKeyInfo] = useState<SFTPHostKeyResult | null>(null);

  // SMB fields (Add Modal)
  const [smbHost, setSmbHost] = useState('');
  const [smbPort, setSmbPort] = useState('445');
  const [smbUser, setSmbUser] = useState('');
  const [smbPass, setSmbPass] = useState('');
  const [smbDomain, setSmbDomain] = useState('WORKGROUP');
  const [smbSpn, setSmbSpn] = useState('');
  const [smbHideSpecialShare, setSmbHideSpecialShare] = useState(true);
  const [smbCaseInsensitive, setSmbCaseInsensitive] = useState(true);

  // S3 fields (Add Modal)
  const [s3Provider, setS3Provider] = useState('AWS');
  const [s3Endpoint, setS3Endpoint] = useState('');
  const [s3Region, setS3Region] = useState('us-east-1');
  const [s3Bucket, setS3Bucket] = useState('');
  const [s3AccessKeyId, setS3AccessKeyId] = useState('');
  const [s3SecretAccessKey, setS3SecretAccessKey] = useState('');
  const [s3SessionToken, setS3SessionToken] = useState('');
  const [s3ForcePathStyle, setS3ForcePathStyle] = useState('');
  const [s3ChunkSize, setS3ChunkSize] = useState('8M');
  const [s3StorageClass, setS3StorageClass] = useState('');
  const [s3Sse, setS3Sse] = useState('');
  const [s3Insecure, setS3Insecure] = useState(false);
  const [s3Verifying, setS3Verifying] = useState(false);
  const [s3VerifyResult, setS3VerifyResult] = useState<S3VerifyResult | null>(null);

  // rclone crypt fields (Add Modal)
  const [cryptEnabled, setCryptEnabled] = useState(false);
  const [cryptFilenameEnc, setCryptFilenameEnc] = useState('standard');
  const [cryptPassword, setCryptPassword] = useState('');
  const [cryptPassword2, setCryptPassword2] = useState('');
  const [cryptBackupConfirmed, setCryptBackupConfirmed] = useState(false);

  // Remote connectivity test state (per card)
  const [testingIds, setTestingIds] = useState<Record<string, boolean>>({});
  const [testResults, setTestResults] = useState<Record<string, RemoteTestResult>>({});

  // Edit / Renew Credentials Modal state
  const [editingRemote, setEditingRemote] = useState<RemoteItem | null>(null);
  // rclone crypt independent decryption guide modal state
  const [cryptGuideRemote, setCryptGuideRemote] = useState<RemoteItem | null>(null);
  const [editName, setEditName] = useState('');
  const [editProxyUrl, setEditProxyUrl] = useState('');
  const [editRateLimitQps, setEditRateLimitQps] = useState<number>(0);
  // Edit WebDAV
  const [editWdUrl, setEditWdUrl] = useState('');
  const [editWdVendor, setEditWdVendor] = useState('standard');
  const [editWdUser, setEditWdUser] = useState('');
  const [editWdPass, setEditWdPass] = useState('');
  const [editWdInsecure, setEditWdInsecure] = useState(false);
  // Edit Quark
  const [editQuarkTab, setEditQuarkTab] = useState<'qr' | 'cookie'>('qr');
  const [editQuarkCookie, setEditQuarkCookie] = useState('');
  const [editQuarkRootFolderId, setEditQuarkRootFolderId] = useState('');
  const [editQuarkVerifying, setEditQuarkVerifying] = useState(false);
  const [editQuarkVerifyResult, setEditQuarkVerifyResult] = useState<QuarkVerifyResult | null>(null);
  // Edit UC Pan
  const [editUcCookie, setEditUcCookie] = useState('');
  const [editUcRootFolderId, setEditUcRootFolderId] = useState('');
  const [editUcVerifying, setEditUcVerifying] = useState(false);
  const [editUcVerifyResult, setEditUcVerifyResult] = useState<QuarkVerifyResult | null>(null);
  // Edit 123Pan
  const [editP123Protocol, setEditP123Protocol] = useState<'open_api' | 'web'>('open_api');
  const [editP123ClientId, setEditP123ClientId] = useState('');
  const [editP123ClientSecret, setEditP123ClientSecret] = useState('');
  const [editP123AccessToken, setEditP123AccessToken] = useState('');
  const [editP123TokenExpiresAt, setEditP123TokenExpiresAt] = useState('');
  const [editP123WebUser, setEditP123WebUser] = useState('');
  const [editP123WebPassword, setEditP123WebPassword] = useState('');
  const [editP123RootFolderId, setEditP123RootFolderId] = useState('');
  const [editP123UploadConcurrency, setEditP123UploadConcurrency] = useState(3);
  const [editP123UseDirectLink, setEditP123UseDirectLink] = useState(false);
  const [editP123DirectLinkKey, setEditP123DirectLinkKey] = useState('');
  const [editP123DirectLinkTtl, setEditP123DirectLinkTtl] = useState(30);
  const [editP123Verifying, setEditP123Verifying] = useState(false);
  const [editP123VerifyResult, setEditP123VerifyResult] = useState<Pan123VerifyResult | null>(null);
  // Edit OneDrive
  const [editOdRegion, setEditOdRegion] = useState<'global' | 'cn'>('global');
  const [editOdClientId, setEditOdClientId] = useState('');
  const [editOdClientSecret, setEditOdClientSecret] = useState('');
  const [editOdHasClientSecret, setEditOdHasClientSecret] = useState(false);
  const [editOdTenantId, setEditOdTenantId] = useState('common');
  const [editOdDriveId, setEditOdDriveId] = useState('');
  const [editOdDriveType, setEditOdDriveType] = useState('');
  const [editOdTokenJson, setEditOdTokenJson] = useState('');
  // Edit GDrive
  const [editGdClientId, setEditGdClientId] = useState('');
  const [editGdClientSecret, setEditGdClientSecret] = useState('');
  const [editGdTokenJson, setEditGdTokenJson] = useState('');
  // Edit SFTP
  const [editSftpHost, setEditSftpHost] = useState('');
  const [editSftpPort, setEditSftpPort] = useState('22');
  const [editSftpUser, setEditSftpUser] = useState('');
  const [editSftpAuthMode, setEditSftpAuthMode] = useState<'password' | 'key' | 'both'>('password');
  const [editSftpPass, setEditSftpPass] = useState('');
  const [editSftpHasPass, setEditSftpHasPass] = useState(false);
  const [editSftpKeyPem, setEditSftpKeyPem] = useState('');
  const [editSftpHasKeyPem, setEditSftpHasKeyPem] = useState(false);
  const [editSftpKeyFilePass, setEditSftpKeyFilePass] = useState('');
  const [editSftpHasKeyFilePass, setEditSftpHasKeyFilePass] = useState(false);
  const [editSftpHostKeys, setEditSftpHostKeys] = useState('');
  const [editSftpHostKeyLoading, setEditSftpHostKeyLoading] = useState(false);
  const [editSftpHostKeyInfo, setEditSftpHostKeyInfo] = useState<SFTPHostKeyResult | null>(null);
  // Edit SMB
  const [editSmbHost, setEditSmbHost] = useState('');
  const [editSmbPort, setEditSmbPort] = useState('445');
  const [editSmbUser, setEditSmbUser] = useState('');
  const [editSmbPass, setEditSmbPass] = useState('');
  const [editSmbHasPass, setEditSmbHasPass] = useState(false);
  const [editSmbDomain, setEditSmbDomain] = useState('WORKGROUP');
  const [editSmbSpn, setEditSmbSpn] = useState('');
  const [editSmbHideSpecialShare, setEditSmbHideSpecialShare] = useState(true);
  const [editSmbCaseInsensitive, setEditSmbCaseInsensitive] = useState(true);
  // Edit S3
  const [editS3Provider, setEditS3Provider] = useState('AWS');
  const [editS3Endpoint, setEditS3Endpoint] = useState('');
  const [editS3Region, setEditS3Region] = useState('us-east-1');
  const [editS3Bucket, setEditS3Bucket] = useState('');
  const [editS3AccessKeyId, setEditS3AccessKeyId] = useState('');
  const [editS3SecretAccessKey, setEditS3SecretAccessKey] = useState('');
  const [editS3HasSecret, setEditS3HasSecret] = useState(false);
  const [editS3SessionToken, setEditS3SessionToken] = useState('');
  const [editS3HasSessionToken, setEditS3HasSessionToken] = useState(false);
  const [editS3ForcePathStyle, setEditS3ForcePathStyle] = useState('');
  const [editS3ChunkSize, setEditS3ChunkSize] = useState('8M');
  const [editS3StorageClass, setEditS3StorageClass] = useState('');
  const [editS3Sse, setEditS3Sse] = useState('');
  const [editS3Insecure, setEditS3Insecure] = useState(false);
  const [editS3Verifying, setEditS3Verifying] = useState(false);
  const [editS3VerifyResult, setEditS3VerifyResult] = useState<S3VerifyResult | null>(null);

  const {
    data: remotes = [],
    isLoading,
    isFetching,
    refetch,
  } = useQuery({
    queryKey: ['remotes'],
    queryFn: api.listRemotes,
  });

  const addQuarkQr = useQuarkQRSession({
    active: modalOpen && driver === 'quark' && quarkTab === 'qr',
    getProxyUrl: () => proxyUrl,
    onConfirmed: (cookie, nickname) => {
      if (cookie.trim()) {
        setQuarkCookie(cookie.trim());
        setQuarkVerifyResult(null);
      }
      if (nickname && nickname.trim()) {
        setName((prev) => (prev.trim() ? prev : `夸克网盘 - ${nickname.trim()}`));
        notify.success(`夸克扫码登录成功：${nickname.trim()}，Cookie 已自动填入`);
      } else {
        notify.success('夸克扫码登录成功，Cookie 已自动填入');
      }
    },
  });

  const editQuarkQr = useQuarkQRSession({
    active: Boolean(editingRemote && editingRemote.driver === 'quark' && editQuarkTab === 'qr'),
    getProxyUrl: () => editProxyUrl,
    onConfirmed: (cookie, nickname) => {
      if (cookie.trim()) {
        setEditQuarkCookie(cookie.trim());
        setEditQuarkVerifyResult(null);
      }
      if (nickname && nickname.trim()) {
        notify.success(`夸克扫码登录成功：${nickname.trim()}，新 Cookie 已自动填入`);
      } else {
        notify.success('夸克扫码登录成功，新 Cookie 已自动填入');
      }
    },
  });

  const resetOneDriveFlow = () => {
    setOdAuthSession(null);
    setOdCallbackInput('');
    setOdTokenExpiry('');
    setOdSession(null);
    setOdPollStatus(null);
    setOdPollMessage('');
    setOdPollIntervalSec(5);
    setOdRemainingSec(0);
    setOdAuthorized(false);
    setOdDriveMeta(null);
    odPollInFlightRef.current = false;
  };

  const resetGDriveFlow = () => {
    setGdSession(null);
    setGdCallbackInput('');
    setGdExchangedToken('');
    setGdTokenExpiry('');
  };

  const closeAddModal = () => {
    resetOneDriveFlow();
    addQuarkQr.reset();
    setModalOpen(false);
  };

  const closeEditModal = () => {
    editQuarkQr.reset();
    setEditingRemote(null);
  };

  const resetForm = (nextDriver: DriverKey = 'webdav') => {
    setDriver(nextDriver);
    setName('');
    setProxyUrl(getDefaultProxyForDriver(nextDriver));
    setRateLimitQps(getDefaultQpsForDriver(nextDriver));

    setWdUrl('');
    setWdVendor('standard');
    setWdUser('');
    setWdPass('');
    setWdInsecure(false);

    setQuarkTab('qr');
    setQuarkCookie('');
    setQuarkRootFolderId('');
    setQuarkVerifyResult(null);
    addQuarkQr.reset();

    setUcCookie('');
    setUcRootFolderId('');
    setUcVerifyResult(null);

    setP123Protocol('open_api');
    setP123ClientId('');
    setP123ClientSecret('');
    setP123AccessToken('');
    setP123TokenExpiresAt('');
    setP123WebUser('');
    setP123WebPassword('');
    setP123RootFolderId('');
    setP123UploadConcurrency(3);
    setP123UseDirectLink(false);
    setP123DirectLinkKey('');
    setP123DirectLinkTtl(30);
    setP123VerifyResult(null);

    setOdTab('auth_code');
    setOdRegion('global');
    setOdClientId('');
    setOdClientSecret('');
    setOdTenantId('common');
    setOdRedirectUri(ONEDRIVE_REDIRECT_URI);
    setOdDriveId('');
    setOdDriveType('');
    setOdTokenJson('');
    resetOneDriveFlow();

    setGdTab('byoc');
    setGdClientId('');
    setGdClientSecret('');
    resetGDriveFlow();
    setGdRcloneToken('');

    setSftpHost('');
    setSftpPort('22');
    setSftpUser('');
    setSftpAuthMode('password');
    setSftpPass('');
    setSftpKeyPem('');
    setSftpKeyFilePass('');
    setSftpHostKeys('');
    setSftpHostKeyLoading(false);
    setSftpHostKeyInfo(null);

    setSmbHost('');
    setSmbPort('445');
    setSmbUser('');
    setSmbPass('');
    setSmbDomain('WORKGROUP');
    setSmbSpn('');
    setSmbHideSpecialShare(true);
    setSmbCaseInsensitive(true);

    setS3Provider('AWS');
    setS3Endpoint('');
    setS3Region('us-east-1');
    setS3Bucket('');
    setS3AccessKeyId('');
    setS3SecretAccessKey('');
    setS3SessionToken('');
    setS3ForcePathStyle('');
    setS3ChunkSize('8M');
    setS3StorageClass('');
    setS3Sse('');
    setS3Insecure(false);
    setS3Verifying(false);
    setS3VerifyResult(null);

    setCryptEnabled(false);
    setCryptFilenameEnc('standard');
    setCryptPassword('');
    setCryptPassword2('');
    setCryptBackupConfirmed(false);
  };

  const handleDriverChange = (next: DriverKey) => {
    const prevDefaultProxy = getDefaultProxyForDriver(driver);
    const nextDefaultProxy = getDefaultProxyForDriver(next);
    const prevDefaultQps = getDefaultQpsForDriver(driver);
    const nextDefaultQps = getDefaultQpsForDriver(next);

    if (driver === 'onedrive' && next !== 'onedrive') {
      resetOneDriveFlow();
    }
    if (driver === 'quark' && next !== 'quark') {
      addQuarkQr.reset();
    }
    setDriver(next);

    if (proxyUrl === prevDefaultProxy || (!proxyUrl && nextDefaultProxy)) {
      setProxyUrl(nextDefaultProxy);
    }
    if (rateLimitQps === prevDefaultQps || (rateLimitQps <= 0 && nextDefaultQps > 0)) {
      setRateLimitQps(nextDefaultQps);
    }
  };

  // OneDrive OAuth Web Callback postMessage listener (optional when using /api/v1/oauth/onedrive/callback)
  useEffect(() => {
    if (!modalOpen || driver !== 'onedrive') return;
    const onMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data as Record<string, unknown> | null;
      if (!data || typeof data !== 'object') return;
      if (data.type === 'fn-cloudsync:onedrive-token' && typeof data.token_json === 'string') {
        setOdTokenJson(data.token_json);
        setOdAuthorized(true);
        if (typeof data.expiry === 'string') setOdTokenExpiry(data.expiry);
        if (typeof data.drive_id === 'string' && data.drive_id) setOdDriveId(data.drive_id);
        if (typeof data.drive_type === 'string' && data.drive_type) setOdDriveType(data.drive_type);
        setOdDriveMeta({
          drive_name: typeof data.drive_name === 'string' ? data.drive_name : undefined,
          owner_name: typeof data.owner_name === 'string' ? data.owner_name : undefined,
          used_bytes: typeof data.used_bytes === 'number' ? data.used_bytes : undefined,
          total_bytes: typeof data.total_bytes === 'number' ? data.total_bytes : undefined,
        });
        notify.success('OneDrive 授权回调成功，Token 已自动填入');
      } else if (data.type === 'fn-cloudsync:onedrive-error' && typeof data.error === 'string') {
        notify.error(`OneDrive 授权失败：${data.error}`);
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [modalOpen, driver]);

  // OneDrive Device Code countdown timer
  const isOdPolling = Boolean(
    modalOpen &&
      driver === 'onedrive' &&
      odTab === 'device_code' &&
      odSession &&
      (odPollStatus === 'pending' || odPollStatus === 'slow_down'),
  );

  useEffect(() => {
    if (!isOdPolling) return;
    const timer = window.setInterval(() => {
      setOdRemainingSec((prev) => {
        if (prev <= 1) {
          setOdPollStatus('expired');
          setOdPollMessage('设备码已超时过期，请点击「重新获取设备码」');
          return 0;
        }
        return prev - 1;
      });
    }, 1000);
    return () => window.clearInterval(timer);
  }, [isOdPolling]);

  // OneDrive Device Code automatic polling
  useEffect(() => {
    if (!isOdPolling || !odSession) return;
    const sessionId = odSession.session_id;
    const intervalMs = Math.max(2000, odPollIntervalSec * 1000);

    const pollOnce = async () => {
      if (odPollInFlightRef.current) return;
      odPollInFlightRef.current = true;
      try {
        const res = await api.pollOneDriveDevice(sessionId);
        if (res.status === 'authorized') {
          setOdPollStatus('authorized');
          setOdAuthorized(true);
          setOdPollMessage(res.message || 'OneDrive 授权完成，Token 已自动填入');
          if (res.token_json) {
            setOdTokenJson(res.token_json);
          }
          if (res.expiry) {
            setOdTokenExpiry(res.expiry);
          }
          if (res.drive_id) {
            setOdDriveId(res.drive_id);
          }
          if (res.drive_type) {
            setOdDriveType(res.drive_type);
          }
          if (res.drive_name || res.owner_name || (res.total_bytes ?? 0) > 0) {
            setOdDriveMeta({
              drive_name: res.drive_name,
              owner_name: res.owner_name,
              used_bytes: res.used_bytes,
              total_bytes: res.total_bytes,
            });
          }
          notify.success('OneDrive 设备码授权成功');
        } else if (res.status === 'slow_down') {
          setOdPollStatus('slow_down');
          setOdPollIntervalSec((prev) => Math.min(30, prev + 5));
          setOdPollMessage(res.message || '微软服务端要求放慢轮询频率，已自动调整间隔…');
        } else if (res.status === 'expired' || res.status === 'denied') {
          setOdPollStatus(res.status);
          setOdPollMessage(
            res.message || (res.status === 'denied' ? '用户已拒绝授权申请' : '设备码已过期，请重新获取'),
          );
          notify.warning(res.status === 'denied' ? 'OneDrive 授权被拒绝' : 'OneDrive 设备码已过期');
        } else {
          setOdPollStatus('pending');
          if (res.message) {
            setOdPollMessage(res.message);
          }
        }
      } catch (err) {
        setOdPollMessage(err instanceof Error ? `轮询暂遇异常：${err.message}` : '轮询暂遇异常，稍后重试…');
      } finally {
        odPollInFlightRef.current = false;
      }
    };

    const intervalId = window.setInterval(() => {
      void pollOnce();
    }, intervalMs);

    return () => {
      window.clearInterval(intervalId);
      odPollInFlightRef.current = false;
    };
  }, [isOdPolling, odSession, odPollIntervalSec]);

  const createMutation = useMutation({
    mutationFn: api.createRemote,
    onSuccess: () => {
      notify.success('网盘连接已加密保存');
      closeAddModal();
      queryClient.invalidateQueries({ queryKey: ['remotes'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '添加网盘失败');
    },
  });

  const updateMutation = useMutation({
    mutationFn: ({ id, payload }: { id: string; payload: Partial<RemoteItem> }) =>
      api.updateRemote(id, payload),
    onSuccess: () => {
      notify.success('网盘配置与凭据已更新');
      closeEditModal();
      queryClient.invalidateQueries({ queryKey: ['remotes'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '更新网盘配置失败');
    },
  });

  const deleteMutation = useMutation({
    mutationFn: api.deleteRemote,
    onSuccess: () => {
      notify.success('网盘连接已删除');
      queryClient.invalidateQueries({ queryKey: ['remotes'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '删除网盘失败');
    },
  });

  const parsedOdCode = useMemo(() => extractOAuthCode(odCallbackInput), [odCallbackInput]);
  const parsedGdCode = useMemo(() => extractOAuthCode(gdCallbackInput), [gdCallbackInput]);

  const handleCopyText = async (value: string, label: string) => {
    const ok = await copyText(value);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('浏览器限制剪贴板写入，请手动选中复制');
    }
  };

  // Remote Card: Test Connectivity
  const handleTestRemote = async (rm: RemoteItem) => {
    setTestingIds((prev) => ({ ...prev, [rm.id]: true }));
    try {
      const res = await api.testRemote(rm.id);
      setTestResults((prev) => ({ ...prev, [rm.id]: res }));
      if (res.ok) {
        const parts: string[] = [`连通正常 (${res.latency_ms} ms)`];
        if (res.account?.nickname) {
          parts.push(`账号: ${res.account.nickname}`);
        }
        if (typeof res.account?.total_bytes === 'number' && res.account.total_bytes > 0) {
          parts.push(
            `配额: ${formatBytes(res.account.used_bytes ?? 0)} / ${formatBytes(res.account.total_bytes)}`,
          );
        } else if (res.message) {
          parts.push(res.message);
        }
        notify.success(`${rm.name}：${parts.join(' · ')}`);
      } else {
        notify.error(
          `${rm.name} 连通性测试失败 (${res.latency_ms} ms)：${res.message || '请检查凭据或代理配置'}`,
        );
      }
      queryClient.invalidateQueries({ queryKey: ['remotes'] });
    } catch (err) {
      notify.error(err instanceof Error ? `${rm.name} 测试失败：${err.message}` : '连通性测试失败');
    } finally {
      setTestingIds((prev) => ({ ...prev, [rm.id]: false }));
    }
  };

  const openEditModal = (rm: RemoteItem) => {
    const cfg = rm.config ?? {};
    editQuarkQr.reset();
    setEditingRemote(rm);
    setEditName(rm.name);
    setEditProxyUrl(rm.proxy_url || '');
    setEditRateLimitQps(rm.rate_limit_qps || 0);

    setEditWdUrl(cfg.url || '');
    setEditWdVendor(cfg.vendor || 'standard');
    setEditWdUser(cfg.user || '');
    setEditWdPass('');
    setEditWdInsecure(cfg.insecure_skip_verify === 'true');

    setEditQuarkTab('qr');
    setEditQuarkCookie('');
    setEditQuarkRootFolderId(cfg.root_folder_id || '');
    setEditQuarkVerifyResult(null);

    setEditUcCookie('');
    setEditUcRootFolderId(cfg.root_folder_id || '');
    setEditUcVerifyResult(null);

    setEditP123Protocol(cfg.protocol === 'web' ? 'web' : 'open_api');
    setEditP123ClientId(isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''));
    setEditP123ClientSecret('');
    setEditP123AccessToken('');
    setEditP123TokenExpiresAt(cfg.token_expires_at || '');
    setEditP123WebUser(isMaskedPlaceholder(cfg.web_user) ? '' : (cfg.web_user ?? ''));
    setEditP123WebPassword('');
    setEditP123RootFolderId(cfg.root_folder_id || '');
    setEditP123UploadConcurrency(Math.min(8, Math.max(1, Number(cfg.upload_concurrency) || 3)));
    setEditP123UseDirectLink(cfg.use_direct_link === 'true');
    setEditP123DirectLinkKey('');
    setEditP123DirectLinkTtl(Math.max(1, Number(cfg.direct_link_ttl) || 30));
    setEditP123VerifyResult(null);

    setEditOdRegion(cfg.region === 'cn' ? 'cn' : 'global');
    setEditOdClientId(isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''));
    setEditOdClientSecret('');
    setEditOdHasClientSecret(Boolean(cfg.client_secret));
    setEditOdTenantId(cfg.tenant_id || 'common');
    setEditOdDriveId(isMaskedPlaceholder(cfg.drive_id) ? '' : (cfg.drive_id ?? ''));
    setEditOdDriveType(cfg.drive_type || '');
    setEditOdTokenJson('');

    setEditGdClientId(isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''));
    setEditGdClientSecret('');
    setEditGdTokenJson('');

    setEditSftpHost(cfg.host || '');
    setEditSftpPort(cfg.port || '22');
    setEditSftpUser(isMaskedPlaceholder(cfg.user) ? '' : (cfg.user ?? ''));
    const sftpHasPass = Boolean(cfg.pass);
    const sftpHasKey = Boolean(cfg.key_pem);
    setEditSftpAuthMode(sftpHasPass && sftpHasKey ? 'both' : sftpHasKey ? 'key' : 'password');
    setEditSftpPass('');
    setEditSftpHasPass(sftpHasPass);
    setEditSftpKeyPem('');
    setEditSftpHasKeyPem(sftpHasKey);
    setEditSftpKeyFilePass('');
    setEditSftpHasKeyFilePass(Boolean(cfg.key_file_pass));
    setEditSftpHostKeys(isMaskedPlaceholder(cfg.host_keys) ? '' : (cfg.host_keys ?? ''));
    setEditSftpHostKeyLoading(false);
    setEditSftpHostKeyInfo(null);

    setEditSmbHost(cfg.host || '');
    setEditSmbPort(cfg.port || '445');
    setEditSmbUser(isMaskedPlaceholder(cfg.user) ? '' : (cfg.user ?? ''));
    setEditSmbPass('');
    setEditSmbHasPass(Boolean(cfg.pass));
    setEditSmbDomain(cfg.domain || 'WORKGROUP');
    setEditSmbSpn(isMaskedPlaceholder(cfg.spn) ? '' : (cfg.spn ?? ''));
    setEditSmbHideSpecialShare(cfg.hide_special_share !== 'false');
    setEditSmbCaseInsensitive(cfg.case_insensitive !== 'false');

    setEditS3Provider(cfg.provider || 'AWS');
    setEditS3Endpoint(cfg.endpoint || '');
    setEditS3Region(cfg.region || 'us-east-1');
    setEditS3Bucket(cfg.bucket || '');
    setEditS3AccessKeyId(isMaskedPlaceholder(cfg.access_key_id) ? '' : (cfg.access_key_id ?? ''));
    setEditS3SecretAccessKey('');
    setEditS3HasSecret(Boolean(cfg.secret_access_key));
    setEditS3SessionToken('');
    setEditS3HasSessionToken(Boolean(cfg.session_token));
    setEditS3ForcePathStyle(
      cfg.force_path_style === 'true' || cfg.force_path_style === 'false' ? cfg.force_path_style : '',
    );
    setEditS3ChunkSize(cfg.chunk_size || '8M');
    setEditS3StorageClass(cfg.storage_class || '');
    setEditS3Sse(cfg.server_side_encryption || '');
    setEditS3Insecure(cfg.insecure_skip_verify === 'true');
    setEditS3Verifying(false);
    setEditS3VerifyResult(null);
  };

  const handleVerifyQuarkOrUCCookie = async (mode: 'add' | 'edit', provider: 'quark' | 'uc') => {
    const isUC = provider === 'uc';
    const providerName = isUC ? 'UC 网盘' : '夸克网盘';
    const accountFallback = isUC ? 'UC 账号' : '夸克账号';
    const loginHost = isUC ? 'drive.uc.cn' : 'pan.quark.cn';

    const rawCookie = (
      isUC
        ? mode === 'add'
          ? ucCookie
          : editUcCookie
        : mode === 'add'
          ? quarkCookie
          : editQuarkCookie
    ).trim();
    const rawRootFolderId = (
      isUC
        ? mode === 'add'
          ? ucRootFolderId
          : editUcRootFolderId
        : mode === 'add'
          ? quarkRootFolderId
          : editQuarkRootFolderId
    ).trim();
    const effectiveProxy = (mode === 'add' ? proxyUrl : editProxyUrl).trim();

    if (!rawCookie) {
      notify.warning(`请先粘贴${providerName} Cookie 再执行校验`);
      return;
    }

    const setVerifying = isUC
      ? mode === 'add'
        ? setUcVerifying
        : setEditUcVerifying
      : mode === 'add'
        ? setQuarkVerifying
        : setEditQuarkVerifying;
    const setResult = isUC
      ? mode === 'add'
        ? setUcVerifyResult
        : setEditUcVerifyResult
      : mode === 'add'
        ? setQuarkVerifyResult
        : setEditQuarkVerifyResult;
    const setCookieValue = isUC
      ? mode === 'add'
        ? setUcCookie
        : setEditUcCookie
      : mode === 'add'
        ? setQuarkCookie
        : setEditQuarkCookie;

    setVerifying(true);
    try {
      const res = await api.verifyQuarkCookie({
        cookie: rawCookie,
        provider,
        root_folder_id: rawRootFolderId || undefined,
        proxy_url: effectiveProxy || undefined,
      });
      setResult(res);
      if (res.valid) {
        if (res.refreshed_cookie && res.refreshed_cookie.trim()) {
          setCookieValue(res.refreshed_cookie.trim());
          notify.success(`校验通过：${res.nickname || accountFallback}（已自动应用刷新后的 Cookie）`);
        } else {
          notify.success(`校验通过：${res.nickname || accountFallback}`);
        }
      } else {
        notify.error(`Cookie 无效或已过期，请重新登录 ${loginHost} 获取最新 Cookie`);
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : `校验${providerName} Cookie 失败`);
    } finally {
      setVerifying(false);
    }
  };

  const handleVerifyPan123 = async (mode: 'add' | 'edit') => {
    const protocol = mode === 'add' ? p123Protocol : editP123Protocol;
    const clientId = (mode === 'add' ? p123ClientId : editP123ClientId).trim();
    const clientSecret = (mode === 'add' ? p123ClientSecret : editP123ClientSecret).trim();
    const accessToken = (mode === 'add' ? p123AccessToken : editP123AccessToken).trim();
    const tokenExpiresAt = (mode === 'add' ? p123TokenExpiresAt : editP123TokenExpiresAt).trim();
    const webUser = (mode === 'add' ? p123WebUser : editP123WebUser).trim();
    const webPassword = mode === 'add' ? p123WebPassword : editP123WebPassword;
    const rootFolderId = (mode === 'add' ? p123RootFolderId : editP123RootFolderId).trim();
    const useDirectLink = mode === 'add' ? p123UseDirectLink : editP123UseDirectLink;
    const directLinkKey = (mode === 'add' ? p123DirectLinkKey : editP123DirectLinkKey).trim();
    const directLinkTtl = mode === 'add' ? p123DirectLinkTtl : editP123DirectLinkTtl;
    const effectiveProxy = (mode === 'add' ? proxyUrl : editProxyUrl).trim();

    if (rootFolderId && !/^\d+$/.test(rootFolderId)) {
      notify.warning('123 云盘根目录 ID 必须为非负数字（默认 0）');
      return;
    }

    if (protocol === 'open_api') {
      if (!(clientId && clientSecret) && !accessToken) {
        notify.warning(
          mode === 'edit'
            ? '校验新凭证需填写完整的 Client ID + Client Secret，或填写新的 Access Token'
            : '请先填写 Client ID 与 Client Secret，或填写 Access Token 再执行校验',
        );
        return;
      }
    } else if (!(webUser && webPassword) && !accessToken) {
      notify.warning(
        mode === 'edit'
          ? '校验新凭证需填写完整的账号密码，或填写新的 Web Access Token'
          : '请先填写手机号/邮箱与密码，或填写 Web Access Token 再执行校验',
      );
      return;
    }

    const payload: Pan123VerifyPayload = {
      protocol,
      root_folder_id: rootFolderId || undefined,
      proxy_url: effectiveProxy || undefined,
    };

    if (protocol === 'open_api') {
      if (clientId) payload.client_id = clientId;
      if (clientSecret) payload.client_secret = clientSecret;
      if (accessToken) payload.access_token = accessToken;
      if (tokenExpiresAt) payload.token_expires_at = tokenExpiresAt;
      payload.use_direct_link = useDirectLink;
      if (useDirectLink) {
        if (directLinkKey) payload.direct_link_key = directLinkKey;
        if (directLinkTtl > 0) payload.direct_link_ttl = Math.round(directLinkTtl);
      }
    } else {
      if (webUser) payload.web_user = webUser;
      if (webPassword) payload.web_password = webPassword;
      if (accessToken) payload.access_token = accessToken;
      if (tokenExpiresAt) payload.token_expires_at = tokenExpiresAt;
    }

    const setVerifying = mode === 'add' ? setP123Verifying : setEditP123Verifying;
    const setResult = mode === 'add' ? setP123VerifyResult : setEditP123VerifyResult;
    const setToken = mode === 'add' ? setP123AccessToken : setEditP123AccessToken;
    const setExpires = mode === 'add' ? setP123TokenExpiresAt : setEditP123TokenExpiresAt;

    setVerifying(true);
    try {
      const res = await api.verifyPan123(payload);
      setResult(res);
      if (res.valid) {
        if (res.access_token && res.access_token.trim()) {
          setToken(res.access_token.trim());
        }
        if (res.token_expires_at && res.token_expires_at.trim()) {
          setExpires(res.token_expires_at.trim());
        }
        const label = res.nickname || (res.uid ? `UID ${res.uid}` : '123 云盘账号');
        notify.success(
          res.access_token
            ? `校验通过：${label}（已自动保存 Access Token）`
            : `校验通过：${label}`,
        );
      } else {
        notify.error('123 云盘凭证校验未通过，请检查填写内容');
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '校验 123 云盘凭证失败');
    } finally {
      setVerifying(false);
    }
  };

  const handleStartOneDriveDevice = async () => {
    if (!odClientId.trim()) {
      notify.warning('请先填写已启用公共客户端流的 Azure Client ID');
      return;
    }
    setOdStarting(true);
    resetOneDriveFlow();
    try {
      const res = await api.startOneDriveDevice({
        region: odRegion,
        tenant_id: odTenantId.trim() || 'common',
        client_id: odClientId.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      setOdSession(res);
      setOdPollStatus('pending');
      setOdPollIntervalSec(Math.max(2, res.interval || 5));
      setOdRemainingSec(Math.max(60, res.expires_in || 900));
      setOdPollMessage(res.message || '等待浏览器中完成登录并输入上方设备码…');
      notify.info('已获取设备码，请在微软登录页输入设备码完成授权');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '获取 OneDrive 设备码失败');
    } finally {
      setOdStarting(false);
    }
  };

  const handleStartOneDriveAuth = async () => {
    if (!odClientId.trim()) {
      notify.warning('请先填写 Azure 应用 Client ID');
      return;
    }
    setOdAuthStarting(true);
    setOdAuthorized(false);
    setOdTokenExpiry('');
    setOdDriveMeta(null);
    try {
      const res = await api.startOneDriveAuth({
        region: odRegion,
        tenant_id: odTenantId.trim() || 'common',
        client_id: odClientId.trim(),
        client_secret: odClientSecret.trim() || undefined,
        redirect_uri: odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI,
        proxy_url: proxyUrl.trim() || undefined,
      });
      setOdAuthSession(res);
      notify.success('已生成微软授权链接，正在打开登录页…');
      void openExternalUrl(res.auth_url);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '生成 OneDrive 授权链接失败');
    } finally {
      setOdAuthStarting(false);
    }
  };

  const handleExchangeOneDriveCode = async () => {
    if (!odAuthSession?.session_id) {
      notify.warning('请先点击「生成微软授权链接」创建授权会话');
      return;
    }
    if (!odCallbackInput.trim()) {
      notify.warning('请粘贴浏览器重定向后的回调 URL 或授权码');
      return;
    }
    setOdExchanging(true);
    try {
      const res = await api.exchangeOneDriveCode({
        session_id: odAuthSession.session_id,
        callback_input: odCallbackInput.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      setOdTokenJson(res.token_json);
      setOdTokenExpiry(res.expiry || '');
      setOdAuthorized(true);
      if (res.drive_id) setOdDriveId(res.drive_id);
      if (res.drive_type) setOdDriveType(res.drive_type);
      if (res.drive_name || res.owner_name || (res.total_bytes ?? 0) > 0) {
        setOdDriveMeta({
          drive_name: res.drive_name,
          owner_name: res.owner_name,
          used_bytes: res.used_bytes,
          total_bytes: res.total_bytes,
        });
      }
      notify.success(
        res.drive_id
          ? `OneDrive Token 换取成功，已自动识别 ${res.drive_type || 'OneDrive'} 网盘`
          : 'OneDrive Token 换取成功并已自动填充',
      );
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '换取 OneDrive Token 失败');
    } finally {
      setOdExchanging(false);
    }
  };

  const handleStartGDriveAuth = async () => {
    if (!gdClientId.trim() || !gdClientSecret.trim()) {
      notify.warning('请先填写 Google Cloud Desktop App 的 Client ID 和 Client Secret');
      return;
    }
    setGdAuthStarting(true);
    setGdExchangedToken('');
    setGdTokenExpiry('');
    try {
      const res = await api.startGDriveAuth({
        client_id: gdClientId.trim(),
        client_secret: gdClientSecret.trim(),
        redirect_uri: GDRIVE_REDIRECT_URI,
      });
      setGdSession(res);
      notify.success('已生成 PKCE 授权链接，正在打开 Google 授权页…');
      void openExternalUrl(res.auth_url);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '生成 Google 授权链接失败');
    } finally {
      setGdAuthStarting(false);
    }
  };

  const handleExchangeGDriveCode = async () => {
    if (!gdSession?.session_id) {
      notify.warning('请先点击「生成 PKCE 授权链接」创建授权会话');
      return;
    }
    if (!gdCallbackInput.trim()) {
      notify.warning('请粘贴浏览器重定向后的 127.0.0.1 回调地址或授权码');
      return;
    }
    setGdExchanging(true);
    try {
      const res = await api.exchangeGDriveCode({
        session_id: gdSession.session_id,
        callback_input: gdCallbackInput.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      setGdExchangedToken(res.token_json);
      setGdTokenExpiry(res.expiry || '');
      notify.success('Google Drive Token 换取成功并已自动填充');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '换取 Google Drive Token 失败');
    } finally {
      setGdExchanging(false);
    }
  };

  const handleFetchSFTPHostKey = async (mode: 'add' | 'edit') => {
    const isEdit = mode === 'edit';
    const host = (isEdit ? editSftpHost : sftpHost).trim();
    const port = (isEdit ? editSftpPort : sftpPort).trim() || '22';
    if (!host) {
      notify.warning('请先填写 SFTP 主机地址');
      return;
    }
    if (!isValidPortString(port)) {
      notify.warning('SFTP 端口必须为 1~65535 之间的整数');
      return;
    }

    const setLoading = isEdit ? setEditSftpHostKeyLoading : setSftpHostKeyLoading;
    const setHostKeys = isEdit ? setEditSftpHostKeys : setSftpHostKeys;
    const setHostKeyInfo = isEdit ? setEditSftpHostKeyInfo : setSftpHostKeyInfo;

    setLoading(true);
    try {
      const res = await api.fetchSFTPHostKey({ host, port });
      setHostKeys(res.known_host_line || res.host_key);
      setHostKeyInfo(res);
      notify.success(`已捕获主机公钥（${res.key_type} · ${res.fingerprint_sha256}）`);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '获取 SFTP 主机公钥失败');
    } finally {
      setLoading(false);
    }
  };

  const handleVerifyS3 = async (mode: 'add' | 'edit') => {
    const isEdit = mode === 'edit';
    const provider = isEdit ? editS3Provider : s3Provider;
    const endpoint = (isEdit ? editS3Endpoint : s3Endpoint).trim();
    const region = (isEdit ? editS3Region : s3Region).trim();
    const bucket = (isEdit ? editS3Bucket : s3Bucket).trim();
    const accessKeyId = (isEdit ? editS3AccessKeyId : s3AccessKeyId).trim();
    const secretAccessKey = isEdit ? editS3SecretAccessKey : s3SecretAccessKey;
    const sessionToken = (isEdit ? editS3SessionToken : s3SessionToken).trim();
    const forcePathStyle = isEdit ? editS3ForcePathStyle : s3ForcePathStyle;
    const insecure = isEdit ? editS3Insecure : s3Insecure;
    const effectiveProxy = (isEdit ? editProxyUrl : proxyUrl).trim();

    if (provider !== 'AWS' && !endpoint) {
      notify.warning('非 AWS S3 厂商请先填写 Endpoint URL');
      return;
    }
    if (!bucket) {
      notify.warning('请先填写存储桶名称 (Bucket)');
      return;
    }
    if (!accessKeyId) {
      notify.warning('请先填写 Access Key ID');
      return;
    }
    if (!secretAccessKey) {
      notify.warning(
        isEdit
          ? '验证存储桶连通性需填写 Secret Access Key（或直接保存后点击卡片上的「测试连通性」）'
          : '请先填写 Secret Access Key',
      );
      return;
    }

    const payload: S3VerifyPayload = {
      provider: provider || undefined,
      endpoint: endpoint || undefined,
      region: region || undefined,
      bucket,
      access_key_id: accessKeyId,
      secret_access_key: secretAccessKey,
      session_token: sessionToken || undefined,
      force_path_style: forcePathStyle || undefined,
      insecure_skip_verify: insecure,
      proxy_url: effectiveProxy || undefined,
    };

    const setVerifying = isEdit ? setEditS3Verifying : setS3Verifying;
    const setResult = isEdit ? setEditS3VerifyResult : setS3VerifyResult;

    setVerifying(true);
    try {
      const res = await api.verifyS3(payload);
      setResult(res);
      if (res.valid) {
        notify.success(`存储桶连通正常：${res.bucket}${res.region ? ` (${res.region})` : ''}`);
      } else {
        notify.error('S3 存储桶连通性验证失败，请检查 Endpoint、Bucket 与密钥权限');
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '验证 S3 存储桶连通性失败');
    } finally {
      setVerifying(false);
    }
  };

  const handleSubmit = () => {
    const trimmedName = name.trim();
    if (!trimmedName) {
      notify.warning('请填写网盘名称');
      return;
    }

    const config: Record<string, string> = {};

    if (driver === 'webdav') {
      if (!wdUrl.trim()) {
        notify.warning('请填写 WebDAV 服务地址');
        return;
      }
      config.url = wdUrl.trim();
      config.vendor = wdVendor;
      if (wdUser.trim()) config.user = wdUser.trim();
      if (wdPass) config.pass = wdPass;
      config.insecure_skip_verify = wdInsecure ? 'true' : 'false';
    } else if (driver === 'quark') {
      if (!quarkCookie.trim()) {
        notify.warning('请先使用夸克 App 扫码登录，或粘贴夸克网盘浏览器 Cookie');
        return;
      }
      config.cookie = quarkCookie.trim();
      if (quarkRootFolderId.trim()) {
        config.root_folder_id = quarkRootFolderId.trim();
      }
    } else if (driver === 'uc') {
      if (!ucCookie.trim()) {
        notify.warning('请粘贴 UC 网盘浏览器 Cookie');
        return;
      }
      config.cookie = ucCookie.trim();
      if (ucRootFolderId.trim()) {
        config.root_folder_id = ucRootFolderId.trim();
      }
    } else if (driver === 'pan123') {
      const trimmedRoot = p123RootFolderId.trim();
      if (trimmedRoot && !/^\d+$/.test(trimmedRoot)) {
        notify.warning('123 云盘根目录 ID 必须为非负数字（默认 0）');
        return;
      }
      config.protocol = p123Protocol;
      if (p123Protocol === 'open_api') {
        if (!(p123ClientId.trim() && p123ClientSecret.trim()) && !p123AccessToken.trim()) {
          notify.warning('请填写 123 云盘开放平台 Client ID 与 Client Secret，或直接填写 Access Token');
          return;
        }
        if (p123ClientId.trim()) config.client_id = p123ClientId.trim();
        if (p123ClientSecret.trim()) config.client_secret = p123ClientSecret.trim();
        if (p123AccessToken.trim()) config.access_token = p123AccessToken.trim();
        if (p123TokenExpiresAt.trim()) config.token_expires_at = p123TokenExpiresAt.trim();
        config.use_direct_link = p123UseDirectLink ? 'true' : 'false';
        if (p123UseDirectLink) {
          if (p123DirectLinkKey.trim()) config.direct_link_key = p123DirectLinkKey.trim();
          config.direct_link_ttl = String(Math.max(1, Math.round(p123DirectLinkTtl || 30)));
        }
      } else {
        if (!(p123WebUser.trim() && p123WebPassword) && !p123AccessToken.trim()) {
          notify.warning('请填写 123 云盘手机号/邮箱与登录密码，或直接填写 Web Access Token');
          return;
        }
        if (p123WebUser.trim()) config.web_user = p123WebUser.trim();
        if (p123WebPassword) config.web_password = p123WebPassword;
        if (p123AccessToken.trim()) config.access_token = p123AccessToken.trim();
        if (p123TokenExpiresAt.trim()) config.token_expires_at = p123TokenExpiresAt.trim();
      }
      if (trimmedRoot) config.root_folder_id = trimmedRoot;
      config.upload_concurrency = String(Math.min(8, Math.max(1, Math.round(p123UploadConcurrency || 3))));
    } else if (driver === 'onedrive') {
      const normalizedToken = extractTokenJsonString(odTokenJson);
      if (!odTokenJson.trim()) {
        notify.warning('请先完成 OneDrive 授权换取 Token，或手动粘贴 Token JSON');
        return;
      }
      if (!normalizedToken) {
        notify.warning('OneDrive Token JSON 格式不正确，请检查粘贴内容');
        return;
      }
      config.region = odRegion;
      config.auth_flow = odTab;
      if (odClientId.trim()) config.client_id = odClientId.trim();
      // Device Code Flow is a public client flow; omit client_secret to avoid AADSTS700025 on refresh.
      if (odTab !== 'device_code' && odClientSecret.trim()) {
        config.client_secret = odClientSecret.trim();
      }
      if (odTenantId.trim()) config.tenant_id = odTenantId.trim();
      if (odTab === 'auth_code') {
        config.redirect_uri = odAuthSession?.redirect_uri || odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI;
      }
      if (odDriveId.trim()) config.drive_id = odDriveId.trim();
      if (odDriveType.trim()) config.drive_type = odDriveType.trim();
      config.token = normalizedToken;
    } else if (driver === 'gdrive') {
      if (gdTab === 'byoc') {
        if (!gdClientId.trim() || !gdClientSecret.trim()) {
          notify.warning('请填写 Google Cloud Desktop App 的 Client ID 和 Client Secret');
          return;
        }
        config.auth_mode = 'byoc_desktop';
        config.client_id = gdClientId.trim();
        config.client_secret = gdClientSecret.trim();
        config.redirect_uri = gdSession?.redirect_uri || GDRIVE_REDIRECT_URI;
        if (gdExchangedToken.trim()) {
          config.token = gdExchangedToken.trim();
        } else if (gdCallbackInput.trim()) {
          config.callback_url = gdCallbackInput.trim();
          if (parsedGdCode) {
            config.auth_code = parsedGdCode;
          }
        }
      } else {
        if (!gdRcloneToken.trim()) {
          notify.warning('请粘贴 rclone authorize "drive" 输出的 Token JSON');
          return;
        }
        try {
          JSON.parse(gdRcloneToken.trim());
        } catch {
          notify.warning('粘贴的 rclone Token 不是合法 JSON，请完整复制花括号内容');
          return;
        }
        config.auth_mode = 'rclone_token';
        config.token = gdRcloneToken.trim();
      }
    } else if (driver === 'sftp') {
      const host = sftpHost.trim();
      const port = sftpPort.trim() || '22';
      const user = sftpUser.trim();
      if (!host) {
        notify.warning('请填写 SFTP 主机地址');
        return;
      }
      if (!isValidPortString(port)) {
        notify.warning('SFTP 端口必须为 1~65535 之间的整数');
        return;
      }
      if (!user) {
        notify.warning('请填写 SFTP 用户名');
        return;
      }
      const usePass = sftpAuthMode === 'password' || sftpAuthMode === 'both';
      const useKey = sftpAuthMode === 'key' || sftpAuthMode === 'both';
      if (sftpAuthMode === 'password' && !sftpPass) {
        notify.warning('请填写 SSH 登录密码');
        return;
      }
      if (sftpAuthMode === 'key' && !sftpKeyPem.trim()) {
        notify.warning('请粘贴 PEM 格式私钥');
        return;
      }
      if (sftpAuthMode === 'both' && !sftpPass && !sftpKeyPem.trim()) {
        notify.warning('请至少填写 SSH 密码或 PEM 私钥之一');
        return;
      }
      config.host = host;
      config.port = port;
      config.user = user;
      if (usePass && sftpPass) config.pass = sftpPass;
      if (useKey && sftpKeyPem.trim()) {
        config.key_pem = sftpKeyPem.trim();
        if (sftpKeyFilePass) config.key_file_pass = sftpKeyFilePass;
      }
      if (sftpHostKeys.trim()) {
        config.host_keys = sftpHostKeys.trim();
      }
    } else if (driver === 'smb') {
      const host = smbHost.trim();
      const port = smbPort.trim() || '445';
      if (!host) {
        notify.warning('请填写 SMB 服务器地址 / IP');
        return;
      }
      if (!isValidPortString(port)) {
        notify.warning('SMB 端口必须为 1~65535 之间的整数');
        return;
      }
      config.host = host;
      config.port = port;
      if (smbUser.trim()) config.user = smbUser.trim();
      if (smbPass) config.pass = smbPass;
      config.domain = smbDomain.trim() || 'WORKGROUP';
      if (smbSpn.trim()) config.spn = smbSpn.trim();
      config.hide_special_share = smbHideSpecialShare ? 'true' : 'false';
      config.case_insensitive = smbCaseInsensitive ? 'true' : 'false';
    } else if (driver === 's3') {
      const endpoint = s3Endpoint.trim();
      const region = s3Region.trim() || (s3Provider === 'Cloudflare' ? 'auto' : 'us-east-1');
      const bucket = s3Bucket.trim();
      const accessKeyId = s3AccessKeyId.trim();
      if (s3Provider !== 'AWS' && !endpoint) {
        notify.warning('非 AWS S3 厂商请填写 Endpoint URL');
        return;
      }
      if (!bucket) {
        notify.warning('请填写 S3 存储桶名称 (Bucket)');
        return;
      }
      if (!accessKeyId) {
        notify.warning('请填写 Access Key ID');
        return;
      }
      if (!s3SecretAccessKey) {
        notify.warning('请填写 Secret Access Key');
        return;
      }
      config.provider = s3Provider;
      if (endpoint) config.endpoint = endpoint;
      config.region = region;
      config.bucket = bucket;
      config.access_key_id = accessKeyId;
      config.secret_access_key = s3SecretAccessKey;
      if (s3SessionToken.trim()) config.session_token = s3SessionToken.trim();
      if (s3ForcePathStyle) config.force_path_style = s3ForcePathStyle;
      if (s3ChunkSize.trim()) config.chunk_size = s3ChunkSize.trim();
      if (s3StorageClass.trim()) config.storage_class = s3StorageClass.trim();
      if (s3Sse.trim()) config.server_side_encryption = s3Sse.trim();
      config.insecure_skip_verify = s3Insecure ? 'true' : 'false';
    }

    let cryptConfig: Record<string, string> | undefined;
    if (cryptEnabled) {
      if (!cryptPassword) {
        notify.warning('启用客户端加密时必须设置加密密码');
        return;
      }
      if (!cryptBackupConfirmed) {
        notify.warning('请勾选确认「已妥善备份加密密码与盐值」后再保存');
        return;
      }
      cryptConfig = {
        filename_encryption: cryptFilenameEnc,
        password: cryptPassword,
        password2: cryptPassword2,
      };
    }

    const defaultQps = getDefaultQpsForDriver(driver);
    createMutation.mutate({
      name: trimmedName,
      driver,
      config,
      proxy_url: proxyUrl.trim(),
      rate_limit_qps: defaultQps > 0 ? (rateLimitQps > 0 ? rateLimitQps : defaultQps) : Math.max(0, rateLimitQps),
      crypt_enabled: cryptEnabled,
      crypt_config: cryptConfig,
    });
  };

  const handleEditSubmit = () => {
    if (!editingRemote) return;
    const trimmedName = editName.trim();
    if (!trimmedName) {
      notify.warning('网盘名称不能为空');
      return;
    }

    const config: Record<string, string> = {};
    const drv = editingRemote.driver;

    if (drv === 'webdav') {
      if (!editWdUrl.trim()) {
        notify.warning('WebDAV 服务地址不能为空');
        return;
      }
      config.url = editWdUrl.trim();
      config.vendor = editWdVendor;
      config.user = editWdUser.trim();
      config.insecure_skip_verify = editWdInsecure ? 'true' : 'false';
      if (editWdPass) {
        config.pass = editWdPass;
      }
    } else if (drv === 'quark') {
      if (editQuarkCookie.trim()) {
        config.cookie = editQuarkCookie.trim();
      }
      const nextRoot = editQuarkRootFolderId.trim();
      if (nextRoot) {
        config.root_folder_id = nextRoot;
      } else if (editingRemote.config?.root_folder_id) {
        config.root_folder_id = '0';
      }
    } else if (drv === 'uc') {
      if (editUcCookie.trim()) {
        config.cookie = editUcCookie.trim();
      }
      const nextRoot = editUcRootFolderId.trim();
      if (nextRoot) {
        config.root_folder_id = nextRoot;
      } else if (editingRemote.config?.root_folder_id) {
        config.root_folder_id = '0';
      }
    } else if (drv === 'pan123') {
      const nextRoot = editP123RootFolderId.trim();
      if (nextRoot && !/^\d+$/.test(nextRoot)) {
        notify.warning('123 云盘根目录 ID 必须为非负数字（默认 0）');
        return;
      }
      config.protocol = editP123Protocol;
      if (editP123Protocol === 'open_api') {
        if (editP123ClientId.trim()) config.client_id = editP123ClientId.trim();
        if (editP123ClientSecret.trim()) config.client_secret = editP123ClientSecret.trim();
        if (editP123AccessToken.trim()) {
          config.access_token = editP123AccessToken.trim();
          if (editP123TokenExpiresAt.trim()) config.token_expires_at = editP123TokenExpiresAt.trim();
        }
        config.use_direct_link = editP123UseDirectLink ? 'true' : 'false';
        if (editP123UseDirectLink) {
          if (editP123DirectLinkKey.trim()) config.direct_link_key = editP123DirectLinkKey.trim();
          config.direct_link_ttl = String(Math.max(1, Math.round(editP123DirectLinkTtl || 30)));
        }
      } else {
        if (editP123WebUser.trim()) config.web_user = editP123WebUser.trim();
        if (editP123WebPassword) config.web_password = editP123WebPassword;
        if (editP123AccessToken.trim()) {
          config.access_token = editP123AccessToken.trim();
          if (editP123TokenExpiresAt.trim()) config.token_expires_at = editP123TokenExpiresAt.trim();
        }
      }
      if (nextRoot) {
        config.root_folder_id = nextRoot;
      } else if (editingRemote.config?.root_folder_id) {
        config.root_folder_id = '0';
      }
      config.upload_concurrency = String(Math.min(8, Math.max(1, Math.round(editP123UploadConcurrency || 3))));
    } else if (drv === 'onedrive') {
      config.region = editOdRegion;
      if (editOdClientId.trim()) config.client_id = editOdClientId.trim();
      if (editOdClientSecret.trim()) config.client_secret = editOdClientSecret.trim();
      if (editOdTenantId.trim()) config.tenant_id = editOdTenantId.trim();
      if (editOdDriveId.trim()) config.drive_id = editOdDriveId.trim();
      if (editOdDriveType.trim()) config.drive_type = editOdDriveType.trim();
      if (editOdTokenJson.trim()) {
        const normalizedToken = extractTokenJsonString(editOdTokenJson);
        if (!normalizedToken) {
          notify.warning('新填写的 OneDrive Token JSON 格式不合法');
          return;
        }
        config.token = normalizedToken;
      }
    } else if (drv === 'gdrive') {
      if (editGdClientId.trim()) config.client_id = editGdClientId.trim();
      if (editGdClientSecret.trim()) config.client_secret = editGdClientSecret.trim();
      if (editGdTokenJson.trim()) {
        try {
          JSON.parse(editGdTokenJson.trim());
        } catch {
          notify.warning('新填写的 Google Drive Token JSON 格式不合法');
          return;
        }
        config.token = editGdTokenJson.trim();
      }
    } else if (drv === 'sftp') {
      const host = editSftpHost.trim();
      const port = editSftpPort.trim() || '22';
      const user = editSftpUser.trim();
      if (!host) {
        notify.warning('SFTP 主机地址不能为空');
        return;
      }
      if (!isValidPortString(port)) {
        notify.warning('SFTP 端口必须为 1~65535 之间的整数');
        return;
      }
      if (!user) {
        notify.warning('SFTP 用户名不能为空');
        return;
      }
      config.host = host;
      config.port = port;
      config.user = user;
      config.host_keys = editSftpHostKeys.trim();
      if (editSftpPass) config.pass = editSftpPass;
      if (editSftpKeyPem.trim()) config.key_pem = editSftpKeyPem.trim();
      if (editSftpKeyFilePass) config.key_file_pass = editSftpKeyFilePass;
    } else if (drv === 'smb') {
      const host = editSmbHost.trim();
      const port = editSmbPort.trim() || '445';
      if (!host) {
        notify.warning('SMB 服务器地址不能为空');
        return;
      }
      if (!isValidPortString(port)) {
        notify.warning('SMB 端口必须为 1~65535 之间的整数');
        return;
      }
      config.host = host;
      config.port = port;
      config.user = editSmbUser.trim();
      config.domain = editSmbDomain.trim() || 'WORKGROUP';
      config.spn = editSmbSpn.trim();
      config.hide_special_share = editSmbHideSpecialShare ? 'true' : 'false';
      config.case_insensitive = editSmbCaseInsensitive ? 'true' : 'false';
      if (editSmbPass) config.pass = editSmbPass;
    } else if (drv === 's3') {
      const endpoint = editS3Endpoint.trim();
      const region = editS3Region.trim() || (editS3Provider === 'Cloudflare' ? 'auto' : 'us-east-1');
      const bucket = editS3Bucket.trim();
      const accessKeyId = editS3AccessKeyId.trim();
      if (editS3Provider !== 'AWS' && !endpoint) {
        notify.warning('非 AWS S3 厂商请填写 Endpoint URL');
        return;
      }
      if (!bucket) {
        notify.warning('S3 存储桶名称 (Bucket) 不能为空');
        return;
      }
      if (!accessKeyId) {
        notify.warning('Access Key ID 不能为空');
        return;
      }
      config.provider = editS3Provider;
      config.endpoint = endpoint;
      config.region = region;
      config.bucket = bucket;
      config.access_key_id = accessKeyId;
      config.force_path_style = editS3ForcePathStyle;
      config.chunk_size = editS3ChunkSize.trim() || '8M';
      config.storage_class = editS3StorageClass.trim();
      config.server_side_encryption = editS3Sse.trim();
      config.insecure_skip_verify = editS3Insecure ? 'true' : 'false';
      if (editS3SecretAccessKey) config.secret_access_key = editS3SecretAccessKey;
      if (editS3SessionToken.trim()) config.session_token = editS3SessionToken.trim();
    }

    const defaultQps = getDefaultQpsForDriver(drv);
    updateMutation.mutate({
      id: editingRemote.id,
      payload: {
        name: trimmedName,
        proxy_url: editProxyUrl.trim(),
        rate_limit_qps:
          defaultQps > 0
            ? editRateLimitQps > 0
              ? editRateLimitQps
              : defaultQps
            : Math.max(0, editRateLimitQps),
        ...(Object.keys(config).length > 0 ? { config } : {}),
      },
    });
  };

  const renderQuarkVerifyPanel = (
    result: QuarkVerifyResult | null,
    provider: 'quark' | 'uc' = 'quark',
  ) => {
    if (!result || !result.valid) return null;
    const isUC = provider === 'uc';
    const percent =
      result.total_capacity > 0
        ? Math.min(100, Math.round((result.use_capacity / result.total_capacity) * 100))
        : 0;
    return (
      <Card
        style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
        bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
      >
        <div className="fn-field-header">
          <div className="fn-inline-actions">
            <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
            <Text strong>{result.nickname || (isUC ? 'UC 账号' : '夸克账号')}</Text>
            {result.member_type && (
              <Tag size="small" color="amber" type="light">
                {result.member_type}
              </Tag>
            )}
          </div>
          <Text type="secondary" size="small" className="fn-mono">
            {formatBytes(result.use_capacity)} / {formatBytes(result.total_capacity)} ({percent}%)
          </Text>
        </div>
        <Progress
          percent={percent}
          size="small"
          stroke={percent > 90 ? 'var(--semi-color-danger)' : 'var(--semi-color-primary)'}
          aria-label={isUC ? 'UC 网盘容量使用率' : '夸克网盘容量使用率'}
        />
        {result.refreshed_cookie && (
          <Text type="success" size="small">
            已自动同步服务端下发的新 Cookie（__puus）至上方输入框
          </Text>
        )}
      </Card>
    );
  };

  const renderPan123VerifyPanel = (result: Pan123VerifyResult | null) => {
    if (!result || !result.valid) return null;
    const percent =
      result.total_bytes > 0
        ? Math.min(100, Math.round((result.used_bytes / result.total_bytes) * 100))
        : 0;
    return (
      <Card
        style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
        bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
      >
        <div className="fn-field-header">
          <div className="fn-inline-actions">
            <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
            <Text strong>{result.nickname || '123 云盘账号'}</Text>
            {result.uid > 0 && (
              <Tag size="small" color="indigo" type="light" className="fn-mono">
                UID: {result.uid}
              </Tag>
            )}
          </div>
          <Text type="secondary" size="small" className="fn-mono">
            {formatBytes(result.used_bytes)} / {formatBytes(result.total_bytes)} ({percent}%)
          </Text>
        </div>
        <Progress
          percent={percent}
          size="small"
          stroke={percent > 90 ? 'var(--semi-color-danger)' : 'var(--semi-color-primary)'}
          aria-label="123 云盘容量使用率"
        />
        <div className="fn-field-header">
          <Text type="tertiary" size="small" className="fn-mono">
            剩余空间：{formatBytes(result.free_bytes)}
          </Text>
          {result.access_token && (
            <Text type="success" size="small">
              已同步 Access Token{result.token_expires_at ? `（至 ${result.token_expires_at}）` : ''}
            </Text>
          )}
        </div>
      </Card>
    );
  };

  const renderQuarkQRTab = (mode: 'add' | 'edit') => {
    const qr = mode === 'add' ? addQuarkQr : editQuarkQr;
    const currentCookie = mode === 'add' ? quarkCookie : editQuarkCookie;
    const verifying = mode === 'add' ? quarkVerifying : editQuarkVerifying;
    const verifyResult = mode === 'add' ? quarkVerifyResult : editQuarkVerifyResult;

    return (
      <div className="fn-form-section" style={{ paddingTop: 10 }}>
        <Card
          style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
          bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <div className="fn-field-header">
            <span className="fn-section-title">
              <IconQrCode style={{ color: 'var(--semi-color-primary)' }} />
              <span>夸克 App 扫码登录</span>
              {mode === 'add' && (
                <Tag size="small" color="orange" type="light">
                  默认限频 2.0 QPS
                </Tag>
              )}
            </span>
            <div className="fn-inline-actions">
              {qr.status === 'confirmed' && (
                <Tag size="small" color="green" type="solid" prefixIcon={<IconTickCircle />}>
                  已获取 Cookie
                </Tag>
              )}
              <Button
                size="small"
                type={qr.status === 'idle' || qr.status === 'expired' || qr.status === 'error' ? 'primary' : 'tertiary'}
                theme={qr.status === 'idle' || qr.status === 'expired' || qr.status === 'error' ? 'solid' : 'light'}
                icon={qr.session || qr.status === 'expired' || qr.status === 'error' ? <IconRefresh /> : <IconQrCode />}
                loading={qr.starting}
                onClick={() => void qr.start()}
              >
                {qr.status === 'idle'
                  ? '获取登录二维码'
                  : qr.status === 'confirmed'
                    ? '重新扫码'
                    : '刷新二维码'}
              </Button>
            </div>
          </div>

          {qr.starting ? (
            <div style={{ padding: '20px 0', textAlign: 'center' }}>
              <Spin size="small" tip="正在获取夸克登录二维码..." />
            </div>
          ) : qr.status === 'confirmed' ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              <div className="fn-field-header">
                <div className="fn-inline-actions">
                  <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                  <Text strong type="success">
                    {qr.nickname ? `已登录账号：${qr.nickname}` : '扫码登录成功'}
                  </Text>
                </div>
                <Button
                  size="small"
                  type="primary"
                  theme="light"
                  icon={<IconCheckCircleStroked />}
                  loading={verifying}
                  disabled={!currentCookie.trim()}
                  onClick={() => handleVerifyQuarkOrUCCookie(mode, 'quark')}
                >
                  校验并查看容量
                </Button>
              </div>
              <Text size="small" type="secondary">
                {mode === 'add'
                  ? '夸克登录态 Cookie 已自动填入，可直接点击下方「保存网盘配置」，或切换至「手动 Cookie」查看详情。'
                  : '新 Cookie 已自动填入，点击下方「保存更新」即可立即生效并恢复同步。'}
              </Text>
            </div>
          ) : qr.session ? (
            <div className="fn-qr-box">
              <div className={`fn-qr-image-wrap ${qr.status === 'expired' ? 'expired' : ''}`}>
                <img
                  src={qr.session.qr_code_image}
                  alt="夸克 App 扫码登录二维码"
                  className="fn-qr-image"
                />
                {qr.status === 'expired' && (
                  <div className="fn-qr-overlay">
                    <Button
                      size="small"
                      type="primary"
                      theme="solid"
                      icon={<IconRefresh />}
                      onClick={() => void qr.start()}
                    >
                      刷新二维码
                    </Button>
                  </div>
                )}
              </div>

              <div className="fn-qr-info">
                <div className="fn-inline-actions">
                  {qr.status === 'waiting' && (
                    <>
                      <Spin size="small" />
                      <Tag size="small" color="blue" type="light">
                        等待扫码确认
                      </Tag>
                      <Tag size="small" color="amber" type="light" className="fn-mono">
                        剩余 {formatCountdown(qr.remainingSec)}
                      </Tag>
                    </>
                  )}
                  {qr.status === 'expired' && (
                    <Tag size="small" color="red" type="light">
                      二维码已过期
                    </Tag>
                  )}
                </div>

                <Text size="small" strong={qr.status === 'waiting'}>
                  {qr.message || '请使用夸克 App 扫描二维码并在手机上确认'}
                </Text>

                <Text size="small" type="tertiary">
                  打开手机「夸克 App」→ 点击右上角扫一扫 → 扫描左侧二维码并在手机端点击「确认登录」。
                </Text>
              </div>
            </div>
          ) : qr.status === 'error' ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
              <span className="fn-field-hint-danger">
                获取二维码失败：{qr.message || '请检查网络连接或代理配置后重试'}
              </span>
            </div>
          ) : (
            <Text size="small" type="secondary">
              {mode === 'add'
                ? '点击「获取登录二维码」，使用手机夸克 App 扫码确认即可自动填入 Cookie，无需手动抓包。'
                : '点击「获取登录二维码」扫码即可快速续期；如仅修改名称或根目录，留空保存将保留原 Cookie。'}
            </Text>
          )}
        </Card>

        {renderQuarkVerifyPanel(verifyResult, 'quark')}
      </div>
    );
  };

  const renderPan123Form = (mode: 'add' | 'edit') => {
    const isEdit = mode === 'edit';
    const protocol = isEdit ? editP123Protocol : p123Protocol;
    const setProtocol = isEdit ? setEditP123Protocol : setP123Protocol;
    const clientId = isEdit ? editP123ClientId : p123ClientId;
    const setClientId = isEdit ? setEditP123ClientId : setP123ClientId;
    const clientSecret = isEdit ? editP123ClientSecret : p123ClientSecret;
    const setClientSecret = isEdit ? setEditP123ClientSecret : setP123ClientSecret;
    const accessToken = isEdit ? editP123AccessToken : p123AccessToken;
    const setAccessToken = isEdit ? setEditP123AccessToken : setP123AccessToken;
    const tokenExpiresAt = isEdit ? editP123TokenExpiresAt : p123TokenExpiresAt;
    const setTokenExpiresAt = isEdit ? setEditP123TokenExpiresAt : setP123TokenExpiresAt;
    const webUser = isEdit ? editP123WebUser : p123WebUser;
    const setWebUser = isEdit ? setEditP123WebUser : setP123WebUser;
    const webPassword = isEdit ? editP123WebPassword : p123WebPassword;
    const setWebPassword = isEdit ? setEditP123WebPassword : setP123WebPassword;
    const rootFolderId = isEdit ? editP123RootFolderId : p123RootFolderId;
    const setRootFolderId = isEdit ? setEditP123RootFolderId : setP123RootFolderId;
    const uploadConcurrency = isEdit ? editP123UploadConcurrency : p123UploadConcurrency;
    const setUploadConcurrency = isEdit ? setEditP123UploadConcurrency : setP123UploadConcurrency;
    const useDirectLink = isEdit ? editP123UseDirectLink : p123UseDirectLink;
    const setUseDirectLink = isEdit ? setEditP123UseDirectLink : setP123UseDirectLink;
    const directLinkKey = isEdit ? editP123DirectLinkKey : p123DirectLinkKey;
    const setDirectLinkKey = isEdit ? setEditP123DirectLinkKey : setP123DirectLinkKey;
    const directLinkTtl = isEdit ? editP123DirectLinkTtl : p123DirectLinkTtl;
    const setDirectLinkTtl = isEdit ? setEditP123DirectLinkTtl : setP123DirectLinkTtl;
    const verifying = isEdit ? editP123Verifying : p123Verifying;
    const verifyResult = isEdit ? editP123VerifyResult : p123VerifyResult;
    const clearVerifyResult = () => {
      if (verifyResult) {
        if (isEdit) {
          setEditP123VerifyResult(null);
        } else {
          setP123VerifyResult(null);
        }
      }
    };

    return (
      <div className="fn-form-section">
        <div className="fn-field">
          <div className="fn-field-header">
            <label className="fn-field-label">
              接入协议
              {!isEdit && (
                <Tag size="small" color="indigo" type="light">
                  默认限频 3.0 QPS
                </Tag>
              )}
            </label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={verifying}
              onClick={() => handleVerifyPan123(mode)}
            >
              校验凭证并查看配额
            </Button>
          </div>
          <RadioGroup
            type="button"
            value={protocol}
            onChange={(e) => {
              setProtocol(e.target.value as 'open_api' | 'web');
              clearVerifyResult();
            }}
          >
            <Radio value="open_api">开放平台 OpenAPI（推荐）</Radio>
            <Radio value="web">个人盘 Web 协议</Radio>
          </RadioGroup>
        </div>

        {protocol === 'open_api' ? (
          <div className="fn-form-section">
            <div className="fn-two-col">
              <div className="fn-field">
                <label className="fn-field-label">Client ID</label>
                <Input
                  value={clientId}
                  onChange={(val) => {
                    setClientId(val);
                    clearVerifyResult();
                  }}
                  placeholder={isEdit ? '留空保持不变' : '123 云盘开放平台 Client ID'}
                />
              </div>
              <div className="fn-field">
                <label className="fn-field-label">
                  Client Secret{isEdit ? '（留空保持不变）' : ''}
                </label>
                <Input
                  mode="password"
                  value={clientSecret}
                  onChange={(val) => {
                    setClientSecret(val);
                    clearVerifyResult();
                  }}
                  placeholder={isEdit ? '留空保持原有 Secret' : '将加密保存并自动刷新 Token'}
                />
              </div>
            </div>

            <div className="fn-field">
              <div className="fn-field-header">
                <label className="fn-field-label">
                  Access Token（可选，填写 Client ID/Secret 时可留空）
                </label>
                {tokenExpiresAt && (
                  <Tag size="small" color="green" type="light" className="fn-mono">
                    有效期至 {tokenExpiresAt}
                  </Tag>
                )}
              </div>
              <Input
                mode="password"
                className="fn-mono"
                value={accessToken}
                onChange={(val) => {
                  setAccessToken(val);
                  setTokenExpiresAt('');
                  clearVerifyResult();
                }}
                placeholder={
                  isEdit
                    ? '留空保持原有 Token 不变'
                    : '留空则自动通过 Client ID/Secret 换取，或粘贴已有静态 Token'
                }
              />
              <span className="fn-field-hint">
                推荐使用 <code>Client ID + Client Secret</code> 自动签发并续期官方 OpenAPI Token，稳定且免手动维护。
              </span>
            </div>
          </div>
        ) : (
          <div className="fn-form-section">
            <div className="fn-two-col">
              <div className="fn-field">
                <label className="fn-field-label">手机号或邮箱 (web_user)</label>
                <Input
                  value={webUser}
                  onChange={(val) => {
                    setWebUser(val);
                    clearVerifyResult();
                  }}
                  placeholder={isEdit ? '留空保持不变' : '123 云盘账号手机号或邮箱'}
                />
              </div>
              <div className="fn-field">
                <label className="fn-field-label">
                  登录密码 (web_password){isEdit ? '（留空保持不变）' : ''}
                </label>
                <Input
                  mode="password"
                  value={webPassword}
                  onChange={(val) => {
                    setWebPassword(val);
                    clearVerifyResult();
                  }}
                  placeholder={isEdit ? '留空保持原有密码' : '将加密保存'}
                />
              </div>
            </div>

            <div className="fn-field">
              <div className="fn-field-header">
                <label className="fn-field-label">Web Access Token（可选，可替代账号密码）</label>
                {tokenExpiresAt && (
                  <Tag size="small" color="green" type="light" className="fn-mono">
                    有效期至 {tokenExpiresAt}
                  </Tag>
                )}
              </div>
              <Input
                mode="password"
                className="fn-mono"
                value={accessToken}
                onChange={(val) => {
                  setAccessToken(val);
                  setTokenExpiresAt('');
                  clearVerifyResult();
                }}
                placeholder={
                  isEdit
                    ? '留空保持原有 Token 不变'
                    : '可选：粘贴网页端登录后的 Authorization Token'
                }
              />
              <span className="fn-field-hint-warn">
                提示：若账号触发短信/微信安全验证，请先在官方网页登录并填写 Web Access Token。
              </span>
            </div>
          </div>
        )}

        {renderPan123VerifyPanel(verifyResult)}

        <Card
          style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
          bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">根目录 ID（可选，默认 0）</label>
              <Input
                className="fn-mono"
                value={rootFolderId}
                onChange={setRootFolderId}
                placeholder="0（纯数字目录 ID，留空为根目录）"
              />
            </div>
            <div className="fn-field">
              <label className="fn-field-label">分片上传并发数（1~8）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={1}
                max={8}
                step={1}
                value={uploadConcurrency}
                onChange={(val) => setUploadConcurrency(Math.min(8, Math.max(1, Number(val) || 3)))}
              />
            </div>
          </div>

          {protocol === 'open_api' && (
            <>
              <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
                <Switch checked={useDirectLink} onChange={setUseDirectLink} size="small" />
                <Text size="small">启用直链空间下载（use_direct_link，适合已开通直链流量的开放平台账号）</Text>
              </div>
              {useDirectLink && (
                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">
                      直链鉴权密钥 (direct_link_key){isEdit ? '（留空保持不变）' : ''}
                    </label>
                    <Input
                      mode="password"
                      value={directLinkKey}
                      onChange={setDirectLinkKey}
                      placeholder={isEdit ? '留空保持原有密钥' : '可选，未开启鉴权可留空'}
                    />
                  </div>
                  <div className="fn-field">
                    <label className="fn-field-label">直链有效期（分钟）</label>
                    <InputNumber
                      style={{ width: '100%' }}
                      min={1}
                      max={1440}
                      step={5}
                      value={directLinkTtl}
                      onChange={(val) => setDirectLinkTtl(Math.max(1, Number(val) || 30))}
                    />
                  </div>
                </div>
              )}
            </>
          )}
        </Card>
      </div>
    );
  };

  const renderS3VerifyPanel = (result: S3VerifyResult | null) => {
    if (!result || !result.valid) return null;
    return (
      <Card
        style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
        bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
      >
        <div className="fn-field-header">
          <div className="fn-inline-actions">
            <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
            <Text strong>存储桶连通正常：{result.bucket}</Text>
            {result.region && (
              <Tag size="small" color="light-blue" type="light" className="fn-mono">
                {result.region}
              </Tag>
            )}
          </div>
          <Tag size="small" color="green" type="light">
            已验证
          </Tag>
        </div>
        {result.endpoint && (
          <Text type="tertiary" size="small" className="fn-mono" style={{ wordBreak: 'break-all' }}>
            Endpoint: {result.endpoint}
          </Text>
        )}
      </Card>
    );
  };

  const renderSftpForm = (mode: 'add' | 'edit') => {
    const isEdit = mode === 'edit';
    const host = isEdit ? editSftpHost : sftpHost;
    const setHost = isEdit ? setEditSftpHost : setSftpHost;
    const port = isEdit ? editSftpPort : sftpPort;
    const setPort = isEdit ? setEditSftpPort : setSftpPort;
    const user = isEdit ? editSftpUser : sftpUser;
    const setUser = isEdit ? setEditSftpUser : setSftpUser;
    const authMode = isEdit ? editSftpAuthMode : sftpAuthMode;
    const setAuthMode = isEdit ? setEditSftpAuthMode : setSftpAuthMode;
    const pass = isEdit ? editSftpPass : sftpPass;
    const setPass = isEdit ? setEditSftpPass : setSftpPass;
    const keyPem = isEdit ? editSftpKeyPem : sftpKeyPem;
    const setKeyPem = isEdit ? setEditSftpKeyPem : setSftpKeyPem;
    const keyFilePass = isEdit ? editSftpKeyFilePass : sftpKeyFilePass;
    const setKeyFilePass = isEdit ? setEditSftpKeyFilePass : setSftpKeyFilePass;
    const hostKeys = isEdit ? editSftpHostKeys : sftpHostKeys;
    const setHostKeys = isEdit ? setEditSftpHostKeys : setSftpHostKeys;
    const fetchingKey = isEdit ? editSftpHostKeyLoading : sftpHostKeyLoading;
    const hostKeyInfo = isEdit ? editSftpHostKeyInfo : sftpHostKeyInfo;
    const clearHostKeyInfo = () => {
      if (hostKeyInfo) {
        if (isEdit) {
          setEditSftpHostKeyInfo(null);
        } else {
          setSftpHostKeyInfo(null);
        }
      }
    };

    const showPass = authMode === 'password' || authMode === 'both';
    const showKey = authMode === 'key' || authMode === 'both';

    return (
      <div className="fn-form-section">
        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">主机地址 (Host) *</label>
            <Input
              value={host}
              onChange={(val) => {
                setHost(val);
                clearHostKeyInfo();
              }}
              placeholder="例如：192.168.1.50 或 sftp.example.com"
            />
          </div>
          <div className="fn-field">
            <label className="fn-field-label">端口 (Port)</label>
            <Input
              className="fn-mono"
              value={port}
              onChange={(val) => {
                setPort(val);
                clearHostKeyInfo();
              }}
              placeholder="22"
            />
          </div>
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">用户名 (User) *</label>
            <Input value={user} onChange={setUser} placeholder="SSH 登录账号，如 root / backup" />
          </div>
          <div className="fn-field">
            <label className="fn-field-label">认证方式</label>
            <RadioGroup
              type="button"
              value={authMode}
              onChange={(e) => setAuthMode(e.target.value as 'password' | 'key' | 'both')}
            >
              <Radio value="password">SSH 密码</Radio>
              <Radio value="key">PEM 私钥</Radio>
              <Radio value="both">密码 + 私钥</Radio>
            </RadioGroup>
          </div>
        </div>

        {showPass && (
          <div className="fn-field">
            <div className="fn-field-header">
              <label className="fn-field-label">
                SSH 密码{isEdit ? '（留空保持不变）' : authMode === 'password' ? ' *' : ''}
              </label>
              {isEdit && editSftpHasPass && (
                <Tag size="small" color="green" type="light">
                  已配置密码
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              value={pass}
              onChange={setPass}
              placeholder={isEdit ? '留空则保留原已加密密码' : '将加密保存'}
            />
          </div>
        )}

        {showKey && (
          <div className="fn-form-section">
            <div className="fn-field">
              <div className="fn-field-header">
                <label className="fn-field-label">
                  PEM 私钥 (key_pem){isEdit ? '（留空保持不变）' : authMode === 'key' ? ' *' : ''}
                </label>
                {isEdit && editSftpHasKeyPem && (
                  <Tag size="small" color="green" type="light">
                    已配置私钥
                  </Tag>
                )}
              </div>
              <TextArea
                rows={4}
                className="fn-mono"
                value={keyPem}
                onChange={setKeyPem}
                placeholder={
                  isEdit
                    ? '仅在更换密钥时粘贴新私钥；留空保留原私钥不变'
                    : '-----BEGIN OPENSSH PRIVATE KEY-----\n...\n-----END OPENSSH PRIVATE KEY-----'
                }
              />
            </div>

            <div className="fn-field">
              <div className="fn-field-header">
                <label className="fn-field-label">
                  私钥口令 (key_file_pass，可选){isEdit ? '（留空保持不变）' : ''}
                </label>
                {isEdit && editSftpHasKeyFilePass && (
                  <Tag size="small" color="green" type="light">
                    已配置口令
                  </Tag>
                )}
              </div>
              <Input
                mode="password"
                value={keyFilePass}
                onChange={setKeyFilePass}
                placeholder={isEdit ? '留空保持原有私钥口令' : '若私钥未设口令请留空'}
              />
            </div>
          </div>
        )}

        {/* TOFU Host Key Pinning */}
        <div className="fn-field">
          <div className="fn-field-header">
            <label className="fn-field-label">
              主机公钥固定 (host_keys · TOFU)
              {hostKeys.trim() && (
                <Tag size="small" color="teal" type="light" prefixIcon={<IconShield />}>
                  已固定
                </Tag>
              )}
            </label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconKey />}
              loading={fetchingKey}
              disabled={!host.trim()}
              onClick={() => void handleFetchSFTPHostKey(mode)}
            >
              获取主机公钥
            </Button>
          </div>
          <TextArea
            rows={2}
            className="fn-mono"
            value={hostKeys}
            onChange={(val) => {
              setHostKeys(val);
              if (!val.trim()) clearHostKeyInfo();
            }}
            placeholder="点击右上角「获取主机公钥」自动捕获，或粘贴 ssh-ed25519 AAAA... / known_hosts 行"
          />
          {hostKeyInfo ? (
            <div className="fn-fingerprint-box">
              <div className="fn-field-header">
                <div className="fn-inline-actions">
                  <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                  <Tag size="small" color="teal" type="light" className="fn-mono">
                    {hostKeyInfo.key_type}
                  </Tag>
                  <Text size="small" type="secondary" className="fn-mono">
                    {hostKeyInfo.addr}
                  </Text>
                </div>
                <Button
                  size="small"
                  theme="borderless"
                  type="tertiary"
                  icon={<IconCopy />}
                  onClick={() => handleCopyText(hostKeyInfo.fingerprint_sha256, '主机公钥指纹')}
                >
                  复制指纹
                </Button>
              </div>
              <Text size="small" className="fn-mono" style={{ wordBreak: 'break-all' }}>
                SHA256 指纹：{hostKeyInfo.fingerprint_sha256}
              </Text>
            </div>
          ) : (
            <span className="fn-field-hint">
              推荐点击「获取主机公钥」通过 TOFU 捕获并核对服务端 SHA256 指纹，防范中间人攻击；支持粘贴多行{' '}
              <code>known_hosts</code> 公钥。
            </span>
          )}
        </div>
      </div>
    );
  };

  const renderSmbForm = (mode: 'add' | 'edit') => {
    const isEdit = mode === 'edit';
    const host = isEdit ? editSmbHost : smbHost;
    const setHost = isEdit ? setEditSmbHost : setSmbHost;
    const port = isEdit ? editSmbPort : smbPort;
    const setPort = isEdit ? setEditSmbPort : setSmbPort;
    const user = isEdit ? editSmbUser : smbUser;
    const setUser = isEdit ? setEditSmbUser : setSmbUser;
    const pass = isEdit ? editSmbPass : smbPass;
    const setPass = isEdit ? setEditSmbPass : setSmbPass;
    const domain = isEdit ? editSmbDomain : smbDomain;
    const setDomain = isEdit ? setEditSmbDomain : setSmbDomain;
    const spn = isEdit ? editSmbSpn : smbSpn;
    const setSpn = isEdit ? setEditSmbSpn : setSmbSpn;
    const hideSpecialShare = isEdit ? editSmbHideSpecialShare : smbHideSpecialShare;
    const setHideSpecialShare = isEdit ? setEditSmbHideSpecialShare : setSmbHideSpecialShare;
    const caseInsensitive = isEdit ? editSmbCaseInsensitive : smbCaseInsensitive;
    const setCaseInsensitive = isEdit ? setEditSmbCaseInsensitive : setSmbCaseInsensitive;

    return (
      <div className="fn-form-section">
        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">服务器地址 / IP (Host) *</label>
            <Input value={host} onChange={setHost} placeholder="例如：192.168.1.100 或 nas.local" />
          </div>
          <div className="fn-field">
            <label className="fn-field-label">端口 (Port)</label>
            <Input className="fn-mono" value={port} onChange={setPort} placeholder="445" />
          </div>
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">用户名 (User)</label>
            <Input value={user} onChange={setUser} placeholder="SMB 登录账号（匿名共享可留空）" />
          </div>
          <div className="fn-field">
            <div className="fn-field-header">
              <label className="fn-field-label">密码{isEdit ? '（留空保持不变）' : ''}</label>
              {isEdit && editSmbHasPass && (
                <Tag size="small" color="green" type="light">
                  已配置密码
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              value={pass}
              onChange={setPass}
              placeholder={isEdit ? '留空则保留原已加密密码' : '将加密保存'}
            />
          </div>
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">工作组 / 域 (Domain)</label>
            <Input value={domain} onChange={setDomain} placeholder="WORKGROUP" />
          </div>
          <div className="fn-field">
            <label className="fn-field-label">SPN（可选，集群 / Kerberos）</label>
            <Input
              className="fn-mono"
              value={spn}
              onChange={setSpn}
              placeholder="可选，如 cifs/nas.corp.local"
            />
          </div>
        </div>

        <Card
          style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
          bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
            <Switch checked={hideSpecialShare} onChange={setHideSpecialShare} size="small" />
            <Text size="small">隐藏系统特殊共享（如 IPC$、print$，默认开启）</Text>
          </div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
            <Switch checked={caseInsensitive} onChange={setCaseInsensitive} size="small" />
            <Text size="small">文件名不区分大小写（Windows / Samba 默认开启）</Text>
          </div>
        </Card>

        <span className="fn-field-hint">
          提示：创建同步任务时，远端路径的第一级目录对应 SMB 共享名称，例如 <code>/ShareName/Backup</code>。
        </span>
      </div>
    );
  };

  const renderS3Form = (mode: 'add' | 'edit') => {
    const isEdit = mode === 'edit';
    const provider = isEdit ? editS3Provider : s3Provider;
    const setProvider = isEdit ? setEditS3Provider : setS3Provider;
    const endpoint = isEdit ? editS3Endpoint : s3Endpoint;
    const setEndpoint = isEdit ? setEditS3Endpoint : setS3Endpoint;
    const region = isEdit ? editS3Region : s3Region;
    const setRegion = isEdit ? setEditS3Region : setS3Region;
    const bucket = isEdit ? editS3Bucket : s3Bucket;
    const setBucket = isEdit ? setEditS3Bucket : setS3Bucket;
    const accessKeyId = isEdit ? editS3AccessKeyId : s3AccessKeyId;
    const setAccessKeyId = isEdit ? setEditS3AccessKeyId : setS3AccessKeyId;
    const secretAccessKey = isEdit ? editS3SecretAccessKey : s3SecretAccessKey;
    const setSecretAccessKey = isEdit ? setEditS3SecretAccessKey : setS3SecretAccessKey;
    const sessionToken = isEdit ? editS3SessionToken : s3SessionToken;
    const setSessionToken = isEdit ? setEditS3SessionToken : setS3SessionToken;
    const forcePathStyle = isEdit ? editS3ForcePathStyle : s3ForcePathStyle;
    const setForcePathStyle = isEdit ? setEditS3ForcePathStyle : setS3ForcePathStyle;
    const chunkSize = isEdit ? editS3ChunkSize : s3ChunkSize;
    const setChunkSize = isEdit ? setEditS3ChunkSize : setS3ChunkSize;
    const storageClass = isEdit ? editS3StorageClass : s3StorageClass;
    const setStorageClass = isEdit ? setEditS3StorageClass : setS3StorageClass;
    const sse = isEdit ? editS3Sse : s3Sse;
    const setSse = isEdit ? setEditS3Sse : setS3Sse;
    const insecure = isEdit ? editS3Insecure : s3Insecure;
    const setInsecure = isEdit ? setEditS3Insecure : setS3Insecure;
    const verifying = isEdit ? editS3Verifying : s3Verifying;
    const verifyResult = isEdit ? editS3VerifyResult : s3VerifyResult;

    const clearVerifyResult = () => {
      if (verifyResult) {
        if (isEdit) {
          setEditS3VerifyResult(null);
        } else {
          setS3VerifyResult(null);
        }
      }
    };

    const hint = S3_PROVIDER_HINTS[provider] ?? S3_PROVIDER_HINTS.Other;
    const endpointRequired = provider !== 'AWS';

    return (
      <div className="fn-form-section">
        <div className="fn-field">
          <div className="fn-field-header">
            <label className="fn-field-label">厂商预设 (Provider)</label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={verifying}
              onClick={() => void handleVerifyS3(mode)}
            >
              验证存储桶连通性
            </Button>
          </div>
          <Select
            style={{ width: '100%' }}
            value={provider}
            onChange={(val) => {
              const nextProvider = String(val ?? 'AWS');
              setProvider(nextProvider);
              if (!isEdit) {
                if (nextProvider === 'Cloudflare' && (!region.trim() || region.trim() === 'us-east-1')) {
                  setRegion('auto');
                } else if (nextProvider !== 'Cloudflare' && region.trim() === 'auto') {
                  setRegion('us-east-1');
                }
              }
              clearVerifyResult();
            }}
            optionList={S3_PROVIDER_OPTIONS}
          />
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">
              Endpoint URL{endpointRequired ? ' *' : '（AWS 可留空）'}
            </label>
            <Input
              className="fn-mono"
              value={endpoint}
              onChange={(val) => {
                setEndpoint(val);
                clearVerifyResult();
              }}
              placeholder={hint.endpointPlaceholder}
            />
          </div>
          <div className="fn-field">
            <label className="fn-field-label">Region（区域）</label>
            <Input
              className="fn-mono"
              value={region}
              onChange={(val) => {
                setRegion(val);
                clearVerifyResult();
              }}
              placeholder={hint.regionPlaceholder}
            />
          </div>
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">存储桶名称 (Bucket) *</label>
            <Input
              className="fn-mono"
              value={bucket}
              onChange={(val) => {
                setBucket(val);
                clearVerifyResult();
              }}
              placeholder="例如：my-nas-backup"
            />
          </div>
          <div className="fn-field">
            <label className="fn-field-label">Access Key ID *</label>
            <Input
              className="fn-mono"
              value={accessKeyId}
              onChange={(val) => {
                setAccessKeyId(val);
                clearVerifyResult();
              }}
              placeholder="AKIA... / 访问密钥 ID"
            />
          </div>
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <div className="fn-field-header">
              <label className="fn-field-label">
                Secret Access Key{isEdit ? '（留空保持不变）' : ' *'}
              </label>
              {isEdit && editS3HasSecret && (
                <Tag size="small" color="green" type="light">
                  已配置密钥
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              className="fn-mono"
              value={secretAccessKey}
              onChange={(val) => {
                setSecretAccessKey(val);
                clearVerifyResult();
              }}
              placeholder={isEdit ? '留空保留原有 Secret Access Key' : '将加密保存'}
            />
          </div>
          <div className="fn-field">
            <div className="fn-field-header">
              <label className="fn-field-label">
                临时 Session Token（可选）{isEdit ? '（留空不变）' : ''}
              </label>
              {isEdit && editS3HasSessionToken && (
                <Tag size="small" color="green" type="light">
                  已配置
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              className="fn-mono"
              value={sessionToken}
              onChange={(val) => {
                setSessionToken(val);
                clearVerifyResult();
              }}
              placeholder="仅 STS 临时凭证需要填写"
            />
          </div>
        </div>

        {renderS3VerifyPanel(verifyResult)}

        <Card
          style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
          bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <span className="fn-section-title">高级传输选项</span>
          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">寻址风格 (force_path_style)</label>
              <Select
                style={{ width: '100%' }}
                value={forcePathStyle}
                onChange={(val) => {
                  setForcePathStyle(String(val ?? ''));
                  clearVerifyResult();
                }}
                optionList={[
                  { value: '', label: '自动（推荐）' },
                  { value: 'true', label: 'Path-Style（路径风格，如 MinIO）' },
                  { value: 'false', label: 'Virtual-Host（虚拟主机风格）' },
                ]}
              />
            </div>
            <div className="fn-field">
              <label className="fn-field-label">分片上传大小 (chunk_size)</label>
              <Input
                className="fn-mono"
                value={chunkSize}
                onChange={setChunkSize}
                placeholder="默认 8M（最小 5M）"
              />
            </div>
          </div>

          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">存储类型 (storage_class，可选)</label>
              <Input
                className="fn-mono"
                value={storageClass}
                onChange={setStorageClass}
                placeholder="如 STANDARD / STANDARD_IA / GLACIER"
              />
            </div>
            <div className="fn-field">
              <label className="fn-field-label">服务端加密 (SSE，可选)</label>
              <Input
                className="fn-mono"
                value={sse}
                onChange={setSse}
                placeholder="如 AES256 / aws:kms"
              />
            </div>
          </div>

          <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
            <Switch
              checked={insecure}
              onChange={(checked) => {
                setInsecure(checked);
                clearVerifyResult();
              }}
              size="small"
            />
            <Text size="small">允许自签名 HTTPS 证书（方便局域网自建 MinIO / Ceph）</Text>
          </div>
        </Card>
      </div>
    );
  };

  const renderRemoteCard = (rm: RemoteItem) => {
    const drv = DRIVER_META[rm.driver];
    const st = getStatusTagMeta(rm.status);
    const proxyLabel =
      rm.proxy_url === 'direct'
        ? '强制直连'
        : rm.proxy_url
          ? rm.proxy_url
          : '继承全局代理';

    const summary = remoteSummary(rm);
    const cfgSummary = summary
      ? []
      : Object.entries(rm.config ?? {}).filter(
          ([k, v]) =>
            [
              'url',
              'vendor',
              'region',
              'drive_type',
              'auth_flow',
              'auth_mode',
              'protocol',
              'user',
              'web_user',
              'root_folder_id',
            ].includes(k) &&
            Boolean(v) &&
            !isMaskedPlaceholder(v) &&
            !(k === 'root_folder_id' && v === '0'),
        );
    const testRes = testResults[rm.id];
    const isTesting = Boolean(testingIds[rm.id]);
    const isAuthExpired = rm.status === 'auth_expired';

    return (
      <Card
        key={rm.id}
        style={isAuthExpired ? { borderColor: 'var(--semi-color-danger)' } : undefined}
        bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 10 }}
        title={
          <div className="fn-card-title">
            <span>{rm.name}</span>
            <Tag size="small" color={drv.color} type="light">
              {drv.label}
            </Tag>
            <Tag size="small" color={st.color} type="light">
              {st.label}
            </Tag>
          </div>
        }
        headerExtraContent={
          <Popconfirm
            title="确认删除该网盘连接？"
            content="如果存在关联同步任务，系统会拦截删除以保护数据安全。"
            okType="danger"
            onConfirm={() => deleteMutation.mutate(rm.id)}
          >
            <Button
              size="small"
              theme="borderless"
              type="danger"
              icon={<IconDelete />}
              loading={deleteMutation.isPending && deleteMutation.variables === rm.id}
              aria-label={`删除 ${rm.name}`}
            />
          </Popconfirm>
        }
      >
        <div className="fn-inline-actions">
          {rm.crypt_enabled ? (
            <Tag size="small" color="green" type="light" prefixIcon={<IconLock />}>
              Crypt 加密
            </Tag>
          ) : (
            <Tag size="small" color="grey" type="light">
              明文传输
            </Tag>
          )}
          <Tag size="small" color="blue" type="light" prefixIcon={<IconGlobe />}>
            {proxyLabel}
          </Tag>
          {summary?.hostKeyPinned && (
            <Tag size="small" color="teal" type="light" prefixIcon={<IconShield />}>
              公钥已固定
            </Tag>
          )}
          {rm.rate_limit_qps > 0 && (
            <Tag size="small" color="cyan" type="light">
              QPS: {rm.rate_limit_qps}
            </Tag>
          )}
        </div>

        {summary && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
            <div className="fn-remote-summary-line">{summary.primary}</div>
            {summary.secondary && (
              <div className="fn-mono" style={{ wordBreak: 'break-all' }}>
                <Text type="tertiary" size="small">
                  {summary.secondary}
                </Text>
              </div>
            )}
          </div>
        )}

        {cfgSummary.length > 0 && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
            {cfgSummary.map(([k, v]) => (
              <div key={k} className="fn-mono" style={{ wordBreak: 'break-all' }}>
                <Text type="tertiary" size="small">
                  {k}:{' '}
                </Text>
                {v}
              </div>
            ))}
          </div>
        )}

        {testRes && (
          <div className="fn-inline-actions">
            <Tag size="small" color={testRes.ok ? 'green' : 'red'} type="light">
              {testRes.ok ? `连通正常 · ${testRes.latency_ms} ms` : `连接异常 · ${testRes.latency_ms} ms`}
            </Tag>
            {testRes.account?.nickname && (
              <Text size="small" type="secondary">
                {testRes.account.nickname}
              </Text>
            )}
            {typeof testRes.account?.total_bytes === 'number' && testRes.account.total_bytes > 0 && (
              <Text size="small" type="tertiary" className="fn-mono">
                {formatBytes(testRes.account.used_bytes ?? 0)} / {formatBytes(testRes.account.total_bytes)}
              </Text>
            )}
          </div>
        )}

        {(isAuthExpired || rm.last_error) && (
          <Text type="danger" size="small" className="fn-mono" style={{ wordBreak: 'break-word' }}>
            {rm.last_error
              ? `异常：${rm.last_error}`
              : rm.driver === 'quark'
                ? '夸克 Cookie 已过期，关联同步已暂停，请扫码或更新 Cookie。'
                : rm.driver === 'uc'
                  ? 'UC 网盘 Cookie 已过期，关联同步已暂停，请更新 Cookie。'
                  : rm.driver === 'pan123'
                    ? '123 云盘授权凭据已过期，关联同步已暂停，请更新凭据。'
                    : rm.driver === 'sftp'
                      ? 'SFTP 认证失败或密钥无效，关联同步已暂停，请更新凭据。'
                      : rm.driver === 'smb'
                        ? 'SMB 共享认证失败，关联同步已暂停，请更新凭据。'
                        : rm.driver === 's3'
                          ? 'S3 访问密钥或权限校验失败，关联同步已暂停，请更新凭据。'
                          : '网盘授权凭据已过期，关联同步已暂停，请更新凭据。'}
          </Text>
        )}

        <div className="fn-inline-actions">
          {isAuthExpired ? (
            <>
              <Button
                size="small"
                type="danger"
                theme="solid"
                icon={<IconKey />}
                onClick={() => openEditModal(rm)}
              >
                更新凭据
              </Button>
              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconWifi />}
                loading={isTesting}
                onClick={() => handleTestRemote(rm)}
              >
                测试连通性
              </Button>
            </>
          ) : (
            <>
              <Button
                size="small"
                theme="light"
                type="primary"
                icon={<IconWifi />}
                loading={isTesting}
                onClick={() => handleTestRemote(rm)}
              >
                测试连通性
              </Button>
              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconEdit />}
                onClick={() => openEditModal(rm)}
              >
                编辑
              </Button>
            </>
          )}
          {rm.crypt_enabled && (
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<IconUnlock />}
              onClick={() => setCryptGuideRemote(rm)}
            >
              解密指南
            </Button>
          )}
        </div>

        <div className="fn-remote-card-footer">
          <span className="fn-mono">更新于 {formatTimestamp(rm.updated_at || rm.created_at)}</span>
        </div>
      </Card>
    );
  };

  const odStepCurrent = odAuthorized ? 2 : odAuthSession ? 2 : odClientId.trim() ? 1 : 0;
  const gdStepCurrent = gdExchangedToken ? 2 : gdSession ? 2 : gdClientId && gdClientSecret ? 1 : 0;

  return (
    <div className="fn-page">
      <div className="fn-page-toolbar">
        <span className="fn-toolbar-desc">
          管理用于文件同步的云端网盘连接，所有凭据均加密存储。
        </span>
        <div className="fn-toolbar-actions">
          <Button
            theme="light"
            type="tertiary"
            icon={<IconRefresh />}
            loading={isFetching}
            onClick={() => refetch()}
          >
            刷新
          </Button>
          <Button
            type="primary"
            theme="solid"
            icon={<IconPlus />}
            onClick={() => {
              resetForm('webdav');
              setModalOpen(true);
            }}
          >
            添加网盘
          </Button>
        </div>
      </div>

      {isLoading ? (
        <div className="fn-loading-center">
          <Spin size="large" tip="正在加载网盘列表..." />
        </div>
      ) : remotes.length === 0 ? (
        <Card>
          <Empty
            className="fn-empty"
            image={<IconCloud className="fn-empty-icon" />}
            title="暂未添加任何云端网盘"
            description="支持 WebDAV、夸克网盘、UC 网盘、123 云盘、OneDrive、Google Drive、SFTP、SMB 与 S3 对象存储，并可选开启 rclone crypt 客户端加密。"
          >
            <Button
              type="primary"
              theme="solid"
              icon={<IconPlus />}
              onClick={() => {
                resetForm('webdav');
                setModalOpen(true);
              }}
            >
              添加第一个网盘
            </Button>
          </Empty>
        </Card>
      ) : (
        <div className="fn-remote-grid">{remotes.map(renderRemoteCard)}</div>
      )}

      {/* Add Remote Modal */}
      <Modal
        title="添加云端网盘"
        visible={modalOpen}
        onCancel={closeAddModal}
        width="min(680px, 94vw)"
        centered
        bodyStyle={{ maxHeight: '72vh', overflowY: 'auto', paddingRight: 6 }}
        footer={
          <div className="fn-modal-footer">
            <Text type="tertiary" size="small">
              保存后凭据将以脱敏形式展示
            </Text>
            <div className="fn-toolbar-actions">
              <Button theme="light" type="tertiary" onClick={closeAddModal}>
                取消
              </Button>
              <Button
                type="primary"
                theme="solid"
                loading={createMutation.isPending}
                onClick={handleSubmit}
              >
                保存网盘配置
              </Button>
            </div>
          </div>
        }
      >
        <div className="fn-form-section">
          {/* Driver Selector */}
          <div className="fn-field">
            <label className="fn-field-label">选择网盘类型 *</label>
            <div className="fn-driver-picker">
              {DRIVER_ORDER.map((key) => {
                const meta = DRIVER_META[key];
                const active = driver === key;
                return (
                  <div
                    key={key}
                    role="button"
                    tabIndex={0}
                    className={`fn-driver-tile ${active ? 'active' : ''}`}
                    onClick={() => handleDriverChange(key)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' || e.key === ' ') {
                        e.preventDefault();
                        handleDriverChange(key);
                      }
                    }}
                  >
                    <Tag size="small" color={meta.color} type={active ? 'solid' : 'light'}>
                      {meta.shortLabel}
                    </Tag>
                    <div className="fn-driver-tile-name">{meta.label}</div>
                    <div className="fn-driver-tile-desc">{meta.subtitle}</div>
                  </div>
                );
              })}
            </div>
          </div>

          {/* Remote Name */}
          <div className="fn-field">
            <label className="fn-field-label">网盘名称 *</label>
            <Input
              value={name}
              onChange={setName}
              placeholder={`例如：家庭 ${DRIVER_META[driver].label}`}
              maxLength={48}
            />
          </div>

          <Divider margin="4px" />

          {/* Driver 1: WebDAV */}
          {driver === 'webdav' && (
            <div className="fn-form-section">
              <div className="fn-two-col">
                <div className="fn-field">
                  <label className="fn-field-label">WebDAV 服务地址 (URL) *</label>
                  <Input
                    value={wdUrl}
                    onChange={setWdUrl}
                    placeholder="https://dav.example.com/remote.php/dav/files/user"
                  />
                </div>
                <div className="fn-field">
                  <label className="fn-field-label">服务端类型 (Vendor)</label>
                  <Select
                    style={{ width: '100%' }}
                    value={wdVendor}
                    onChange={(val) => setWdVendor(String(val ?? 'standard'))}
                    optionList={[
                      { value: 'standard', label: '标准 WebDAV (Standard)' },
                      { value: 'nextcloud', label: 'Nextcloud (支持 Mtime 与校验和)' },
                      { value: 'owncloud', label: 'OwnCloud' },
                      { value: 'openlist', label: 'OpenList / AList' },
                    ]}
                  />
                </div>
              </div>

              <div className="fn-two-col">
                <div className="fn-field">
                  <label className="fn-field-label">用户名</label>
                  <Input value={wdUser} onChange={setWdUser} placeholder="WebDAV 登录账号" />
                </div>
                <div className="fn-field">
                  <label className="fn-field-label">密码 / 应用专用密码</label>
                  <Input
                    mode="password"
                    value={wdPass}
                    onChange={setWdPass}
                    placeholder="将加密保存"
                  />
                </div>
              </div>

              <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
                <Switch checked={wdInsecure} onChange={setWdInsecure} size="small" />
                <Text size="small">允许自签名 HTTPS 证书（仅建议局域网内 OpenList / Nextcloud 开启）</Text>
              </div>
            </div>
          )}

          {/* Driver 2: Quark Pan (QR Code + Manual Cookie) */}
          {driver === 'quark' && (
            <div className="fn-form-section">
              <Tabs
                activeKey={quarkTab}
                onChange={(k) => {
                  const nextTab = k as 'qr' | 'cookie';
                  if (nextTab !== 'qr') {
                    addQuarkQr.cancelIfWaiting();
                  }
                  setQuarkTab(nextTab);
                }}
                type="line"
              >
                <TabPane tab="扫码登录（推荐）" itemKey="qr">
                  {renderQuarkQRTab('add')}
                </TabPane>
                <TabPane tab="手动 Cookie" itemKey="cookie">
                  <div className="fn-form-section" style={{ paddingTop: 10 }}>
                    <div className="fn-field">
                      <div className="fn-field-header">
                        <label className="fn-field-label">
                          浏览器 Cookie *
                          <Tag size="small" color="orange" type="light">
                            默认限频 2.0 QPS
                          </Tag>
                        </label>
                        <Button
                          size="small"
                          type="primary"
                          theme="light"
                          icon={<IconCheckCircleStroked />}
                          loading={quarkVerifying}
                          disabled={!quarkCookie.trim()}
                          onClick={() => handleVerifyQuarkOrUCCookie('add', 'quark')}
                        >
                          校验 Cookie
                        </Button>
                      </div>
                      <TextArea
                        rows={4}
                        className="fn-mono"
                        value={quarkCookie}
                        onChange={(val) => {
                          setQuarkCookie(val);
                          if (quarkVerifyResult) setQuarkVerifyResult(null);
                        }}
                        placeholder="粘贴完整 Cookie 字符串，需包含 __pus / __puus 等登录态字段..."
                      />
                      <span className="fn-field-hint">
                        获取方式：登录 <code>pan.quark.cn</code> → 按 <code>F12</code> 打开开发者工具 → 切至 Network
                        面板 → 任选一条发往 <code>drive-pc.quark.cn</code> 的请求并复制完整 <code>Cookie</code>。
                      </span>
                    </div>

                    {renderQuarkVerifyPanel(quarkVerifyResult, 'quark')}
                  </div>
                </TabPane>
              </Tabs>

              <div className="fn-field">
                <label className="fn-field-label">根目录 FID（可选，默认 0 为网盘根目录）</label>
                <Input
                  className="fn-mono"
                  value={quarkRootFolderId}
                  onChange={setQuarkRootFolderId}
                  placeholder="0（留空表示整个网盘根目录，也可填特定文件夹 FID 隔离同步范围）"
                />
              </div>

              <span className="fn-field-hint-warn">
                提示：夸克为非官方协议，存在风控限流或登录态过期风险，请勿作为唯一备份介质。
              </span>
            </div>
          )}

          {/* Driver 3: UC Pan */}
          {driver === 'uc' && (
            <div className="fn-form-section">
              <div className="fn-field">
                <div className="fn-field-header">
                  <label className="fn-field-label">
                    浏览器 Cookie *
                    <Tag size="small" color="amber" type="light">
                      默认限频 2.0 QPS
                    </Tag>
                  </label>
                  <Button
                    size="small"
                    type="primary"
                    theme="light"
                    icon={<IconCheckCircleStroked />}
                    loading={ucVerifying}
                    disabled={!ucCookie.trim()}
                    onClick={() => handleVerifyQuarkOrUCCookie('add', 'uc')}
                  >
                    校验 Cookie
                  </Button>
                </div>
                <TextArea
                  rows={4}
                  className="fn-mono"
                  value={ucCookie}
                  onChange={(val) => {
                    setUcCookie(val);
                    if (ucVerifyResult) setUcVerifyResult(null);
                  }}
                  placeholder="粘贴完整 UC 网盘 Cookie 字符串，需包含 __pus / __puus 等登录态字段..."
                />
                <span className="fn-field-hint">
                  获取方式：登录 <code>drive.uc.cn</code> → 按 <code>F12</code> 打开开发者工具 → 切至 Network
                  面板 → 任选一条发往 <code>pc-api.uc.cn</code> 的请求并复制完整 <code>Cookie</code>。
                </span>
                <span className="fn-field-hint-warn">
                  提示：UC 网盘为非官方 Cookie 协议，存在风控限流或过期风险，请勿作为唯一备份介质。
                </span>
              </div>

              {renderQuarkVerifyPanel(ucVerifyResult, 'uc')}

              <div className="fn-field">
                <label className="fn-field-label">根目录 FID（可选，默认 0 为网盘根目录）</label>
                <Input
                  className="fn-mono"
                  value={ucRootFolderId}
                  onChange={setUcRootFolderId}
                  placeholder="0（留空表示整个网盘根目录）"
                />
              </div>
            </div>
          )}

          {/* Driver 4: 123Pan */}
          {driver === 'pan123' && renderPan123Form('add')}

          {/* Driver 5: OneDrive (OAuth Auth Code with Client Secret / Device Code / rclone Token) */}
          {driver === 'onedrive' && (
            <div className="fn-form-section">
              <div className="fn-field">
                <label className="fn-field-label">OneDrive 服务区域</label>
                <RadioGroup
                  type="button"
                  value={odRegion}
                  onChange={(e) => {
                    setOdRegion(e.target.value as 'global' | 'cn');
                    resetOneDriveFlow();
                  }}
                >
                  <Radio value="global">国际版 (Global / Microsoft 365)</Radio>
                  <Radio value="cn">中国版 (21Vianet 世纪互联)</Radio>
                </RadioGroup>
              </div>

              <Tabs
                activeKey={odTab}
                onChange={(k) => {
                  const nextTab = k as 'auth_code' | 'device_code' | 'rclone_token';
                  setOdTab(nextTab);
                  setOdSession(null);
                  setOdPollStatus(null);
                  setOdPollMessage('');
                }}
                type="card"
              >
                <TabPane tab="OAuth 授权码（客户端密钥，推荐）" itemKey="auth_code">
                  <div className="fn-form-section" style={{ paddingTop: 10 }}>
                    <Steps type="basic" size="small" current={odStepCurrent}>
                      <Steps.Step title="填入 Azure 凭证" description="Client ID 与客户端密钥" />
                      <Steps.Step title="打开微软授权页" description="登录并同意 OneDrive 访问" />
                      <Steps.Step title="粘贴回调换取 Token" description="自动填充 Token 与 Drive ID" />
                    </Steps>

                    <div className="fn-two-col">
                      <div className="fn-field">
                        <label className="fn-field-label">Azure Client ID *</label>
                        <Input
                          value={odClientId}
                          onChange={(val) => {
                            setOdClientId(val);
                            if (odAuthSession) resetOneDriveFlow();
                          }}
                          placeholder="应用程序(客户端) ID，如 xxxxxxxx-xxxx-..."
                        />
                      </div>
                      <div className="fn-field">
                        <label className="fn-field-label">客户端密钥 (Client Secret)</label>
                        <Input
                          mode="password"
                          value={odClientSecret}
                          onChange={(val) => {
                            setOdClientSecret(val);
                            if (odAuthSession) resetOneDriveFlow();
                          }}
                          placeholder="填写「证书和密码」中的「值 (Value)」"
                        />
                      </div>
                    </div>
                    <span className="fn-field-hint">
                      注意：Azure Web 应用须填写客户端密码的 <strong>值 (Value)</strong>（不是「机密 ID / Secret ID」）；若注册的是移动/桌面公共客户端可留空。
                    </span>

                    <div className="fn-two-col">
                      <div className="fn-field">
                        <label className="fn-field-label">Tenant ID（可选）</label>
                        <Input
                          value={odTenantId}
                          onChange={(val) => {
                            setOdTenantId(val);
                            if (odAuthSession) resetOneDriveFlow();
                          }}
                          placeholder="默认 common（单租户商业版填目录租户 ID）"
                        />
                      </div>
                      <div className="fn-field">
                        <div className="fn-field-header">
                          <label className="fn-field-label">回调地址 (Redirect URI)</label>
                          <Text
                            link
                            size="small"
                            onClick={() =>
                              void handleCopyText(odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI, '回调地址')
                            }
                          >
                            复制
                          </Text>
                        </div>
                        <Input
                          className="fn-mono"
                          value={odRedirectUri}
                          onChange={(val) => {
                            setOdRedirectUri(val);
                            if (odAuthSession) resetOneDriveFlow();
                          }}
                          placeholder={ONEDRIVE_REDIRECT_URI}
                        />
                      </div>
                    </div>
                    <span className="fn-field-hint">
                      请在 Azure 应用「身份验证 → 添加平台 → Web」添加完全一致的重定向 URI（默认{' '}
                      <code>{ONEDRIVE_REDIRECT_URI}</code>
                      ，授权跳转后浏览器提示无法访问属正常现象，直接复制地址栏完整 URL 粘贴到下方）。
                    </span>

                    <div className="fn-inline-actions">
                      <Button
                        size="small"
                        type="primary"
                        theme="solid"
                        icon={<IconLink />}
                        loading={odAuthStarting}
                        disabled={!odClientId.trim()}
                        onClick={handleStartOneDriveAuth}
                      >
                        生成微软授权链接
                      </Button>
                      {odAuthSession?.auth_url && (
                        <>
                          <Button
                            size="small"
                            type="tertiary"
                            theme="light"
                            icon={<IconExternalOpen />}
                            onClick={() => void openExternalUrl(odAuthSession.auth_url)}
                          >
                            重新打开授权页
                          </Button>
                          <Button
                            size="small"
                            type="tertiary"
                            theme="light"
                            icon={<IconCopy />}
                            onClick={() => handleCopyText(odAuthSession.auth_url, 'OneDrive 授权链接')}
                          >
                            复制链接
                          </Button>
                        </>
                      )}
                    </div>

                    <div className="fn-field">
                      <label className="fn-field-label">粘贴回调 URL（或授权码）并换取 Token</label>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                        <Input
                          style={{ flex: 1 }}
                          value={odCallbackInput}
                          onChange={setOdCallbackInput}
                          placeholder="http://localhost:53682/?code=M.C5...&state=..."
                        />
                        <Button
                          type="primary"
                          theme="solid"
                          loading={odExchanging}
                          disabled={!odAuthSession?.session_id || !odCallbackInput.trim()}
                          onClick={handleExchangeOneDriveCode}
                        >
                          换取 Token
                        </Button>
                      </div>
                      <div className="fn-inline-actions">
                        {parsedOdCode && !odAuthorized && (
                          <Tag size="small" color="blue" type="light">
                            已识别授权码：{parsedOdCode.slice(0, 14)}…（点击右侧换取 Token）
                          </Tag>
                        )}
                        {odAuthorized && (
                          <Tag size="small" color="green" type="solid" prefixIcon={<IconTickCircle />}>
                            Token 已换取并自动填入{odTokenExpiry ? ` · 有效期至 ${odTokenExpiry}` : ''}
                          </Tag>
                        )}
                      </div>
                    </div>
                  </div>
                </TabPane>

                <TabPane tab="在线设备码（无需密钥）" itemKey="device_code">
                  <div className="fn-form-section" style={{ paddingTop: 10 }}>
                    <span className="fn-field-hint-warn">
                      设备码属于公共客户端流（不使用客户端密钥）：须先在 Azure 门户「身份验证 → 高级设置」中将「允许公共客户端流（Allow public client flows）」设为「是」，否则会报 AADSTS70002。
                    </span>

                    <div className="fn-two-col">
                      <div className="fn-field">
                        <label className="fn-field-label">Azure Client ID *</label>
                        <Input
                          value={odClientId}
                          onChange={setOdClientId}
                          placeholder="填写已开启公共客户端流的 Azure Client ID"
                        />
                      </div>
                      <div className="fn-field">
                        <label className="fn-field-label">Tenant ID（可选）</label>
                        <Input
                          value={odTenantId}
                          onChange={setOdTenantId}
                          placeholder="默认 common（单租户商业版可填租户 ID）"
                        />
                      </div>
                    </div>

                    <Card
                      style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
                      bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
                    >
                      <div className="fn-field-header">
                        <span className="fn-section-title">
                          <IconKey /> 在线设备码授权（Device Code）
                        </span>
                        <div className="fn-inline-actions">
                          {odAuthorized && (
                            <Tag size="small" color="green" type="solid" prefixIcon={<IconTickCircle />}>
                              已授权
                            </Tag>
                          )}
                          <Button
                            size="small"
                            type="primary"
                            theme="solid"
                            icon={<IconKey />}
                            loading={odStarting}
                            onClick={handleStartOneDriveDevice}
                          >
                            {odSession ? '重新获取设备码' : '获取设备码'}
                          </Button>
                        </div>
                      </div>

                      {!odSession ? (
                        <Text size="small" type="secondary">
                          点击「获取设备码」向微软申请一次性授权码，无需配置重定向 URI 与客户端密钥。
                        </Text>
                      ) : (
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                          <div className="fn-device-code-box">
                            <div>
                              <Text size="small" type="secondary" style={{ display: 'block', marginBottom: 2 }}>
                                设备验证码（User Code）
                              </Text>
                              <span className="fn-device-code-value">{odSession.user_code}</span>
                            </div>
                            <div className="fn-inline-actions">
                              <Button
                                size="small"
                                type="primary"
                                theme="light"
                                icon={<IconCopy />}
                                onClick={() => handleCopyText(odSession.user_code, '设备码')}
                              >
                                复制设备码
                              </Button>
                              <Button
                                size="small"
                                type="tertiary"
                                theme="light"
                                icon={<IconExternalOpen />}
                                onClick={() => void openExternalUrl(odSession.verification_uri)}
                              >
                                打开微软登录页
                              </Button>
                            </div>
                          </div>

                          <div className="fn-inline-actions">
                            <Text size="small" type="secondary">
                              验证地址：
                            </Text>
                            <Text
                              link
                              size="small"
                              className="fn-mono"
                              onClick={() => void openExternalUrl(odSession.verification_uri)}
                            >
                              {odSession.verification_uri}
                            </Text>
                            <Button
                              size="small"
                              theme="borderless"
                              type="tertiary"
                              icon={<IconCopy />}
                              onClick={() => handleCopyText(odSession.verification_uri, '验证地址')}
                              aria-label="复制验证地址"
                            />
                          </div>

                          <div className="fn-field-header">
                            <div className="fn-inline-actions">
                              {(odPollStatus === 'pending' || odPollStatus === 'slow_down') && (
                                <>
                                  <Spin size="small" />
                                  <Tag size="small" color="blue" type="light">
                                    等待授权（每 {odPollIntervalSec}s 轮询）
                                  </Tag>
                                </>
                              )}
                              {odPollStatus === 'authorized' && (
                                <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
                                  授权成功，Token JSON 已自动填入
                                </Tag>
                              )}
                              {(odPollStatus === 'expired' || odPollStatus === 'denied') && (
                                <Tag size="small" color="red" type="light">
                                  {odPollStatus === 'denied' ? '授权已拒绝' : '设备码已过期'}
                                </Tag>
                              )}
                            </div>
                            {(odPollStatus === 'pending' || odPollStatus === 'slow_down') && (
                              <Tag size="small" color="amber" type="light" className="fn-mono">
                                剩余 {formatCountdown(odRemainingSec)}
                              </Tag>
                            )}
                          </div>

                          {odPollMessage && (
                            <Text type="tertiary" size="small">
                              {odPollMessage}
                            </Text>
                          )}
                        </div>
                      )}
                    </Card>
                  </div>
                </TabPane>

                <TabPane tab='导入 rclone Token' itemKey="rclone_token">
                  <div className="fn-form-section" style={{ paddingTop: 10 }}>
                    <div className="fn-inline-actions">
                      <Text size="small">在任意电脑终端执行：</Text>
                      <span className="fn-code-pill">rclone authorize &quot;onedrive&quot;</span>
                      <Button
                        size="small"
                        type="tertiary"
                        theme="light"
                        icon={<IconCopy />}
                        onClick={() => handleCopyText('rclone authorize "onedrive"', 'rclone 命令')}
                      >
                        复制命令
                      </Button>
                    </div>
                    <div className="fn-two-col">
                      <div className="fn-field">
                        <label className="fn-field-label">自定义 Client ID（可选）</label>
                        <Input
                          value={odClientId}
                          onChange={setOdClientId}
                          placeholder="仅在使用自有 Azure App 时填写"
                        />
                      </div>
                      <div className="fn-field">
                        <label className="fn-field-label">自定义 Client Secret（可选）</label>
                        <Input
                          mode="password"
                          value={odClientSecret}
                          onChange={setOdClientSecret}
                          placeholder="仅在使用自有 Azure 客户端密钥时填写"
                        />
                      </div>
                    </div>
                    <span className="fn-field-hint">
                      将终端输出的完整 Token JSON（支持直接粘贴带 <code>---&gt;</code> 标记的整段输出）填入下方输入框；保存后系统会自动探测 Drive ID。
                    </span>
                  </div>
                </TabPane>
              </Tabs>

              {(odDriveId || odDriveMeta) && (
                <Card
                  style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
                  bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
                >
                  <div className="fn-field-header">
                    <div className="fn-inline-actions">
                      <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                      <Text strong>
                        {odDriveMeta?.owner_name
                          ? `已识别账号：${odDriveMeta.owner_name}`
                          : odDriveMeta?.drive_name || '已自动识别 OneDrive 驱动器'}
                      </Text>
                      {odDriveType && (
                        <Tag size="small" color="cyan" type="light">
                          {odDriveType}
                        </Tag>
                      )}
                    </div>
                    {typeof odDriveMeta?.total_bytes === 'number' && odDriveMeta.total_bytes > 0 && (
                      <Text type="secondary" size="small" className="fn-mono">
                        {formatBytes(odDriveMeta.used_bytes ?? 0)} / {formatBytes(odDriveMeta.total_bytes)}
                      </Text>
                    )}
                  </div>
                  {odDriveId && (
                    <Text type="tertiary" size="small" className="fn-mono">
                      Drive ID: {odDriveId}
                    </Text>
                  )}
                </Card>
              )}

              <div className="fn-field">
                <div className="fn-field-header">
                  <label className="fn-field-label">Token JSON *（授权后自动填充，也可手工粘贴）</label>
                  {odAuthorized && (
                    <Tag size="small" color="green" type="light">
                      已自动填充
                    </Tag>
                  )}
                </div>
                <TextArea
                  rows={2}
                  className="fn-mono"
                  value={odTokenJson}
                  onChange={setOdTokenJson}
                  placeholder='{"access_token":"...","refresh_token":"...","expiry":"..."}'
                />
              </div>

              <div className="fn-two-col">
                <div className="fn-field">
                  <label className="fn-field-label">Drive ID（可选，授权或连接时自动探测）</label>
                  <Input
                    className="fn-mono"
                    value={odDriveId}
                    onChange={setOdDriveId}
                    placeholder="留空自动探测个人/商业版主驱动器（SharePoint 可手填）"
                  />
                </div>
                <div className="fn-field">
                  <label className="fn-field-label">Drive Type（可选）</label>
                  <Select
                    style={{ width: '100%' }}
                    value={odDriveType}
                    onChange={(val) => setOdDriveType(String(val ?? ''))}
                    optionList={[
                      { value: '', label: '自动探测（推荐）' },
                      { value: 'personal', label: 'personal（个人 OneDrive）' },
                      { value: 'business', label: 'business（商业版 OneDrive）' },
                      { value: 'documentLibrary', label: 'documentLibrary（SharePoint 文档库）' },
                    ]}
                  />
                </div>
              </div>
            </div>
          )}

          {/* Driver 4: Google Drive */}
          {driver === 'gdrive' && (
            <div className="fn-form-section">
              <Tabs activeKey={gdTab} onChange={(k) => setGdTab(k as 'byoc' | 'token')} type="card">
                <TabPane tab="BYOC 桌面应用向导（推荐）" itemKey="byoc">
                  <div className="fn-form-section" style={{ paddingTop: 10 }}>
                    <Steps type="basic" size="small" current={gdStepCurrent}>
                      <Steps.Step title="填入桌面端凭证" description="GCP 创建 Desktop App 凭证" />
                      <Steps.Step title="生成 PKCE 授权链接" description="打开 Google 授权页同意访问" />
                      <Steps.Step title="粘贴回调换取 Token" description="复制地址栏回调 URL 换取 Token" />
                    </Steps>

                    <span className="fn-field-hint-danger">
                      重要：在 GCP「OAuth 同意屏幕」务必点击「发布应用（In Production）」，否则测试模式 Token 将在 7 天后失效。
                    </span>

                    <div className="fn-two-col">
                      <div className="fn-field">
                        <label className="fn-field-label">Client ID *</label>
                        <Input
                          value={gdClientId}
                          onChange={(val) => {
                            setGdClientId(val);
                            if (gdSession || gdExchangedToken) resetGDriveFlow();
                          }}
                          placeholder="xxxx.apps.googleusercontent.com"
                        />
                      </div>
                      <div className="fn-field">
                        <label className="fn-field-label">Client Secret *</label>
                        <Input
                          mode="password"
                          value={gdClientSecret}
                          onChange={(val) => {
                            setGdClientSecret(val);
                            if (gdSession || gdExchangedToken) resetGDriveFlow();
                          }}
                          placeholder="GOCSPX-..."
                        />
                      </div>
                    </div>

                    <div className="fn-inline-actions">
                      <Button
                        size="small"
                        type="primary"
                        theme="solid"
                        icon={<IconLink />}
                        loading={gdAuthStarting}
                        disabled={!gdClientId.trim() || !gdClientSecret.trim()}
                        onClick={handleStartGDriveAuth}
                      >
                        生成 PKCE 授权链接
                      </Button>
                      {gdSession?.auth_url && (
                        <>
                          <Button
                            size="small"
                            type="tertiary"
                            theme="light"
                            icon={<IconExternalOpen />}
                            onClick={() => void openExternalUrl(gdSession.auth_url)}
                          >
                            重新打开授权页
                          </Button>
                          <Button
                            size="small"
                            type="tertiary"
                            theme="light"
                            icon={<IconCopy />}
                            onClick={() => handleCopyText(gdSession.auth_url, 'PKCE 授权链接')}
                          >
                            复制链接
                          </Button>
                        </>
                      )}
                    </div>
                    <span className="fn-field-hint">
                      回调地址：<code>{gdSession?.redirect_uri || GDRIVE_REDIRECT_URI}</code>（跳转后提示无法访问属正常现象，直接复制地址栏完整 URL 粘贴到下方）
                    </span>

                    <div className="fn-field">
                      <label className="fn-field-label">粘贴回调 URL（或授权码）并换取 Token</label>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                        <Input
                          style={{ flex: 1 }}
                          value={gdCallbackInput}
                          onChange={setGdCallbackInput}
                          placeholder="http://127.0.0.1:53682/?code=4/0A...&state=..."
                        />
                        <Button
                          type="primary"
                          theme="solid"
                          loading={gdExchanging}
                          disabled={!gdSession?.session_id || !gdCallbackInput.trim()}
                          onClick={handleExchangeGDriveCode}
                        >
                          换取 Token
                        </Button>
                      </div>
                      <div className="fn-inline-actions">
                        {parsedGdCode && !gdExchangedToken && (
                          <Tag size="small" color="blue" type="light">
                            已识别授权码：{parsedGdCode.slice(0, 14)}…（点击右侧换取 Token）
                          </Tag>
                        )}
                        {gdExchangedToken && (
                          <Tag size="small" color="green" type="solid" prefixIcon={<IconTickCircle />}>
                            Token 已换取并自动填入{gdTokenExpiry ? ` · 有效期至 ${gdTokenExpiry}` : ''}
                          </Tag>
                        )}
                      </div>
                    </div>
                  </div>
                </TabPane>

                <TabPane tab='导入 rclone authorize "drive" Token' itemKey="token">
                  <div className="fn-form-section" style={{ paddingTop: 10 }}>
                    <div className="fn-inline-actions">
                      <Text size="small">在任意电脑终端执行：</Text>
                      <span className="fn-code-pill">rclone authorize &quot;drive&quot;</span>
                      <Button
                        size="small"
                        type="tertiary"
                        theme="light"
                        icon={<IconCopy />}
                        onClick={() => handleCopyText('rclone authorize "drive"', 'rclone 命令')}
                      >
                        复制命令
                      </Button>
                    </div>
                    <div className="fn-field">
                      <label className="fn-field-label">粘贴 rclone 输出的 Token JSON *</label>
                      <TextArea
                        rows={4}
                        className="fn-mono"
                        value={gdRcloneToken}
                        onChange={setGdRcloneToken}
                        placeholder='{"access_token":"ya29...","token_type":"Bearer","refresh_token":"1//...","expiry":"..."}'
                      />
                    </div>
                  </div>
                </TabPane>
              </Tabs>
            </div>
          )}

          {/* Driver 7: SFTP */}
          {driver === 'sftp' && renderSftpForm('add')}

          {/* Driver 8: SMB */}
          {driver === 'smb' && renderSmbForm('add')}

          {/* Driver 9: S3 Object Storage */}
          {driver === 's3' && renderS3Form('add')}

          <Divider margin="4px" />

          {/* Network Proxy & Rate Limit */}
          <div className="fn-two-col">
            <div className="fn-field">
              <div className="fn-field-header">
                <label className="fn-field-label">单网盘代理覆盖（可选）</label>
                {showQuickDirectProxy(driver) && proxyUrl !== 'direct' && (
                  <Text link size="small" onClick={() => setProxyUrl('direct')}>
                    设为直连
                  </Text>
                )}
              </div>
              <Input
                value={proxyUrl}
                onChange={setProxyUrl}
                placeholder="留空继承全局代理；填 direct 强制直连"
              />
            </div>

            <div className="fn-field">
              <label className="fn-field-label">API 请求限频（QPS）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={0}
                max={100}
                step={0.5}
                value={rateLimitQps}
                onChange={(val) => setRateLimitQps(Number(val) || 0)}
              />
              <span className="fn-field-hint">{getQpsHintForDriver(driver)}</span>
            </div>
          </div>

          <Divider margin="4px" />

          {/* Optional rclone crypt client-side encryption */}
          <div className="fn-form-section">
            <div className="fn-settings-row" style={{ alignItems: 'center' }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                <IconShield style={{ color: 'var(--semi-color-success)' }} />
                <div>
                  <div className="fn-settings-row-title">开启 rclone crypt 客户端加密（可选）</div>
                  <div className="fn-field-hint">
                    上传前本地端到端加密，完全兼容开源 <code>rclone</code> 格式。
                  </div>
                </div>
              </div>
              <Switch checked={cryptEnabled} onChange={setCryptEnabled} />
            </div>

            {cryptEnabled && (
              <Card
                style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
              >
                <div className="fn-field">
                  <label className="fn-field-label">文件名加密模式</label>
                  <Select
                    style={{ width: '100%' }}
                    value={cryptFilenameEnc}
                    onChange={(val) => setCryptFilenameEnc(String(val ?? 'standard'))}
                    optionList={[
                      { value: 'standard', label: 'standard（标准文件名加密，推荐）' },
                      { value: 'obfuscate', label: 'obfuscate（轻度混淆，避免长路径超限）' },
                      { value: 'off', label: 'off（仅加密文件内容，保留原文件名）' },
                    ]}
                  />
                </div>

                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">加密密码 (password) *</label>
                    <Input
                      mode="password"
                      value={cryptPassword}
                      onChange={setCryptPassword}
                      placeholder="强口令，用于加密文件数据"
                    />
                  </div>
                  <div className="fn-field">
                    <label className="fn-field-label">盐值密码 (password2，推荐)</label>
                    <Input
                      mode="password"
                      value={cryptPassword2}
                      onChange={setCryptPassword2}
                      placeholder="可选，建议配置以增强安全性"
                    />
                  </div>
                </div>

                <Checkbox
                  checked={cryptBackupConfirmed}
                  onChange={(e) => setCryptBackupConfirmed(Boolean(e.target.checked))}
                >
                  <Text strong type="danger" size="small">
                    我已妥善备份加密密码与盐值：密钥丢失将导致云端密文无法恢复。
                  </Text>
                </Checkbox>
              </Card>
            )}
          </div>
        </div>
      </Modal>

      {/* Edit / Renew Credentials Modal */}
      <Modal
        title={
          editingRemote
            ? `编辑网盘 — ${editingRemote.name} (${DRIVER_META[editingRemote.driver].label})`
            : '编辑网盘'
        }
        visible={Boolean(editingRemote)}
        onCancel={closeEditModal}
        width="min(620px, 94vw)"
        centered
        bodyStyle={{ maxHeight: '72vh', overflowY: 'auto', paddingRight: 6 }}
        footer={
          <div className="fn-modal-footer">
            <Text type="tertiary" size="small">
              敏感凭据留空将保留原有加密值
            </Text>
            <div className="fn-toolbar-actions">
              <Button theme="light" type="tertiary" onClick={closeEditModal}>
                取消
              </Button>
              <Button
                type="primary"
                theme="solid"
                loading={updateMutation.isPending}
                onClick={handleEditSubmit}
              >
                保存更新
              </Button>
            </div>
          </div>
        }
      >
        {editingRemote && (
          <div className="fn-form-section">
            {editingRemote.status === 'auth_expired' && (
              <span className="fn-field-hint-danger">
                当前网盘凭据已过期，更新有效凭据并保存后状态将自动恢复就绪。
              </span>
            )}
            <div className="fn-field">
              <label className="fn-field-label">网盘名称 *</label>
              <Input value={editName} onChange={setEditName} maxLength={48} />
            </div>

            {editingRemote.driver === 'webdav' && (
              <div className="fn-form-section">
                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">WebDAV 服务地址 (URL) *</label>
                    <Input value={editWdUrl} onChange={setEditWdUrl} />
                  </div>
                  <div className="fn-field">
                    <label className="fn-field-label">服务端类型 (Vendor)</label>
                    <Select
                      style={{ width: '100%' }}
                      value={editWdVendor}
                      onChange={(val) => setEditWdVendor(String(val ?? 'standard'))}
                      optionList={[
                        { value: 'standard', label: '标准 WebDAV (Standard)' },
                        { value: 'nextcloud', label: 'Nextcloud' },
                        { value: 'owncloud', label: 'OwnCloud' },
                        { value: 'openlist', label: 'OpenList / AList' },
                      ]}
                    />
                  </div>
                </div>
                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">用户名</label>
                    <Input value={editWdUser} onChange={setEditWdUser} />
                  </div>
                  <div className="fn-field">
                    <label className="fn-field-label">新密码（留空保持不变）</label>
                    <Input
                      mode="password"
                      value={editWdPass}
                      onChange={setEditWdPass}
                      placeholder="留空则保留原已加密密码"
                    />
                  </div>
                </div>
                <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
                  <Switch checked={editWdInsecure} onChange={setEditWdInsecure} size="small" />
                  <Text size="small">允许自签名 HTTPS 证书</Text>
                </div>
              </div>
            )}

            {editingRemote.driver === 'quark' && (
              <div className="fn-form-section">
                <Tabs
                  activeKey={editQuarkTab}
                  onChange={(k) => {
                    const nextTab = k as 'qr' | 'cookie';
                    if (nextTab !== 'qr') {
                      editQuarkQr.cancelIfWaiting();
                    }
                    setEditQuarkTab(nextTab);
                  }}
                  type="line"
                >
                  <TabPane tab="扫码续期（推荐）" itemKey="qr">
                    {renderQuarkQRTab('edit')}
                  </TabPane>
                  <TabPane tab="手动 Cookie" itemKey="cookie">
                    <div className="fn-form-section" style={{ paddingTop: 10 }}>
                      <div className="fn-field">
                        <div className="fn-field-header">
                          <label className="fn-field-label">更新夸克 Cookie（留空保持不变）</label>
                          <Button
                            size="small"
                            type="primary"
                            theme="light"
                            icon={<IconCheckCircleStroked />}
                            loading={editQuarkVerifying}
                            disabled={!editQuarkCookie.trim()}
                            onClick={() => handleVerifyQuarkOrUCCookie('edit', 'quark')}
                          >
                            校验新 Cookie
                          </Button>
                        </div>
                        <TextArea
                          rows={4}
                          className="fn-mono"
                          value={editQuarkCookie}
                          onChange={(val) => {
                            setEditQuarkCookie(val);
                            if (editQuarkVerifyResult) setEditQuarkVerifyResult(null);
                          }}
                          placeholder="仅在 Cookie 失效续期时粘贴新值；留空将保留原 Cookie 不变"
                        />
                      </div>
                      {renderQuarkVerifyPanel(editQuarkVerifyResult, 'quark')}
                    </div>
                  </TabPane>
                </Tabs>

                <div className="fn-field">
                  <label className="fn-field-label">根目录 FID（可选，默认 0 为网盘根目录）</label>
                  <Input
                    className="fn-mono"
                    value={editQuarkRootFolderId}
                    onChange={setEditQuarkRootFolderId}
                    placeholder="0（留空恢复为整个网盘根目录）"
                  />
                </div>
              </div>
            )}

            {editingRemote.driver === 'uc' && (
              <div className="fn-form-section">
                <div className="fn-field">
                  <div className="fn-field-header">
                    <label className="fn-field-label">更新 UC 网盘 Cookie（留空保持不变）</label>
                    <Button
                      size="small"
                      type="primary"
                      theme="light"
                      icon={<IconCheckCircleStroked />}
                      loading={editUcVerifying}
                      disabled={!editUcCookie.trim()}
                      onClick={() => handleVerifyQuarkOrUCCookie('edit', 'uc')}
                    >
                      校验新 Cookie
                    </Button>
                  </div>
                  <TextArea
                    rows={4}
                    className="fn-mono"
                    value={editUcCookie}
                    onChange={(val) => {
                      setEditUcCookie(val);
                      if (editUcVerifyResult) setEditUcVerifyResult(null);
                    }}
                    placeholder="仅在 Cookie 失效续期时粘贴新值；留空将保留原 Cookie 不变"
                  />
                  <span className="fn-field-hint">
                    从 <code>drive.uc.cn</code> 开发者工具 Network 面板复制发往 <code>pc-api.uc.cn</code> 的完整 Cookie。
                  </span>
                </div>
                {renderQuarkVerifyPanel(editUcVerifyResult, 'uc')}
                <div className="fn-field">
                  <label className="fn-field-label">根目录 FID（可选，默认 0 为网盘根目录）</label>
                  <Input
                    className="fn-mono"
                    value={editUcRootFolderId}
                    onChange={setEditUcRootFolderId}
                    placeholder="0（留空恢复为整个网盘根目录）"
                  />
                </div>
              </div>
            )}

            {editingRemote.driver === 'pan123' && renderPan123Form('edit')}

            {editingRemote.driver === 'onedrive' && (
              <div className="fn-form-section">
                <div className="fn-field">
                  <label className="fn-field-label">OneDrive 服务区域</label>
                  <RadioGroup
                    type="button"
                    value={editOdRegion}
                    onChange={(e) => setEditOdRegion(e.target.value as 'global' | 'cn')}
                  >
                    <Radio value="global">国际版 (Global)</Radio>
                    <Radio value="cn">中国版 (21Vianet)</Radio>
                  </RadioGroup>
                </div>
                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">Azure Client ID</label>
                    <Input value={editOdClientId} onChange={setEditOdClientId} placeholder="留空保持不变" />
                  </div>
                  <div className="fn-field">
                    <div className="fn-field-header">
                      <label className="fn-field-label">客户端密钥 (Client Secret)</label>
                      <Tag size="small" color={editOdHasClientSecret ? 'green' : 'grey'} type="light">
                        {editOdHasClientSecret ? '已配置密钥' : '未配置密钥'}
                      </Tag>
                    </div>
                    <Input
                      mode="password"
                      value={editOdClientSecret}
                      onChange={setEditOdClientSecret}
                      placeholder="留空保持原有密钥；填写新值将覆盖"
                    />
                  </div>
                </div>
                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">Tenant ID</label>
                    <Input value={editOdTenantId} onChange={setEditOdTenantId} placeholder="默认 common" />
                  </div>
                  <div className="fn-field">
                    <label className="fn-field-label">Drive Type</label>
                    <Select
                      style={{ width: '100%' }}
                      value={editOdDriveType}
                      onChange={(val) => setEditOdDriveType(String(val ?? ''))}
                      optionList={[
                        { value: '', label: '自动探测' },
                        { value: 'personal', label: 'personal（个人）' },
                        { value: 'business', label: 'business（商业版）' },
                        { value: 'documentLibrary', label: 'documentLibrary（SharePoint）' },
                      ]}
                    />
                  </div>
                </div>
                <div className="fn-field">
                  <label className="fn-field-label">Drive ID（可选，留空自动探测）</label>
                  <Input
                    className="fn-mono"
                    value={editOdDriveId}
                    onChange={setEditOdDriveId}
                    placeholder="留空保持不变或自动探测"
                  />
                </div>
                <div className="fn-field">
                  <label className="fn-field-label">更新 Token JSON（留空保持不变）</label>
                  <TextArea
                    rows={3}
                    className="fn-mono"
                    value={editOdTokenJson}
                    onChange={setEditOdTokenJson}
                    placeholder="仅在重新授权时粘贴新 Token JSON；留空保持原 Token 不变"
                  />
                </div>
              </div>
            )}

            {editingRemote.driver === 'gdrive' && (
              <div className="fn-form-section">
                <div className="fn-two-col">
                  <div className="fn-field">
                    <label className="fn-field-label">Client ID</label>
                    <Input value={editGdClientId} onChange={setEditGdClientId} placeholder="留空保持不变" />
                  </div>
                  <div className="fn-field">
                    <label className="fn-field-label">新 Client Secret（留空保持不变）</label>
                    <Input
                      mode="password"
                      value={editGdClientSecret}
                      onChange={setEditGdClientSecret}
                      placeholder="留空则保留原 Secret"
                    />
                  </div>
                </div>
                <div className="fn-field">
                  <label className="fn-field-label">更新 Token JSON（留空保持不变）</label>
                  <TextArea
                    rows={3}
                    className="fn-mono"
                    value={editGdTokenJson}
                    onChange={setEditGdTokenJson}
                    placeholder="仅在重新授权时粘贴新 Token JSON；留空保持原 Token 不变"
                  />
                </div>
              </div>
            )}

            {editingRemote.driver === 'sftp' && renderSftpForm('edit')}

            {editingRemote.driver === 'smb' && renderSmbForm('edit')}

            {editingRemote.driver === 's3' && renderS3Form('edit')}

            <Divider margin="4px" />

            <div className="fn-two-col">
              <div className="fn-field">
                <div className="fn-field-header">
                  <label className="fn-field-label">单网盘代理覆盖</label>
                  {showQuickDirectProxy(editingRemote.driver) && editProxyUrl !== 'direct' && (
                    <Text link size="small" onClick={() => setEditProxyUrl('direct')}>
                      设为直连
                    </Text>
                  )}
                </div>
                <Input
                  value={editProxyUrl}
                  onChange={setEditProxyUrl}
                  placeholder="留空继承全局代理；填 direct 强制直连"
                />
              </div>

              <div className="fn-field">
                <label className="fn-field-label">API 请求限频（QPS）</label>
                <InputNumber
                  style={{ width: '100%' }}
                  min={0}
                  max={100}
                  step={0.5}
                  value={editRateLimitQps}
                  onChange={(val) => setEditRateLimitQps(Number(val) || 0)}
                />
                <span className="fn-field-hint">{getQpsHintForDriver(editingRemote.driver)}</span>
              </div>
            </div>
          </div>
        )}
      </Modal>

      {/* rclone crypt Independent Decryption Guide Modal */}
      <Modal
        title={
          cryptGuideRemote ? (
            <span className="fn-card-title">
              <IconUnlock style={{ color: 'var(--semi-color-success)' }} />
              <span>rclone crypt 独立解密指南 — {cryptGuideRemote.name}</span>
            </span>
          ) : (
            'rclone crypt 独立解密指南'
          )
        }
        visible={Boolean(cryptGuideRemote)}
        onCancel={() => setCryptGuideRemote(null)}
        width="min(700px, 94vw)"
        centered
        bodyStyle={{ maxHeight: '74vh', overflowY: 'auto', paddingRight: 6 }}
        footer={
          <div className="fn-modal-footer">
            <Text type="tertiary" size="small">
              出于安全考量，界面不回显加密明文密码，请使用个人备份口令
            </Text>
            <Button type="primary" theme="solid" onClick={() => setCryptGuideRemote(null)}>
              我知道了
            </Button>
          </div>
        }
      >
        {cryptGuideRemote &&
          (() => {
            const guide = buildRcloneCryptGuide(cryptGuideRemote);
            const allCmds = guide.commands.map((item) => item.cmd).join('\n');
            return (
              <div className="fn-form-section">
                <Text type="secondary">
                  文件采用标准开源 rclone crypt 格式端到端加密，可随时使用官方 rclone CLI 配合个人口令独立解密恢复。
                </Text>

                <div className="fn-inline-actions">
                  <Tag size="small" color={DRIVER_META[cryptGuideRemote.driver].color} type="light">
                    底层网盘: {DRIVER_META[cryptGuideRemote.driver].label}
                  </Tag>
                  <Tag size="small" color="green" type="light" prefixIcon={<IconLock />}>
                    filename_encryption = {guide.filenameEnc}
                  </Tag>
                  <Tag size="small" color="blue" type="light">
                    directory_name_encryption = {guide.dirNameEnc}
                  </Tag>
                  <Tag size="small" color={guide.hasSalt ? 'amber' : 'grey'} type="light">
                    {guide.hasSalt ? '已启用盐值 (password2)' : '未配置盐值'}
                  </Tag>
                </div>

                {/* Standard rclone.conf template */}
                <Card
                  style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
                  bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 8 }}
                >
                  <div className="fn-field-header">
                    <span className="fn-section-title">
                      <IconShield style={{ color: 'var(--semi-color-primary)' }} /> rclone.conf 配置模板
                    </span>
                    <Button
                      size="small"
                      type="tertiary"
                      theme="light"
                      icon={<IconCopy />}
                      onClick={() => handleCopyText(guide.rcloneConf, 'rclone.conf 模板')}
                    >
                      复制模板
                    </Button>
                  </div>
                  <pre className="fn-code-block">{guide.rcloneConf}</pre>
                  <span className="fn-field-hint">
                    写入 <code>~/.config/rclone/rclone.conf</code>，并将 <code>password</code> /{' '}
                    <code>password2</code> 替换为 <code>rclone obscure</code> 生成的密文。
                  </span>
                </Card>

                {/* Ready-to-copy CLI commands */}
                <Card
                  style={{ backgroundColor: 'var(--semi-color-bg-0)' }}
                  bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
                >
                  <div className="fn-field-header">
                    <span className="fn-section-title">
                      <IconTerminal style={{ color: 'var(--semi-color-info)' }} /> 常用解密命令
                    </span>
                    <Button
                      size="small"
                      type="tertiary"
                      theme="light"
                      icon={<IconCopy />}
                      onClick={() => handleCopyText(allCmds, '全部解密命令')}
                    >
                      复制全部
                    </Button>
                  </div>

                  {guide.commands.map((item) => (
                    <div
                      key={item.step}
                      style={{
                        display: 'flex',
                        flexDirection: 'column',
                        gap: 6,
                        padding: '8px 10px',
                        borderRadius: 'var(--fn-radius-sm)',
                        border: '1px solid var(--semi-color-border)',
                        backgroundColor: 'var(--semi-color-bg-1)',
                      }}
                    >
                      <div className="fn-inline-actions">
                        <Tag size="small" color="cyan" type="light">
                          {item.step}
                        </Tag>
                        <Text size="small" type="secondary">
                          {item.desc}
                        </Text>
                      </div>
                      <div className="fn-field-header">
                        <span className="fn-code-pill" style={{ flex: 1, minWidth: 200 }}>
                          {item.cmd}
                        </span>
                        <Button
                          size="small"
                          type="tertiary"
                          theme="light"
                          icon={<IconCopy />}
                          onClick={() => handleCopyText(item.cmd, `${item.step} 命令`)}
                        >
                          复制
                        </Button>
                      </div>
                    </div>
                  ))}
                </Card>
              </div>
            );
          })()}
      </Modal>
    </div>
  );
}
