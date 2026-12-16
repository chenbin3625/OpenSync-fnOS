import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Checkbox,
  CheckboxGroup,
  Col,
  Collapse,
  Descriptions,
  Divider,
  Input,
  InputGroup,
  InputNumber,
  Modal,
  Progress,
  Radio,
  RadioGroup,
  Row,
  Select,
  SideSheet,
  Slider,
  Space,
  Spin,
  Steps,
  Switch,
  TabPane,
  Tabs,
  Tag,
  TagInput,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconCloud,
  IconCopy,
  IconExternalOpen,
  IconFolder,
  IconKey,
  IconLink,
  IconLock,
  IconQrCode,
  IconRefresh,
  IconSetting,
  IconShield,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type GDriveAuthStartResult,
  type OneDriveAuthStartResult,
  type OneDriveAuthExchangeResult,
  type OneDriveDevicePollResult,
  type OneDriveDeviceStartResult,
  type Pan123VerifyPayload,
  type Pan123VerifyResult,
  type ProviderOAuthStartResult,
  type QuarkQRStartResult,
  type QuarkVerifyResult,
  type RemoteItem,
  type S3VerifyPayload,
  type S3VerifyResult,
  type SFTPHostKeyResult,
  type SyncTaskItem,
  type XunleiVerifyResult,
} from '../../lib/api';
import { copyText } from '../../lib/clipboard';
import {
  FILE_TYPE_GROUPS,
  SYNOLOGY_MODE_LABELS,
  PERSONAL_VAULT_FOLDERS,
  composeIgnoreRules,
  findLocalPathConflict,
  formatLocalPathConflictMessage,
  formatSpeedLimitHint,
} from '../../lib/cloudsync';
import { openExternalUrl } from '../../lib/fnosSdk';
import {
  CONFLICT_POLICY_LABELS,
  DEFAULT_NEW_TASK_MODE,
  DELETE_POLICY_LABELS,
  DRIVER_META,
  MIRROR_LOCAL_DELETE_OPTIONS,
  NUTSTORE_DAV_URL,
  defaultConnectionPollingIntervalSec,
  formatBytes,
  getQpsHintForDriver,
  isNutstoreWebDAV,
  isMirrorMode,
  MAX_CONNECTION_QPS,
  type DriverKey,
  type SyncModeKey,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { usePersonalVaultFilter } from '../../lib/usePersonalVaultFilter';
import { useViewport } from '../../lib/useViewport';
import FileCategoryCheckboxes from '../FileCategoryCheckboxes';
import FolderPickerModal from '../FolderPickerModal';
import MirrorModeNotice from '../MirrorModeNotice';
import DecryptDocSheet from '../modals/DecryptDocSheet';
import ProviderIcon from '../ProviderIcon';
import { EmptyState, ListSkeleton, QrCodeSkeleton } from '../SemiFeedback';
import CloudDriversAuthFields from './CloudDriversAuthFields';
import InternationalRcloneAuthFields, {
  buildInternationalRcloneConfig,
  defaultInternationalRcloneAuthState,
  type InternationalRcloneAuthState,
} from './InternationalRcloneAuthFields';
import RcloneStorageAuthFields from './RcloneStorageAuthFields';
import ProviderPickerWall from './ProviderPickerWall';
import CapabilityComparison from './CapabilityComparison';
import {
  buildAzureBlobConfig,
  buildBoxConfig,
  buildSeafileConfig,
  defaultRcloneStorageAuthState,
  rcloneStorageAuthStateFromRemote,
  type RcloneStorageAuthState,
} from './rcloneStorageConfig';
import PikPakAuthFields, {
  buildPikPakConfig,
  createDefaultPikPakAuthState,
  type PikPakAuthState,
} from './PikPakAuthFields';
import WPSAuthFields, {
  buildWPSConfig,
  DEFAULT_WPS_AUTH_STATE,
  type WPSAuthState,
} from './WPSAuthFields';
import XunleiAuthFields, {
  DEFAULT_XUNLEI_AUTH_VALUES,
  toXunleiConfigPayload,
  type XunleiAuthValues,
} from './XunleiAuthFields';
import GuangYaPanAuthFields, {
  DEFAULT_GUANGYAPAN_AUTH_VALUES,
  DEFAULT_GUANGYAPAN_CLIENT_ID,
  toGuangYaPanConfigPayload,
  type GuangYaPanAuthValues,
} from './GuangYaPanAuthFields';
import { buildCloud139Config, type Cloud139AuthState } from './cloud139Config';
import { buildCloud189Config } from './cloud189Config';
import { buildPan115Config, type Pan115AuthState } from './pan115Config';
import {
  S3_PROVIDER_PRESETS,
  applyS3PresetPatch,
  buildS3Config,
  buildS3VerifyPayload,
  s3PresetFor,
  type S3EtagMd5Default,
  type S3ListVersionDefault,
} from './s3Config';
import { CapabilityRecommendations } from '../ProviderCapabilities';
import { BACKUP_POLICY, TaskFilterTester, TaskPolicyExamples, TaskPrecheckResult, TaskStartOptions, useTaskPrecheck } from '../TaskCreationOptions';

const { Text } = Typography;

const GDRIVE_REDIRECT_URI = 'http://127.0.0.1:53682/';
const ONEDRIVE_REDIRECT_URI = 'http://localhost:53682/';

const WIZARD_STEP_TITLES = ['选择云提供商', '账号认证', '任务设置', '确认摘要'] as const;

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

function isValidPortString(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed) return true;
  if (!/^\d+$/.test(trimmed)) return false;
  const n = Number(trimmed);
  return Number.isInteger(n) && n >= 1 && n <= 65535;
}

function isDirectByDefaultDriver(drv: DriverKey): boolean {
  return (
    drv === 'quark' ||
    drv === 'uc' ||
    drv === 'pan123' ||
    drv === 'cloud189' ||
    drv === 'cloud139' ||
    drv === 'wopan' ||
    drv === 'pan115' ||
    drv === 'aliyundrive' ||
    drv === 'baidupan' ||
    drv === 'ctfile' ||
    drv === 'huaweidrive' ||
    drv === 'sftp' ||
    drv === 'smb'
  );
}

export function getDefaultProxyForDriver(drv: DriverKey): string {
  return isDirectByDefaultDriver(drv) ? 'direct' : '';
}

function isMaskedPlaceholder(value: string | undefined): boolean {
  if (!value) return true;
  const trimmed = value.trim();
  return trimmed === '' || /^\*+$/.test(trimmed) || trimmed === '******' || trimmed === '[REDACTED]';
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

function gdriveAuthTab(config?: Record<string, string>): 'byoc' | 'token' {
  if (config?.auth_mode === 'byoc_desktop') return 'byoc';
  if (config?.auth_mode === 'rclone_token') return 'token';
  return config && isMaskedPlaceholder(config.client_id) ? 'token' : 'byoc';
}

function formatCountdown(sec: number): string {
  const safe = Math.max(0, Math.floor(sec));
  const m = Math.floor(safe / 60);
  const s = safe % 60;
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
}

function normalizeRemotePathInput(raw: string): string {
  const cleaned = raw.trim().replace(/\\/g, '/').replace(/^\/+|\/+$/g, '');
  return cleaned ? `/${cleaned}` : '/';
}

/* =====================================================================
   Shared Quark QR Session Hook
   ===================================================================== */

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

  // Cancel active session when deactivated
  useEffect(() => {
    if (!active && (activeSessionIdRef.current || status === 'waiting')) {
      reset();
    }
  }, [active, status, reset]);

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

/* =====================================================================
   Shared Driver Auth State & Validation (Reused by ReauthRemoteModal)
   ===================================================================== */

export interface DriverAuthState extends Cloud139AuthState, Pan115AuthState {
  // WebDAV
  wdUrl: string;
  wdVendor: string;
  wdUser: string;
  wdPass: string;
  wdHasPass: boolean;
  wdInsecure: boolean;
  // Quark
  quarkTab: 'qr' | 'cookie';
  quarkCookie: string;
  quarkRootFolderId: string;
  // UC
  ucCookie: string;
  ucRootFolderId: string;
  // 123Pan
  p123Protocol: 'open_api' | 'web';
  p123ClientId: string;
  p123ClientSecret: string;
  p123HasClientSecret: boolean;
  p123AccessToken: string;
  p123TokenExpiresAt: string;
  p123WebUser: string;
  p123WebPassword: string;
  p123HasWebPassword: boolean;
  p123RootFolderId: string;
  p123UploadConcurrency: number;
  p123UseDirectLink: boolean;
  p123DirectLinkKey: string;
  p123HasDirectLinkKey: boolean;
  p123DirectLinkTtl: number;
  // Cloud189 (天翼云盘)
  c189Type: 'personal' | 'family';
  c189Username: string;
  c189Password: string;
  c189HasPassword: boolean;
  c189SmsCode: string;
  c189AccessToken: string;
  c189RefreshToken: string;
  c189HasRefreshToken: boolean;
  c189SessionKey: string;
  c189SessionSecret: string;
  c189DeviceId: string;
  c189UserFinger: string;
  c189FamilyId: string;
  c189RootFolderId: string;
  c189RapidUpload: boolean;
  c189UploadConcurrency: number;
  // WoPan (联通云盘)
  wopanRefreshToken: string;
  wopanHasRefreshToken: boolean;
  wopanAccessToken: string;
  wopanHasAccessToken: boolean;
  wopanRootFolderId: string;
  wopanFamilyId: string;
  wopanUserAgent: string;
  // AliyunDrive (阿里云盘 OpenAPI)
  aliDriveType: 'resource' | 'backup' | 'default';
  aliDriveId: string;
  aliClientId: string;
  aliClientSecret: string;
  aliHasClientSecret: boolean;
  aliRefreshToken: string;
  aliHasRefreshToken: boolean;
  aliAccessToken: string;
  aliTokenExpiresAt: string;
  aliApiUrlAddress: string;
  aliRootFolderId: string;
  aliRemoveWay: 'trash' | 'delete';
  aliRapidUpload: boolean;
  aliUploadConcurrency: number;
  // BaiduPan (百度网盘 OpenAPI)
  baiduClientId: string;
  baiduClientSecret: string;
  baiduHasClientSecret: boolean;
  baiduRefreshToken: string;
  baiduHasRefreshToken: boolean;
  baiduAccessToken: string;
  baiduTokenExpiresAt: string;
  baiduApiUrlAddress: string;
  baiduRootPath: string;
  baiduDownloadApi: 'official' | 'crack';
  baiduCustomCrackUa: string;
  baiduUploadConcurrency: number;
  ctfileSession: string;
  ctfileHasSession: boolean;
  ctfileCloudType: 'public' | 'private';
  ctfileRootFolderId: string;
  // Huawei Drive
  huaweiClientId: string;
  huaweiClientSecret: string;
  huaweiHasClientSecret: boolean;
  huaweiTokenJson: string;
  huaweiHasToken: boolean;
  huaweiRootFolderId: string;
  // OneDrive
  odTab: 'auth_code' | 'device_code' | 'rclone_token';
  odRegion: 'global' | 'cn';
  odClientId: string;
  odClientSecret: string;
  odHasClientSecret: boolean;
  odTenantId: string;
  odRedirectUri: string;
  odDriveId: string;
  odDriveType: string;
  odTokenJson: string;
  odHasToken: boolean;
  // Google Drive
  gdTab: 'byoc' | 'token';
  gdClientId: string;
  gdClientSecret: string;
  gdHasClientSecret: boolean;
  gdExchangedToken: string;
  gdCallbackInput: string;
  gdRedirectUri: string;
  gdRcloneToken: string;
  gdHasToken: boolean;
  gdTeamDriveId: string;
  // SFTP
  sftpHost: string;
  sftpPort: string;
  sftpUser: string;
  sftpAuthMode: 'password' | 'key' | 'both';
  sftpPass: string;
  sftpHasPass: boolean;
  sftpKeyPem: string;
  sftpHasKeyPem: boolean;
  sftpKeyFilePass: string;
  sftpHasKeyFilePass: boolean;
  sftpHostKeys: string;
  // SMB
  smbHost: string;
  smbPort: string;
  smbUser: string;
  smbPass: string;
  smbHasPass: boolean;
  smbDomain: string;
  smbSpn: string;
  smbHideSpecialShare: boolean;
  smbCaseInsensitive: boolean;
  // S3
  s3Provider: string;
  s3Endpoint: string;
  s3Region: string;
  s3Bucket: string;
  s3AccessKeyId: string;
  s3SecretAccessKey: string;
  s3HasSecret: boolean;
  s3SessionToken: string;
  s3HasSessionToken: boolean;
  s3UserAgentSuffix: string;
  s3ForcePathStyle: string;
  s3ListVersion: S3ListVersionDefault;
  s3DisableHttp2: boolean;
  s3EtagMd5: S3EtagMd5Default;
  s3ChunkSize: string;
  s3StorageClass: string;
  s3Sse: string;
  s3Insecure: boolean;
  wps: WPSAuthState;
  xunlei: XunleiAuthValues;
  guangyapan: GuangYaPanAuthValues;
  pikpak: PikPakAuthState;
  intl: InternationalRcloneAuthState;
  rcloneStorage: RcloneStorageAuthState;
}

export function createDefaultDriverAuthState(): DriverAuthState {
  return {
    wdUrl: '',
    wdVendor: 'standard',
    wdUser: '',
    wdPass: '',
    wdHasPass: false,
    wdInsecure: false,

    quarkTab: 'qr',
    quarkCookie: '',
    quarkRootFolderId: '',

    ucCookie: '',
    ucRootFolderId: '',

    p123Protocol: 'open_api',
    p123ClientId: '',
    p123ClientSecret: '',
    p123HasClientSecret: false,
    p123AccessToken: '',
    p123TokenExpiresAt: '',
    p123WebUser: '',
    p123WebPassword: '',
    p123HasWebPassword: false,
    p123RootFolderId: '',
    p123UploadConcurrency: 3,
    p123UseDirectLink: false,
    p123DirectLinkKey: '',
    p123HasDirectLinkKey: false,
    p123DirectLinkTtl: 30,

    c189Type: 'personal',
    c189Username: '',
    c189Password: '',
    c189HasPassword: false,
    c189SmsCode: '',
    c189AccessToken: '',
    c189RefreshToken: '',
    c189HasRefreshToken: false,
    c189SessionKey: '',
    c189SessionSecret: '',
    c189DeviceId: '',
    c189UserFinger: '',
    c189FamilyId: '',
    c189RootFolderId: '',
    c189RapidUpload: true,
    c189UploadConcurrency: 3,

    c139Tab: 'qr',
    c139Authorization: '',
    c139HasAuthorization: false,
    c139TokenExpiresAt: '',
    c139RootFolderId: '',
    c139ClientType: 'pc',
    c139RemoveWay: 'trash',
    c139UploadConcurrency: 2,

    wopanRefreshToken: '',
    wopanHasRefreshToken: false,
    wopanAccessToken: '',
    wopanHasAccessToken: false,
    wopanRootFolderId: '',
    wopanFamilyId: '',
    wopanUserAgent: '',

    p115Tab: 'cookie',
    p115Cookie: '',
    p115HasCookie: false,
    p115ClientId: '',
    p115ClientSecret: '',
    p115AccessToken: '',
    p115HasAccessToken: false,
    p115RefreshToken: '',
    p115HasRefreshToken: false,
    p115TokenExpiresAt: '',
    p115RootFolderId: '',
    p115UploadConcurrency: 2,

    aliDriveType: 'resource',
    aliDriveId: '',
    aliClientId: '',
    aliClientSecret: '',
    aliHasClientSecret: false,
    aliRefreshToken: '',
    aliHasRefreshToken: false,
    aliAccessToken: '',
    aliTokenExpiresAt: '',
    aliApiUrlAddress: 'https://api.oplist.org/alicloud/renewapi',
    aliRootFolderId: '',
    aliRemoveWay: 'trash',
    aliRapidUpload: true,
    aliUploadConcurrency: 2,

    baiduClientId: '',
    baiduClientSecret: '',
    baiduHasClientSecret: false,
    baiduRefreshToken: '',
    baiduHasRefreshToken: false,
    baiduAccessToken: '',
    baiduTokenExpiresAt: '',
    baiduApiUrlAddress: 'https://api.oplist.org/baiduyun/renewapi',
    baiduRootPath: '/',
    baiduDownloadApi: 'official',
    baiduCustomCrackUa: 'netdisk',
    baiduUploadConcurrency: 3,

    ctfileSession: '',
    ctfileHasSession: false,
    ctfileCloudType: 'public',
    ctfileRootFolderId: '',

    huaweiClientId: '',
    huaweiClientSecret: '',
    huaweiHasClientSecret: false,
    huaweiTokenJson: '',
    huaweiHasToken: false,
    huaweiRootFolderId: '',

    odTab: 'auth_code',
    odRegion: 'global',
    odClientId: '',
    odClientSecret: '',
    odHasClientSecret: false,
    odTenantId: 'common',
    odRedirectUri: ONEDRIVE_REDIRECT_URI,
    odDriveId: '',
    odDriveType: '',
    odTokenJson: '',
    odHasToken: false,

    gdTab: 'byoc',
    gdClientId: '',
    gdClientSecret: '',
    gdHasClientSecret: false,
    gdExchangedToken: '',
    gdCallbackInput: '',
    gdRedirectUri: GDRIVE_REDIRECT_URI,
    gdRcloneToken: '',
    gdHasToken: false,
    gdTeamDriveId: '',

    sftpHost: '',
    sftpPort: '22',
    sftpUser: '',
    sftpAuthMode: 'password',
    sftpPass: '',
    sftpHasPass: false,
    sftpKeyPem: '',
    sftpHasKeyPem: false,
    sftpKeyFilePass: '',
    sftpHasKeyFilePass: false,
    sftpHostKeys: '',

    smbHost: '',
    smbPort: '445',
    smbUser: '',
    smbPass: '',
    smbHasPass: false,
    smbDomain: 'WORKGROUP',
    smbSpn: '',
    smbHideSpecialShare: true,
    smbCaseInsensitive: true,

    s3Provider: 'AWS',
    s3Endpoint: '',
    s3Region: 'us-east-1',
    s3Bucket: '',
    s3AccessKeyId: '',
    s3SecretAccessKey: '',
    s3HasSecret: false,
    s3SessionToken: '',
    s3HasSessionToken: false,
    s3UserAgentSuffix: '',
    s3ForcePathStyle: 'false',
    s3ListVersion: '2',
    s3DisableHttp2: false,
    s3EtagMd5: 'auto',
    s3ChunkSize: '8M',
    s3StorageClass: '',
    s3Sse: '',
    s3Insecure: false,

    wps: { ...DEFAULT_WPS_AUTH_STATE },
    xunlei: { ...DEFAULT_XUNLEI_AUTH_VALUES },
    guangyapan: { ...DEFAULT_GUANGYAPAN_AUTH_VALUES },
    pikpak: createDefaultPikPakAuthState(),
    intl: defaultInternationalRcloneAuthState(),
    rcloneStorage: defaultRcloneStorageAuthState(),
  };
}

export function createDriverAuthStateFromRemote(rm: RemoteItem): DriverAuthState {
  const cfg = rm.config ?? {};
  const base = createDefaultDriverAuthState();
  const wpsMode = (cfg.mode ?? '').trim().toLowerCase();
  const sftpHasPass = Boolean(cfg.pass);
  const sftpHasKey = Boolean(cfg.key_pem);
  const sftpAuthMode: 'password' | 'key' | 'both' =
    cfg.auth_mode === 'password' || cfg.auth_mode === 'key' || cfg.auth_mode === 'both'
      ? cfg.auth_mode
      : sftpHasPass && sftpHasKey
        ? 'both'
        : sftpHasKey
          ? 'key'
          : 'password';
  const odFlow =
    cfg.auth_flow === 'device_code' || cfg.auth_flow === 'rclone_token'
      ? cfg.auth_flow
      : 'auth_code';
  const pan123Protocol = cfg.protocol?.trim().toLowerCase();

  return {
    ...base,
    wdUrl: cfg.url || '',
    wdVendor: isNutstoreWebDAV(rm.driver, cfg.vendor) ? 'nutstore' : cfg.vendor || 'standard',
    wdUser: cfg.user || '',
    wdPass: '',
    wdHasPass: Boolean(cfg.pass),
    wdInsecure: cfg.insecure_skip_verify === 'true',

    quarkTab: 'qr',
    quarkCookie: '',
    quarkRootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',

    ucCookie: '',
    ucRootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',

    p123Protocol: pan123Protocol === 'web' || pan123Protocol === 'personal' ? 'web' : 'open_api',
    p123ClientId: isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    p123ClientSecret: '',
    p123HasClientSecret: Boolean(cfg.client_secret),
    p123AccessToken: '',
    p123TokenExpiresAt: pan123Protocol === 'web' || pan123Protocol === 'personal' ? '' : (cfg.token_expires_at || ''),
    p123WebUser: isMaskedPlaceholder(cfg.web_user) ? '' : (cfg.web_user ?? ''),
    p123WebPassword: '',
    p123HasWebPassword: Boolean(cfg.web_password),
    p123RootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',
    p123UploadConcurrency: Math.min(8, Math.max(1, Number(cfg.upload_concurrency) || 3)),
    p123UseDirectLink: cfg.use_direct_link === 'true',
    p123DirectLinkKey: '',
    p123HasDirectLinkKey: Boolean(cfg.direct_link_key),
    p123DirectLinkTtl: Math.max(1, Number(cfg.direct_link_ttl) || 30),

    c189Type: cfg.type === 'family' ? 'family' : 'personal',
    c189Username: isMaskedPlaceholder(cfg.username) ? '' : (cfg.username ?? ''),
    c189Password: '',
    c189HasPassword: Boolean(cfg.password),
    c189SmsCode: '',
    c189AccessToken: '',
    c189RefreshToken: '',
    c189HasRefreshToken: Boolean(cfg.refresh_token),
    c189SessionKey: '',
    c189SessionSecret: '',
    c189DeviceId: isMaskedPlaceholder(cfg.device_id) ? '' : (cfg.device_id ?? ''),
    c189UserFinger: isMaskedPlaceholder(cfg.user_finger) ? '' : (cfg.user_finger ?? ''),
    c189FamilyId: isMaskedPlaceholder(cfg.family_id) ? '' : (cfg.family_id ?? ''),
    c189RootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '-11' ? cfg.root_folder_id : '',
    c189RapidUpload: cfg.rapid_upload !== 'false',
    c189UploadConcurrency: Math.min(8, Math.max(1, Number(cfg.upload_concurrency) || 3)),

    c139Tab: 'qr',
    c139Authorization: '',
    c139HasAuthorization: Boolean(cfg.authorization || cfg.access_token),
    c139TokenExpiresAt: cfg.token_expires_at || '',
    c139RootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '/' ? cfg.root_folder_id : '',
    c139ClientType: cfg.client_type === 'web' ? 'web' : 'pc',
    c139RemoveWay: cfg.remove_way === 'delete' ? 'delete' : 'trash',
    c139UploadConcurrency: Math.min(6, Math.max(1, Number(cfg.upload_concurrency) || 2)),

    wopanRefreshToken: '',
    wopanHasRefreshToken: Boolean(cfg.refresh_token),
    wopanAccessToken: '',
    wopanHasAccessToken: Boolean(cfg.access_token),
    wopanRootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',
    wopanFamilyId: cfg.family_id || '',
    wopanUserAgent: cfg.user_agent || '',

    p115Tab: cfg.login_mode === 'cookie' ? 'cookie' : cfg.client_id ? 'qr' : 'token',
    p115Cookie: '',
    p115HasCookie: Boolean(cfg.cookie),
    p115ClientId: isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    p115ClientSecret: '',
    p115AccessToken: '',
    p115HasAccessToken: Boolean(cfg.access_token),
    p115RefreshToken: '',
    p115HasRefreshToken: Boolean(cfg.refresh_token),
    p115TokenExpiresAt: '',
    p115RootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',
    p115UploadConcurrency: Math.min(6, Math.max(1, Number(cfg.upload_concurrency) || 2)),

    aliDriveType:
      cfg.drive_type === 'backup' ? 'backup' : cfg.drive_type === 'default' ? 'default' : 'resource',
    aliDriveId: isMaskedPlaceholder(cfg.drive_id) ? '' : (cfg.drive_id ?? ''),
    aliClientId: isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    aliClientSecret: '',
    aliHasClientSecret: Boolean(cfg.client_secret),
    aliRefreshToken: '',
    aliHasRefreshToken: Boolean(cfg.refresh_token),
    aliAccessToken: '',
    aliTokenExpiresAt: '',
    aliApiUrlAddress:
      !isMaskedPlaceholder(cfg.api_url_address) && cfg.api_url_address
        ? cfg.api_url_address
        : 'https://api.oplist.org/alicloud/renewapi',
    aliRootFolderId: cfg.root_folder_id && cfg.root_folder_id !== 'root' ? cfg.root_folder_id : '',
    aliRemoveWay: cfg.remove_way === 'delete' ? 'delete' : 'trash',
    aliRapidUpload: cfg.rapid_upload !== 'false',
    aliUploadConcurrency: Math.min(6, Math.max(1, Number(cfg.upload_concurrency) || 2)),

    baiduClientId: isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    baiduClientSecret: '',
    baiduHasClientSecret: Boolean(cfg.client_secret),
    baiduRefreshToken: '',
    baiduHasRefreshToken: Boolean(cfg.refresh_token),
    baiduAccessToken: '',
    baiduTokenExpiresAt: '',
    baiduApiUrlAddress:
      !isMaskedPlaceholder(cfg.api_url_address) && cfg.api_url_address
        ? cfg.api_url_address
        : 'https://api.oplist.org/baiduyun/renewapi',
    baiduRootPath: cfg.root_path || '/',
    baiduDownloadApi: cfg.download_api === 'crack' ? 'crack' : 'official',
    baiduCustomCrackUa: cfg.custom_crack_ua || 'netdisk',
    baiduUploadConcurrency: Math.min(8, Math.max(1, Number(cfg.upload_concurrency) || 3)),

    ctfileSession: '',
    ctfileHasSession: Boolean(cfg.session),
    ctfileCloudType: cfg.cloud_type?.trim().toLowerCase() === 'private' ? 'private' : 'public',
    ctfileRootFolderId: cfg.root_folder_id ?? '',

    huaweiClientId: cfg.client_id || '',
    huaweiClientSecret: '',
    huaweiHasClientSecret: Boolean(cfg.client_secret),
    huaweiTokenJson: '',
    huaweiHasToken: Boolean(cfg.token),
    huaweiRootFolderId: cfg.root_folder_id || '',

    odTab: odFlow,
    odRegion: cfg.region === 'cn' ? 'cn' : 'global',
    odClientId: isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    odClientSecret: '',
    odHasClientSecret: Boolean(cfg.client_secret),
    odTenantId: cfg.tenant_id || 'common',
    odRedirectUri: cfg.redirect_uri || ONEDRIVE_REDIRECT_URI,
    odDriveId: isMaskedPlaceholder(cfg.drive_id) ? '' : (cfg.drive_id ?? ''),
    odDriveType: cfg.drive_type || '',
    odTokenJson: '',
    odHasToken: Boolean(cfg.token),

    gdTab: gdriveAuthTab(cfg),
    gdClientId: isMaskedPlaceholder(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    gdClientSecret: '',
    gdHasClientSecret: Boolean(cfg.client_secret),
    gdExchangedToken: '',
    gdCallbackInput: '',
    gdRedirectUri: cfg.redirect_uri || GDRIVE_REDIRECT_URI,
    gdRcloneToken: '',
    gdHasToken: Boolean(cfg.token),
    gdTeamDriveId: cfg.team_drive || '',

    sftpHost: cfg.host || '',
    sftpPort: cfg.port || '22',
    sftpUser: isMaskedPlaceholder(cfg.user) ? '' : (cfg.user ?? ''),
    sftpAuthMode,
    sftpPass: '',
    sftpHasPass,
    sftpKeyPem: '',
    sftpHasKeyPem: sftpHasKey,
    sftpKeyFilePass: '',
    sftpHasKeyFilePass: Boolean(cfg.key_file_pass),
    sftpHostKeys: isMaskedPlaceholder(cfg.host_keys) ? '' : (cfg.host_keys ?? ''),

    smbHost: cfg.host || '',
    smbPort: cfg.port || '445',
    smbUser: isMaskedPlaceholder(cfg.user) ? '' : (cfg.user ?? ''),
    smbPass: '',
    smbHasPass: Boolean(cfg.pass),
    smbDomain: cfg.domain || 'WORKGROUP',
    smbSpn: isMaskedPlaceholder(cfg.spn) ? '' : (cfg.spn ?? ''),
    smbHideSpecialShare: cfg.hide_special_share !== 'false',
    smbCaseInsensitive: cfg.case_insensitive !== 'false',

    s3Provider: cfg.provider || 'AWS',
    s3Endpoint: cfg.endpoint || '',
    s3Region: cfg.region || 'us-east-1',
    s3Bucket: cfg.bucket || '',
    s3AccessKeyId: isMaskedPlaceholder(cfg.access_key_id) ? '' : (cfg.access_key_id ?? ''),
    s3SecretAccessKey: '',
    s3HasSecret: Boolean(cfg.secret_access_key),
    s3SessionToken: '',
    s3HasSessionToken: Boolean(cfg.session_token),
    s3UserAgentSuffix: cfg.user_agent_suffix ?? '',
    s3ForcePathStyle:
      cfg.force_path_style === 'true' || cfg.force_path_style === 'false' ? cfg.force_path_style : '',
    s3ListVersion: cfg.list_version === '1' || cfg.list_version === '2' ? cfg.list_version : 'auto',
    s3DisableHttp2: cfg.disable_http2 === 'true',
    s3EtagMd5:
      cfg.etag_md5 === 'true' || cfg.etag_md5 === 'always' || cfg.etag_md5 === 'trust'
        ? 'true'
        : cfg.etag_md5 === 'false' || cfg.etag_md5 === 'never' || cfg.etag_md5 === 'untrust'
          ? 'false'
          : 'auto',
    s3ChunkSize: cfg.chunk_size || '8M',
    s3StorageClass: cfg.storage_class || '',
    s3Sse: cfg.server_side_encryption || '',
    s3Insecure: cfg.insecure_skip_verify === 'true',

    wps: {
      ...DEFAULT_WPS_AUTH_STATE,
      mode: ['business', 'company', 'enterprise'].includes(wpsMode)
        ? 'business'
        : ['personal', 'personal_account'].includes(wpsMode)
          ? 'personal'
          : 'auto',
      userAgent: cfg.user_agent || '',
      cookieExpiresAt: cfg.cookie_expires_at || '',
    },
    xunlei: {
      ...DEFAULT_XUNLEI_AUTH_VALUES,
      accessToken: cfg.access_token ? '********' : '',
      refreshToken: cfg.refresh_token ? '********' : '',
      clientSecret: cfg.client_secret ? '********' : '',
      clientId: cfg.client_id || DEFAULT_XUNLEI_AUTH_VALUES.clientId,
      clientVersion: cfg.client_version || DEFAULT_XUNLEI_AUTH_VALUES.clientVersion,
      packageName: cfg.package_name || DEFAULT_XUNLEI_AUTH_VALUES.packageName,
      deviceId: cfg.device_id || '',
      rootFolderId: cfg.root_folder_id || '',
      space: cfg.space || '',
      apiBaseUrl: cfg.api_base_url || '',
      authBaseUrl: cfg.auth_base_url || '',
      uploadConcurrency: Math.min(16, Math.max(1, Number(cfg.upload_concurrency) || 3)),
    },
    guangyapan: {
      ...DEFAULT_GUANGYAPAN_AUTH_VALUES,
      tab: cfg.access_token || cfg.refresh_token ? 'token' : 'qr',
      accessToken: '',
      refreshToken: '',
      tokenExpiresAt: cfg.token_expires_at || '',
      clientId:
        cfg.client_id && !isMaskedPlaceholder(cfg.client_id)
          ? cfg.client_id
          : DEFAULT_GUANGYAPAN_CLIENT_ID,
      rootFolderId: cfg.root_folder_id || '',
    },
    pikpak: {
      ...createDefaultPikPakAuthState(),
      authMode: cfg.username ? 'password' : 'token',
      platform: cfg.platform === 'android' || cfg.platform === 'pc' ? cfg.platform : 'web',
      username: cfg.username || '',
      tokenExpiresAt: cfg.token_expires_at || '',
      deviceId: cfg.device_id || '',
      rootFolderId: cfg.root_folder_id || '',
      userAgent: cfg.user_agent || '',
      uploadConcurrency: Math.min(16, Math.max(1, Number(cfg.upload_concurrency) || 4)),
    },
    intl: {
      ...defaultInternationalRcloneAuthState(),
      dropboxClientId: cfg.client_id || '',
      dropboxChunkSize: cfg.chunk_size || '48Mi',
      dropboxSharedFiles: cfg.shared_files === 'true',
      dropboxSharedFolders: cfg.shared_folders === 'true',
      megaUser: cfg.user || '',
      megaHardDelete: cfg.hard_delete === 'true',
      megaUseHTTPS: cfg.use_https === 'true',
      pcloudUsername: cfg.username || '',
      pcloudAuthMode:
        cfg.auth_mode === 'password' || (!cfg.auth_mode && Boolean(cfg.username))
          ? 'password'
          : 'token',
      pcloudHostname: cfg.hostname === 'eapi.pcloud.com' ? 'eapi.pcloud.com' : 'api.pcloud.com',
      pcloudRootFolderId: cfg.root_folder_id || 'd0',
      icloudAppleId: cfg.apple_id || '',
      icloudClientId: cfg.client_id || '',
      icloudRegion: cfg.region === 'china' ? 'china' : 'global',
    },
    rcloneStorage: rcloneStorageAuthStateFromRemote(rm),
  };
}

export function validateAndBuildDriverConfig(params: {
  driver: DriverKey;
  mode: 'create' | 'edit';
  state: DriverAuthState;
  existingConfig?: Record<string, string>;
}): { config: Record<string, string> } | { error: string } {
  const { driver, mode, state, existingConfig } = params;
  const isEdit = mode === 'edit';
  const config: Record<string, string> = {};

  if (driver === 'webdav') {
    const nutstore = isNutstoreWebDAV(driver, state.wdVendor);
    const url = state.wdUrl.trim() || (nutstore ? NUTSTORE_DAV_URL : '');
    if (!url) {
      return { error: '请填写 WebDAV 服务地址 (URL)' };
    }
    if (!nutstore) {
      try {
        const parsed = new URL(url);
        if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || !parsed.hostname) {
          return { error: 'WebDAV 服务地址必须是有效的 HTTP 或 HTTPS URL' };
        }
        if (parsed.username || parsed.password || parsed.search || parsed.hash) {
          return { error: 'WebDAV 服务地址不能包含账号密码、查询参数或片段' };
        }
      } catch {
        return { error: 'WebDAV 服务地址必须是有效的 HTTP 或 HTTPS URL' };
      }
    }
    if (nutstore) {
      if (!/^https:\/\//i.test(url)) {
        return { error: '请填写坚果云的 HTTPS WebDAV 地址' };
      }
      const user = state.wdUser.trim();
      const pass = state.wdPass.trim();
      if (
        !user || user.includes(':') || user === '********' ||
        pass === '********' || (!pass && !(isEdit && state.wdHasPass))
      ) {
        return { error: '请填写有效的坚果云账号和第三方应用密码' };
      }
    }
    config.url = url;
    config.vendor = nutstore ? 'nutstore' : state.wdVendor || 'standard';
    if (isEdit || state.wdUser.trim()) {
      config.user = state.wdUser.trim();
    }
    if (state.wdPass) {
      config.pass = state.wdPass;
    }
    config.insecure_skip_verify = !nutstore && state.wdInsecure ? 'true' : 'false';
  } else if (driver === 'quark') {
    if (!isEdit && !state.quarkCookie.trim()) {
      return { error: '请先使用夸克 App 扫码登录，或粘贴夸克网盘浏览器 Cookie' };
    }
    if (state.quarkCookie.trim()) {
      config.cookie = state.quarkCookie.trim();
    }
    const nextRoot = state.quarkRootFolderId.trim();
    if (nextRoot) {
      config.root_folder_id = nextRoot;
    } else if (isEdit && existingConfig?.root_folder_id) {
      config.root_folder_id = '0';
    }
  } else if (driver === 'uc') {
    if (!isEdit && !state.ucCookie.trim()) {
      return { error: '请粘贴 UC 网盘浏览器 Cookie' };
    }
    if (state.ucCookie.trim()) {
      config.cookie = state.ucCookie.trim();
    }
    const nextRoot = state.ucRootFolderId.trim();
    if (nextRoot) {
      config.root_folder_id = nextRoot;
    } else if (isEdit && existingConfig?.root_folder_id) {
      config.root_folder_id = '0';
    }
  } else if (driver === 'pan123') {
    const trimmedRoot = state.p123RootFolderId.trim();
    if (trimmedRoot && !/^\d+$/.test(trimmedRoot)) {
      return { error: '123 云盘根目录 ID 必须为非负数字（默认 0）' };
    }
    config.protocol = state.p123Protocol;
    if (state.p123Protocol === 'open_api') {
      if (
        !isEdit &&
        !(state.p123ClientId.trim() && state.p123ClientSecret.trim()) &&
        !state.p123AccessToken.trim()
      ) {
        return { error: '请填写 123 云盘开放平台 Client ID 与 Client Secret，或直接填写 Access Token' };
      }
      if (state.p123ClientId.trim()) config.client_id = state.p123ClientId.trim();
      if (state.p123ClientSecret.trim()) config.client_secret = state.p123ClientSecret.trim();
      if (state.p123AccessToken.trim()) {
        config.access_token = state.p123AccessToken.trim();
        if (state.p123TokenExpiresAt.trim()) config.token_expires_at = state.p123TokenExpiresAt.trim();
      }
      config.use_direct_link = state.p123UseDirectLink ? 'true' : 'false';
      if (state.p123UseDirectLink) {
        if (state.p123DirectLinkKey.trim()) config.direct_link_key = state.p123DirectLinkKey.trim();
        config.direct_link_ttl = String(Math.max(1, Math.round(state.p123DirectLinkTtl || 30)));
      }
    } else {
      if (
        !isEdit &&
        !(state.p123WebUser.trim() && state.p123WebPassword) &&
        !state.p123AccessToken.trim()
      ) {
        return { error: '请填写 123 云盘手机号/邮箱与登录密码，或直接填写 Web Access Token' };
      }
      if (state.p123WebUser.trim()) config.web_user = state.p123WebUser.trim();
      if (state.p123WebPassword) config.web_password = state.p123WebPassword;
      if (state.p123AccessToken.trim()) {
        config.access_token = state.p123AccessToken.trim();
        if (state.p123TokenExpiresAt.trim()) config.token_expires_at = state.p123TokenExpiresAt.trim();
      }
    }
    if (trimmedRoot) {
      config.root_folder_id = trimmedRoot;
    } else if (isEdit && existingConfig?.root_folder_id) {
      config.root_folder_id = '0';
    }
    config.upload_concurrency = String(
      Math.min(8, Math.max(1, Math.round(state.p123UploadConcurrency || 3))),
    );
  } else if (driver === 'cloud189') {
    return buildCloud189Config(state, mode, existingConfig?.root_folder_id);
  } else if (driver === 'cloud139') {
    return buildCloud139Config(state, mode, existingConfig?.root_folder_id);
  } else if (driver === 'wps') {
    const built = buildWPSConfig(state.wps, {
      isEdit,
      maskedCookie: isEdit && Boolean(existingConfig?.cookie),
      existingConfig,
    });
    if ('error' in built) return { error: built.error };
    return { config: built.config };
  } else if (driver === 'xunlei') {
    const payload = toXunleiConfigPayload(state.xunlei);
    for (const key of ['access_token', 'refresh_token', 'client_secret', 'captcha_token']) {
      if (payload[key] && isMaskedPlaceholder(payload[key])) delete payload[key];
    }
    if (!isEdit && !payload.refresh_token && !payload.access_token) {
      return { error: '请填写迅雷云盘 Refresh Token 或 Access Token' };
    }
    return { config: payload };
  } else if (driver === 'guangyapan') {
    const payload = toGuangYaPanConfigPayload(state.guangyapan);
    if (!isEdit && !payload.access_token && !payload.refresh_token) {
      return { error: '请先完成光鸭云盘扫码登录，或填写 Access Token / Refresh Token' };
    }
    return { config: payload };
  } else if (driver === 'pikpak') {
    const built = buildPikPakConfig(state.pikpak, mode, existingConfig ?? {});
    if ('error' in built) return { error: built.error };
    return { config: built.config };
  } else if (
    driver === 'dropbox' ||
    driver === 'mega' ||
    driver === 'pcloud' ||
    driver === 'iclouddrive'
  ) {
    const built = buildInternationalRcloneConfig(driver, state.intl, existingConfig ?? {});
    if ('error' in built) return { error: built.error };
    return { config: built.config };
  } else if (driver === 'box') {
    const built = buildBoxConfig(state.rcloneStorage.box, isEdit, existingConfig ?? {});
    if ('error' in built) return { error: built.error };
    return { config: built.config };
  } else if (driver === 'azureblob') {
    const built = buildAzureBlobConfig(state.rcloneStorage.azureBlob, isEdit, existingConfig ?? {});
    if ('error' in built) return { error: built.error };
    return { config: built.config };
  } else if (driver === 'seafile') {
    const built = buildSeafileConfig(state.rcloneStorage.seafile, isEdit, existingConfig ?? {});
    if ('error' in built) return { error: built.error };
    return { config: built.config };
  } else if (driver === 'wopan') {
    const refreshToken = isMaskedPlaceholder(state.wopanRefreshToken) ? '' : state.wopanRefreshToken.trim();
    const accessToken = isMaskedPlaceholder(state.wopanAccessToken) ? '' : state.wopanAccessToken.trim();
    if (accessToken && new TextEncoder().encode(accessToken).length < 16) {
      return { error: '沃盘 Access Token 至少需要 16 字节' };
    }
    const hasSavedCredential = isEdit && (state.wopanHasRefreshToken || state.wopanHasAccessToken);
    if (!refreshToken && !accessToken && !hasSavedCredential) {
      return { error: '请填写沃盘 Refresh Token 或至少 16 字节的 Access Token' };
    }
    const rootFolderId = state.wopanRootFolderId.trim() || '0';
    const familyId = state.wopanFamilyId.trim();
    const invalidId = (value: string) => value === '.' || value === '..' || /[/\\\p{Cc}]/u.test(value);
    if (invalidId(rootFolderId)) return { error: '沃盘根目录 ID 无效' };
    if (familyId && invalidId(familyId)) return { error: '沃盘家庭空间 ID 无效' };
    if (refreshToken) config.refresh_token = refreshToken;
    if (accessToken) config.access_token = accessToken;
    config.root_folder_id = rootFolderId;
    config.family_id = familyId;
    config.user_agent = state.wopanUserAgent.trim();
  } else if (driver === 'pan115') {
    return buildPan115Config(state, mode, existingConfig);
  } else if (driver === 'aliyundrive') {
    if (!isEdit && !state.aliRefreshToken.trim() && !state.aliAccessToken.trim()) {
      return { error: '请填写阿里云盘 OpenAPI 的 Refresh Token 或 Access Token' };
    }
    config.drive_type = state.aliDriveType;
    if (state.aliDriveId.trim()) config.drive_id = state.aliDriveId.trim();
    if (state.aliClientId.trim()) config.client_id = state.aliClientId.trim();
    if (state.aliClientSecret.trim()) config.client_secret = state.aliClientSecret.trim();
    if (state.aliRefreshToken.trim()) config.refresh_token = state.aliRefreshToken.trim();
    if (state.aliAccessToken.trim()) config.access_token = state.aliAccessToken.trim();
    if (state.aliTokenExpiresAt.trim()) config.token_expires_at = state.aliTokenExpiresAt.trim();
    if (state.aliApiUrlAddress.trim()) config.api_url_address = state.aliApiUrlAddress.trim();
    if (state.aliRootFolderId.trim()) config.root_folder_id = state.aliRootFolderId.trim();
    config.remove_way = state.aliRemoveWay;
    config.rapid_upload = state.aliRapidUpload ? 'true' : 'false';
    config.upload_concurrency = String(Math.min(6, Math.max(1, Math.round(state.aliUploadConcurrency || 2))));
  } else if (driver === 'baidupan') {
    if (!isEdit && !state.baiduRefreshToken.trim() && !state.baiduAccessToken.trim()) {
      return { error: '请填写百度网盘开放平台的 Refresh Token 或 Access Token' };
    }
    if (state.baiduClientId.trim()) config.client_id = state.baiduClientId.trim();
    if (state.baiduClientSecret.trim()) config.client_secret = state.baiduClientSecret.trim();
    if (state.baiduRefreshToken.trim()) config.refresh_token = state.baiduRefreshToken.trim();
    if (state.baiduAccessToken.trim()) config.access_token = state.baiduAccessToken.trim();
    if (state.baiduTokenExpiresAt.trim()) config.token_expires_at = state.baiduTokenExpiresAt.trim();
    if (state.baiduApiUrlAddress.trim()) config.api_url_address = state.baiduApiUrlAddress.trim();
    config.root_path = state.baiduRootPath.trim() || '/';
    config.download_api = state.baiduDownloadApi;
    if (state.baiduDownloadApi === 'crack' && state.baiduCustomCrackUa.trim()) {
      config.custom_crack_ua = state.baiduCustomCrackUa.trim();
    }
    config.upload_concurrency = String(Math.min(8, Math.max(1, Math.round(state.baiduUploadConcurrency || 3))));
  } else if (driver === 'ctfile') {
    const session = state.ctfileSession.trim();
    if (isMaskedPlaceholder(session) && !(isEdit && state.ctfileHasSession)) {
      return { error: '请填写城通网盘开放接口 Session' };
    }
    const root = state.ctfileRootFolderId.trim();
    if (root && !/^d?\d+$/.test(root)) {
      return { error: '根目录 ID 必须为数字或 d 加数字' };
    }
    if (!isMaskedPlaceholder(session)) config.session = session;
    const currentSpace = existingConfig?.cloud_type?.trim().toLowerCase() === 'private' ? 'private' : 'public';
    if (!isEdit || currentSpace !== state.ctfileCloudType) config.cloud_type = state.ctfileCloudType;
    if (!isEdit || root !== (existingConfig?.root_folder_id ?? '').trim()) config.root_folder_id = root;
  } else if (driver === 'huaweidrive') {
    const clientId = state.huaweiClientId.trim();
    const clientSecret = state.huaweiClientSecret.trim();
    const clientIdChanged = isEdit && clientId !== (existingConfig?.client_id ?? '').trim();
    if (!clientId || (!clientSecret && (clientIdChanged || !isEdit || !state.huaweiHasClientSecret))) {
      return { error: '请填写华为云空间应用的 Client ID 和 Client Secret' };
    }
    config.client_id = clientId;
    if (clientSecret) config.client_secret = clientSecret;
    if (state.huaweiTokenJson.trim()) {
      const normalized = extractTokenJsonString(state.huaweiTokenJson);
      const refreshToken: unknown = normalized ? JSON.parse(normalized).refresh_token : undefined;
      if (!normalized || typeof refreshToken !== 'string' || !refreshToken.trim()) {
        return { error: '请粘贴包含 refresh_token 的华为云空间 Token JSON' };
      }
      config.token = normalized;
    } else if (clientIdChanged || !isEdit || !state.huaweiHasToken) {
      return { error: '请先完成华为云空间授权并粘贴 Token JSON' };
    }
    config.root_folder_id = state.huaweiRootFolderId.trim();
  } else if (driver === 'onedrive') {
    const clientId = state.odClientId.trim();
    const tenantId = state.odTenantId.trim() || 'common';
    const driveId = state.odDriveId.trim();
    const driveType = state.odDriveType.trim();
    if (!isEdit || state.odRegion !== (existingConfig?.region || 'global')) config.region = state.odRegion;
    if (clientId || (isEdit && state.odTab === 'rclone_token' && existingConfig?.client_id)) {
      config.client_id = clientId;
    }
    if (state.odTab !== 'device_code' && state.odClientSecret.trim()) {
      config.client_secret = state.odClientSecret.trim();
    }
    if (!isEdit || tenantId !== (existingConfig?.tenant_id || 'common')) config.tenant_id = tenantId;
    if (isEdit ? driveId !== (existingConfig?.drive_id ?? '').trim() : driveId) config.drive_id = driveId;
    if (isEdit ? driveType !== (existingConfig?.drive_type ?? '').trim() : driveType) {
      config.drive_type = driveType;
    }

    if (state.odTokenJson.trim()) {
      const normalizedToken = extractTokenJsonString(state.odTokenJson);
      if (!normalizedToken) {
        return { error: 'OneDrive Token JSON 格式不正确，请检查粘贴内容' };
      }
      config.token = normalizedToken;
      config.auth_flow = state.odTab;
      if (state.odTab === 'auth_code') {
        config.redirect_uri = state.odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI;
      }
    } else if (!isEdit || !state.odHasToken || state.odTab !== (existingConfig?.auth_flow || 'auth_code')) {
      return { error: '请先完成 OneDrive 授权换取 Token，或手动粘贴 Token JSON' };
    }
  } else if (driver === 'gdrive') {
    const byoc = state.gdTab === 'byoc';
    const sameTab = isEdit && state.gdTab === gdriveAuthTab(existingConfig);
    const clientId = state.gdClientId.trim();
    const clientSecret = state.gdClientSecret.trim();
    const existingClientId = isMaskedPlaceholder(existingConfig?.client_id) ? '' : existingConfig?.client_id.trim();
    const clientIdChanged = clientId !== existingClientId;
    const rawToken = (byoc ? state.gdExchangedToken : state.gdRcloneToken).trim();
    if (rawToken) {
      const tokenJson = extractTokenJsonString(rawToken);
      const token = tokenJson ? JSON.parse(tokenJson) : {};
      if (!tokenJson || ![token.access_token, token.refresh_token].some((value) => typeof value === 'string' && value.trim())) {
        return { error: 'Google Drive Token JSON 格式不合法' };
      }
      if (byoc && (!clientId || (!clientSecret && !(sameTab && !clientIdChanged && state.gdHasClientSecret)))) {
        return { error: '请填写 Google Cloud Desktop App 的 Client ID 和 Client Secret' };
      }
      if (!sameTab) config.auth_mode = byoc ? 'byoc_desktop' : 'rclone_token';
      config.token = tokenJson;
      if (clientId || (sameTab && clientIdChanged)) config.client_id = clientId;
      if (clientSecret) config.client_secret = clientSecret;
      if (byoc && !sameTab) config.redirect_uri = state.gdRedirectUri.trim() || GDRIVE_REDIRECT_URI;
    } else if (!sameTab || !state.gdHasToken || clientIdChanged || clientSecret || (byoc && state.gdCallbackInput.trim())) {
      return { error: byoc ? '请先完成 Google Drive 授权并点击「换取 Token」' : '请粘贴 rclone authorize "drive" 输出的 Token JSON' };
    }
    const teamDriveId = state.gdTeamDriveId.trim();
    if (teamDriveId !== (existingConfig?.team_drive ?? '').trim()) {
      config.team_drive = teamDriveId;
    }
  } else if (driver === 'sftp') {
    const host = state.sftpHost.trim();
    const port = state.sftpPort.trim() || '22';
    const user = state.sftpUser.trim();
    if (!host) return { error: '请填写 SFTP 主机地址' };
    if (!isValidPortString(port)) return { error: 'SFTP 端口必须为 1~65535 之间的整数' };
    if (!user) return { error: '请填写 SFTP 用户名' };
    const authHasPass = Boolean(state.sftpPass) || (isEdit && state.sftpHasPass);
    const authHasKey = Boolean(state.sftpKeyPem.trim()) || (isEdit && state.sftpHasKeyPem);
    if (state.sftpAuthMode === 'password' && !authHasPass) {
      return { error: '请填写 SSH 登录密码' };
    }
    if (state.sftpAuthMode === 'key' && !authHasKey) {
      return { error: '请粘贴 PEM 格式私钥' };
    }
    if (state.sftpAuthMode === 'both' && (!authHasPass || !authHasKey)) {
      return { error: '密码 + 私钥模式请同时配置 SSH 密码与 PEM 私钥' };
    }
    config.host = host;
    config.port = port;
    config.user = user;
    config.auth_mode = state.sftpAuthMode;
    const usePass = state.sftpAuthMode === 'password' || state.sftpAuthMode === 'both';
    const useKey = state.sftpAuthMode === 'key' || state.sftpAuthMode === 'both';
    if (usePass && state.sftpPass) config.pass = state.sftpPass;
    if (useKey && state.sftpKeyPem.trim()) config.key_pem = state.sftpKeyPem.trim();
    if (useKey && state.sftpKeyFilePass) config.key_file_pass = state.sftpKeyFilePass;
    if (isEdit || state.sftpHostKeys.trim()) {
      config.host_keys = state.sftpHostKeys.trim();
    }
  } else if (driver === 'smb') {
    const host = state.smbHost.trim();
    const port = state.smbPort.trim() || '445';
    if (!host) return { error: '请填写 SMB 服务器地址 / IP' };
    if (!isValidPortString(port)) return { error: 'SMB 端口必须为 1~65535 之间的整数' };
    config.host = host;
    config.port = port;
    if (isEdit || state.smbUser.trim()) config.user = state.smbUser.trim();
    if (state.smbPass) config.pass = state.smbPass;
    config.domain = state.smbDomain.trim() || 'WORKGROUP';
    if (isEdit || state.smbSpn.trim()) config.spn = state.smbSpn.trim();
    config.hide_special_share = state.smbHideSpecialShare ? 'true' : 'false';
    config.case_insensitive = state.smbCaseInsensitive ? 'true' : 'false';
  } else if (driver === 's3') {
    return buildS3Config(state, isEdit);
  }

  return { config };
}

/* =====================================================================
   Shared Driver Auth Panel (All 9 Drivers — Wizard Step 1 & Reauth Modal)
   ===================================================================== */

interface OneDriveDriveMeta {
  drive_name?: string;
  owner_name?: string;
  used_bytes?: number;
  total_bytes?: number;
}

export interface DriverAuthPanelProps {
  driver: DriverKey;
  mode: 'create' | 'edit';
  active: boolean;
  state: DriverAuthState;
  existingConfig?: Record<string, string>;
  proxyUrl: string;
  rateLimitQps: number;
  onChange: (patch: Partial<DriverAuthState>) => void;
  onSuggestedName?: (name: string) => void;
  onVerifiedSummary?: (summary: string) => void;
}

export function DriverAuthPanel({
  driver,
  mode,
  active,
  state,
  existingConfig,
  proxyUrl,
  rateLimitQps,
  onChange,
  onSuggestedName,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const { isMobile } = useViewport();
  const isEdit = mode === 'edit';

  // Transient verification & OAuth session states
  const [quarkVerifying, setQuarkVerifying] = useState(false);
  const [quarkVerifyResult, setQuarkVerifyResult] = useState<QuarkVerifyResult | null>(null);

  const [ucVerifying, setUcVerifying] = useState(false);
  const [ucVerifyResult, setUcVerifyResult] = useState<{
    key: string;
    result: QuarkVerifyResult;
  } | null>(null);
  const ucVerifyRequest = {
    provider: 'uc' as const,
    cookie: state.ucCookie.trim(),
    root_folder_id: state.ucRootFolderId.trim(),
    proxy_url: proxyUrl.trim(),
    rate_limit_qps: rateLimitQps,
    base_url: existingConfig?.base_url,
    user_agent: existingConfig?.user_agent,
    insecure_skip_verify: /^(1|true|yes|on)$/i.test(existingConfig?.insecure_skip_verify?.trim() ?? ''),
  };
  const ucVerifyKey = JSON.stringify(ucVerifyRequest);
  const ucVerifyKeyRef = useRef(ucVerifyKey);
  ucVerifyKeyRef.current = ucVerifyKey;
  const currentUcVerifyResult = ucVerifyResult?.key === ucVerifyKey ? ucVerifyResult.result : null;

  const [p123Verifying, setP123Verifying] = useState(false);
  const [p123VerifyResult, setP123VerifyResult] = useState<Pan123VerifyResult | null>(null);

  // OneDrive OAuth & Device Code transient state
  const [odAuthStarting, setOdAuthStarting] = useState(false);
  const [odAuthSession, setOdAuthSession] = useState<OneDriveAuthStartResult | null>(null);
  const [odCallbackInput, setOdCallbackInput] = useState('');
  const [odExchanging, setOdExchanging] = useState(false);
  const [odTokenExpiry, setOdTokenExpiry] = useState('');
  const [odDriveMeta, setOdDriveMeta] = useState<OneDriveDriveMeta | null>(null);
  const [odSession, setOdSession] = useState<OneDriveDeviceStartResult | null>(null);
  const [odStarting, setOdStarting] = useState(false);
  const [odPollStatus, setOdPollStatus] = useState<OneDriveDevicePollResult['status'] | null>(null);
  const [odPollMessage, setOdPollMessage] = useState('');
  const [odPollIntervalSec, setOdPollIntervalSec] = useState(5);
  const [odRemainingSec, setOdRemainingSec] = useState(0);
  const [odAuthorized, setOdAuthorized] = useState(false);
  const odRequestGenerationRef = useRef(0);

  // GDrive OAuth transient state
  const [gdAuthStarting, setGdAuthStarting] = useState(false);
  const [gdSession, setGdSession] = useState<GDriveAuthStartResult | null>(null);
  const [gdExchanging, setGdExchanging] = useState(false);
  const [gdTokenExpiry, setGdTokenExpiry] = useState('');
  const gdRequestGenerationRef = useRef(0);

  // Huawei Drive OAuth transient state
  const [hwAuthStarting, setHwAuthStarting] = useState(false);
  const [hwSession, setHwSession] = useState<ProviderOAuthStartResult | null>(null);
  const [hwExchanging, setHwExchanging] = useState(false);
  const [hwCallbackInput, setHwCallbackInput] = useState('');
  const [hwTokenExpiry, setHwTokenExpiry] = useState('');
  const [hwAuthorized, setHwAuthorized] = useState(false);
  const [hwTab, setHwTab] = useState<'oauth' | 'token'>('oauth');

  // SFTP hostkey transient state
  const [sftpHostKeyLoading, setSftpHostKeyLoading] = useState(false);
  const [sftpHostKeyInfo, setSftpHostKeyInfo] = useState<SFTPHostKeyResult | null>(null);

  // S3 verify transient state
  const [s3Verifying, setS3Verifying] = useState(false);
  const [s3VerifyResult, setS3VerifyResult] = useState<S3VerifyResult | null>(null);

  // PikPak verify transient state
  const [pikpakVerifying, setPikpakVerifying] = useState(false);

  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onSuggestedNameRef = useRef(onSuggestedName);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  const oneDriveSelectionRef = useRef({ driveId: state.odDriveId, driveType: state.odDriveType });
  const requestGenerationRef = useRef(0);
  const huaweiRequestGenerationRef = useRef(0);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onSuggestedNameRef.current = onSuggestedName;
  onVerifiedSummaryRef.current = onVerifiedSummary;
  oneDriveSelectionRef.current = { driveId: state.odDriveId.trim(), driveType: state.odDriveType.trim() };

  const applyOneDriveAuthorization = useCallback((result: OneDriveAuthExchangeResult) => {
    const { driveId, driveType } = oneDriveSelectionRef.current;
    const patch: Partial<DriverAuthState> = { odTokenJson: result.token_json };
    const matches = Boolean(result.drive_id) && (!driveId || driveId === result.drive_id);
    if (matches) {
      if (!driveId) patch.odDriveId = result.drive_id;
      if (!driveType && result.drive_type) patch.odDriveType = result.drive_type;
    }
    onChangeRef.current(patch);
    setOdAuthorized(true);
    setOdTokenExpiry(result.expiry || '');
    setOdDriveMeta(matches ? {
      drive_name: result.drive_name,
      owner_name: result.owner_name,
      used_bytes: result.used_bytes,
      total_bytes: result.total_bytes,
    } : null);
    onVerifiedSummaryRef.current?.((matches && (result.owner_name || result.drive_name)) || 'OneDrive 已授权');
  }, []);

  useEffect(() => {
    requestGenerationRef.current += 1;
    setQuarkVerifying(false);
    setUcVerifying(false);
    setP123Verifying(false);
    setSftpHostKeyLoading(false);
    setS3Verifying(false);
    setPikpakVerifying(false);
    return () => {
      requestGenerationRef.current += 1;
      odRequestGenerationRef.current += 1;
      gdRequestGenerationRef.current += 1;
      huaweiRequestGenerationRef.current += 1;
    };
  }, [active, driver]);

  useEffect(() => {
    if (driver === 'uc' && !currentUcVerifyResult?.valid) onVerifiedSummaryRef.current?.('');
  }, [driver, currentUcVerifyResult]);

  const resetOneDriveTransient = useCallback(() => {
    odRequestGenerationRef.current += 1;
    setOdStarting(false);
    setOdAuthStarting(false);
    setOdExchanging(false);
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
  }, []);

  const resetGDriveTransient = useCallback(() => {
    gdRequestGenerationRef.current += 1;
    setGdAuthStarting(false);
    setGdExchanging(false);
    setGdSession(null);
    setGdTokenExpiry('');
  }, []);

  const resetHuaweiTransient = useCallback(() => {
    huaweiRequestGenerationRef.current += 1;
    setHwAuthStarting(false);
    setHwExchanging(false);
    setHwSession(null);
    setHwCallbackInput('');
    setHwTokenExpiry('');
    setHwAuthorized(false);
  }, []);

  // Reset transient states when deactivated or switching drivers
  useEffect(() => {
    if (!active) {
      resetOneDriveTransient();
      resetGDriveTransient();
      resetHuaweiTransient();
      setQuarkVerifyResult(null);
      setUcVerifyResult(null);
      setP123VerifyResult(null);
      setSftpHostKeyInfo(null);
      setS3VerifyResult(null);
    }
  }, [active, resetOneDriveTransient, resetGDriveTransient, resetHuaweiTransient]);

  useEffect(() => {
    resetOneDriveTransient();
    resetGDriveTransient();
    resetHuaweiTransient();
    setHwTab('oauth');
    setQuarkVerifyResult(null);
    setUcVerifyResult(null);
    setP123VerifyResult(null);
    setSftpHostKeyInfo(null);
    setS3VerifyResult(null);
  }, [driver, resetOneDriveTransient, resetGDriveTransient, resetHuaweiTransient]);

  const quarkQr = useQuarkQRSession({
    active: active && driver === 'quark' && state.quarkTab === 'qr',
    getProxyUrl: () => proxyUrl,
    onConfirmed: (cookie, nickname) => {
      if (cookie.trim()) {
        onChangeRef.current({ quarkCookie: cookie.trim() });
        setQuarkVerifyResult(null);
      }
      const trimmedNick = nickname?.trim() || '';
      if (trimmedNick) {
        onSuggestedNameRef.current?.(`夸克网盘 - ${trimmedNick}`);
        onVerifiedSummaryRef.current?.(trimmedNick);
        notify.success(`夸克扫码登录成功：${trimmedNick}，Cookie 已自动填入`);
      } else {
        onVerifiedSummaryRef.current?.('夸克扫码已确认');
        notify.success('夸克扫码登录成功，Cookie 已自动填入');
      }
    },
  });

  // OneDrive & Google Drive OAuth web callback postMessage listener
  useEffect(() => {
    if (!active || (driver !== 'onedrive' && driver !== 'gdrive')) return;
    const onMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data as Record<string, unknown> | null;
      if (!data || typeof data !== 'object') return;

      if (driver === 'onedrive') {
        if (data.type === 'opensync:onedrive-token' && typeof data.token_json === 'string') {
          applyOneDriveAuthorization({
            token_json: data.token_json,
            expiry: typeof data.expiry === 'string' ? data.expiry : undefined,
            drive_id: typeof data.drive_id === 'string' ? data.drive_id : undefined,
            drive_type: typeof data.drive_type === 'string' ? data.drive_type : undefined,
            drive_name: typeof data.drive_name === 'string' ? data.drive_name : undefined,
            owner_name: typeof data.owner_name === 'string' ? data.owner_name : undefined,
            used_bytes: typeof data.used_bytes === 'number' ? data.used_bytes : undefined,
            total_bytes: typeof data.total_bytes === 'number' ? data.total_bytes : undefined,
          });
          notify.success('OneDrive 授权回调成功，Token 已自动填入');
        } else if (data.type === 'opensync:onedrive-error' && typeof data.error === 'string') {
          notify.error(`OneDrive 授权失败：${data.error}`);
        }
      } else if (driver === 'gdrive' && state.gdTab === 'byoc') {
        if (data.type === 'opensync:gdrive-token' && typeof data.token_json === 'string') {
          onChangeRef.current({ gdExchangedToken: data.token_json });
          onVerifiedSummaryRef.current?.('Google Drive 已授权');
          notify.success('Google Drive 授权回调成功，Token 已自动填入');
        } else if (data.type === 'opensync:gdrive-error' && typeof data.error === 'string') {
          notify.error(`Google Drive 授权失败：${data.error}`);
        }
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [active, driver, state.gdTab, applyOneDriveAuthorization]);

  // OneDrive Device Code polling & countdown
  const isOdPolling = Boolean(
    active &&
      driver === 'onedrive' &&
      state.odTab === 'device_code' &&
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

  useEffect(() => {
    if (!isOdPolling || !odSession) return;
    const sessionId = odSession.session_id;
    const intervalMs = Math.max(2000, odPollIntervalSec * 1000);
    let disposed = false;
    let inFlight = false;

    const pollOnce = async () => {
      if (disposed || inFlight) return;
      inFlight = true;
      try {
        const res = await api.pollOneDriveDevice(sessionId);
        if (disposed) return;
        if (res.status === 'authorized' && res.token_json) {
          setOdPollStatus('authorized');
          setOdPollMessage(res.message || 'OneDrive 授权完成，Token 已自动填入');
          applyOneDriveAuthorization({ ...res, token_json: res.token_json });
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
          if (res.message) setOdPollMessage(res.message);
        }
      } catch (err) {
        if (!disposed) {
          setOdPollMessage(
            err instanceof Error ? `轮询暂遇异常：${err.message}` : '轮询暂遇异常，稍后重试…',
          );
        }
      } finally {
        inFlight = false;
      }
    };

    const intervalId = window.setInterval(() => {
      void pollOnce();
    }, intervalMs);

    return () => {
      disposed = true;
      window.clearInterval(intervalId);
    };
  }, [isOdPolling, odSession, odPollIntervalSec, applyOneDriveAuthorization]);

  const parsedOdCode = useMemo(() => extractOAuthCode(odCallbackInput), [odCallbackInput]);
  const parsedGdCode = useMemo(
    () => extractOAuthCode(state.gdCallbackInput),
    [state.gdCallbackInput],
  );

  const handleCopy = async (value: string, label: string) => {
    const ok = await copyText(value);
    if (ok) notify.success(`已复制${label}`);
    else notify.warning('浏览器限制剪贴板写入，请手动选中复制');
  };

  const handleVerifyQuarkOrUC = async (provider: 'quark' | 'uc') => {
    const requestGeneration = requestGenerationRef.current;
    const isUC = provider === 'uc';
    const providerName = isUC ? 'UC 网盘' : '夸克网盘';
    const loginHost = isUC ? 'drive.uc.cn' : 'pan.quark.cn';
    const rawCookie = (isUC ? state.ucCookie : state.quarkCookie).trim();
    const rawRoot = (isUC ? state.ucRootFolderId : state.quarkRootFolderId).trim();
    if (!rawCookie) {
      notify.warning(`请先粘贴${providerName} Cookie 再执行校验`);
      return;
    }
    const setVerifying = isUC ? setUcVerifying : setQuarkVerifying;
    if (isUC) setUcVerifyResult(null);
    setVerifying(true);
    const isCurrent = () =>
      requestGeneration === requestGenerationRef.current &&
      (!isUC || ucVerifyKey === ucVerifyKeyRef.current);
    try {
      const res = await api.verifyQuarkCookie(isUC ? ucVerifyRequest : {
        cookie: rawCookie,
        provider,
        root_folder_id: rawRoot || undefined,
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (!isCurrent()) return;
      if (isUC) {
        const cookie = (res.valid && res.refreshed_cookie?.trim()) || ucVerifyRequest.cookie;
        setUcVerifyResult({ key: JSON.stringify({ ...ucVerifyRequest, cookie }), result: res });
      } else {
        setQuarkVerifyResult(res);
      }
      if (res.valid) {
        if (res.refreshed_cookie?.trim()) {
          onChange(
            isUC
              ? { ucCookie: res.refreshed_cookie.trim() }
              : { quarkCookie: res.refreshed_cookie.trim() },
          );
        }
        const nick = res.nickname || (isUC ? 'UC 账号' : '夸克账号');
        onVerifiedSummary?.(nick);
        if (res.nickname?.trim()) {
          onSuggestedName?.(`${providerName} - ${res.nickname.trim()}`);
        }
        notify.success(
          res.refreshed_cookie?.trim()
            ? `校验通过：${nick}（已自动应用刷新后的 Cookie）`
            : `校验通过：${nick}`,
        );
      } else {
        notify.error(`Cookie 无效或已过期，请重新登录 ${loginHost} 获取最新 Cookie`);
      }
    } catch (err) {
      if (isCurrent()) notify.error(err instanceof Error ? err.message : `校验${providerName} Cookie 失败`);
    } finally {
      if (requestGeneration === requestGenerationRef.current) setVerifying(false);
    }
  };

  const handleVerifyPan123 = async () => {
    const requestGeneration = requestGenerationRef.current;
    const rootFolderId = state.p123RootFolderId.trim();
    if (rootFolderId && !/^\d+$/.test(rootFolderId)) {
      notify.warning('123 云盘根目录 ID 必须为非负数字（默认 0）');
      return;
    }
    if (state.p123Protocol === 'open_api') {
      if (!(state.p123ClientId.trim() && state.p123ClientSecret.trim()) && !state.p123AccessToken.trim()) {
        notify.warning(
          isEdit
            ? '校验新凭证需填写完整的 Client ID + Client Secret，或填写新的 Access Token'
            : '请先填写 Client ID 与 Client Secret，或填写 Access Token 再执行校验',
        );
        return;
      }
    } else if (!(state.p123WebUser.trim() && state.p123WebPassword) && !state.p123AccessToken.trim()) {
      notify.warning(
        isEdit
          ? '校验新凭证需填写完整的账号密码，或填写新的 Web Access Token'
          : '请先填写手机号/邮箱与密码，或填写 Web Access Token 再执行校验',
      );
      return;
    }

    const payload: Pan123VerifyPayload = {
      protocol: state.p123Protocol,
      root_folder_id: rootFolderId || undefined,
      proxy_url: proxyUrl.trim() || undefined,
    };
    if (state.p123Protocol === 'open_api') {
      if (state.p123ClientId.trim()) payload.client_id = state.p123ClientId.trim();
      if (state.p123ClientSecret.trim()) payload.client_secret = state.p123ClientSecret.trim();
      if (state.p123AccessToken.trim()) payload.access_token = state.p123AccessToken.trim();
      if (state.p123TokenExpiresAt.trim()) payload.token_expires_at = state.p123TokenExpiresAt.trim();
      payload.use_direct_link = state.p123UseDirectLink;
      if (state.p123UseDirectLink) {
        if (state.p123DirectLinkKey.trim()) payload.direct_link_key = state.p123DirectLinkKey.trim();
        if (state.p123DirectLinkTtl > 0) payload.direct_link_ttl = Math.round(state.p123DirectLinkTtl);
      }
    } else {
      if (state.p123WebUser.trim()) payload.web_user = state.p123WebUser.trim();
      if (state.p123WebPassword) payload.web_password = state.p123WebPassword;
      if (state.p123AccessToken.trim()) payload.access_token = state.p123AccessToken.trim();
      if (state.p123TokenExpiresAt.trim()) payload.token_expires_at = state.p123TokenExpiresAt.trim();
    }

    setP123Verifying(true);
    try {
      const res = await api.verifyPan123(payload);
      if (requestGeneration !== requestGenerationRef.current) return;
      setP123VerifyResult(res);
      if (res.valid) {
        const patch: Partial<DriverAuthState> = {};
        if (res.access_token?.trim()) {
          patch.p123AccessToken = res.access_token.trim();
          patch.p123TokenExpiresAt = res.token_expires_at?.trim() || '';
        }
        if (Object.keys(patch).length > 0) onChange(patch);
        const label = res.nickname || (res.uid ? `UID ${res.uid}` : '123 云盘账号');
        onVerifiedSummary?.(label);
        if (res.nickname?.trim()) onSuggestedName?.(`123 云盘 - ${res.nickname.trim()}`);
        notify.success(
          res.access_token ? `校验通过：${label}（已自动保存 Access Token）` : `校验通过：${label}`,
        );
      } else {
        notify.error('123 云盘凭证校验未通过，请检查填写内容');
      }
    } catch (err) {
      if (requestGeneration === requestGenerationRef.current) {
        notify.error(err instanceof Error ? err.message : '校验 123 云盘凭证失败');
      }
    } finally {
      if (requestGeneration === requestGenerationRef.current) setP123Verifying(false);
    }
  };

  const handleStartOneDriveDevice = async () => {
    if (!state.odClientId.trim()) {
      notify.warning('请先填写已启用公共客户端流的 Azure Client ID');
      return;
    }
    resetOneDriveTransient();
    const odGeneration = ++odRequestGenerationRef.current;
    const requestGeneration = requestGenerationRef.current;
    setOdStarting(true);
    try {
      const res = await api.startOneDriveDevice({
        region: state.odRegion,
        tenant_id: state.odTenantId.trim() || 'common',
        client_id: state.odClientId.trim(),
        drive_id: state.odDriveId.trim() || undefined,
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (
        odGeneration !== odRequestGenerationRef.current ||
        requestGeneration !== requestGenerationRef.current
      ) return;
      setOdSession(res);
      setOdPollStatus('pending');
      setOdPollIntervalSec(Math.max(2, res.interval || 5));
      setOdRemainingSec(Math.max(60, res.expires_in || 900));
      setOdPollMessage(res.message || '等待浏览器中完成登录并输入上方设备码…');
      notify.info('已获取设备码，请在微软登录页输入设备码完成授权');
    } catch (err) {
      if (
        odGeneration === odRequestGenerationRef.current &&
        requestGeneration === requestGenerationRef.current
      ) {
        notify.error(err instanceof Error ? err.message : '获取 OneDrive 设备码失败');
      }
    } finally {
      if (
        odGeneration === odRequestGenerationRef.current &&
        requestGeneration === requestGenerationRef.current
      ) {
        setOdStarting(false);
      }
    }
  };

  const handleStartOneDriveAuth = async () => {
    if (!state.odClientId.trim()) {
      notify.warning('请先填写 Azure 应用 Client ID');
      return;
    }
    const odGeneration = ++odRequestGenerationRef.current;
    const requestGeneration = requestGenerationRef.current;
    setOdAuthStarting(true);
    setOdExchanging(false);
    setOdAuthorized(false);
    setOdTokenExpiry('');
    setOdDriveMeta(null);
    try {
      const res = await api.startOneDriveAuth({
        region: state.odRegion,
        tenant_id: state.odTenantId.trim() || 'common',
        client_id: state.odClientId.trim(),
        client_secret: state.odClientSecret.trim() || undefined,
        drive_id: state.odDriveId.trim() || undefined,
        redirect_uri: state.odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI,
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (
        odGeneration !== odRequestGenerationRef.current ||
        requestGeneration !== requestGenerationRef.current
      ) return;
      setOdAuthSession(res);
      onChangeRef.current({ odRedirectUri: res.redirect_uri });
      notify.success('已生成微软授权链接，正在打开登录页…');
      void openExternalUrl(res.auth_url);
    } catch (err) {
      if (
        odGeneration === odRequestGenerationRef.current &&
        requestGeneration === requestGenerationRef.current
      ) {
        notify.error(err instanceof Error ? err.message : '生成 OneDrive 授权链接失败');
      }
    } finally {
      if (
        odGeneration === odRequestGenerationRef.current &&
        requestGeneration === requestGenerationRef.current
      ) {
        setOdAuthStarting(false);
      }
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
    const odGeneration = ++odRequestGenerationRef.current;
    const requestGeneration = requestGenerationRef.current;
    setOdExchanging(true);
    try {
      const res = await api.exchangeOneDriveCode({
        session_id: odAuthSession.session_id,
        callback_input: odCallbackInput.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (
        odGeneration !== odRequestGenerationRef.current ||
        requestGeneration !== requestGenerationRef.current
      ) return;
      applyOneDriveAuthorization(res);
      notify.success('OneDrive Token 换取成功并已自动填充');
    } catch (err) {
      if (
        odGeneration === odRequestGenerationRef.current &&
        requestGeneration === requestGenerationRef.current
      ) {
        notify.error(err instanceof Error ? err.message : '换取 OneDrive Token 失败');
      }
    } finally {
      if (
        odGeneration === odRequestGenerationRef.current &&
        requestGeneration === requestGenerationRef.current
      ) {
        setOdExchanging(false);
      }
    }
  };

  const handleStartGDriveAuth = async () => {
    const requestGeneration = ++gdRequestGenerationRef.current;
    if (!state.gdClientId.trim() || !state.gdClientSecret.trim()) {
      notify.warning('请先填写 Google Cloud Desktop App 的 Client ID 和 Client Secret');
      return;
    }
    setGdAuthStarting(true);
    setGdExchanging(false);
    setGdSession(null);
    onChange({ gdExchangedToken: '', gdCallbackInput: '' });
    setGdTokenExpiry('');
    try {
      const res = await api.startGDriveAuth({
        client_id: state.gdClientId.trim(),
        client_secret: state.gdClientSecret.trim(),
        redirect_uri: GDRIVE_REDIRECT_URI,
      });
      if (requestGeneration !== gdRequestGenerationRef.current) return;
      setGdSession(res);
      onChange({ gdRedirectUri: res.redirect_uri });
      notify.success('已生成 PKCE 授权链接，正在打开 Google 授权页…');
      void openExternalUrl(res.auth_url);
    } catch (err) {
      if (requestGeneration === gdRequestGenerationRef.current) {
        notify.error(err instanceof Error ? err.message : '生成 Google 授权链接失败');
      }
    } finally {
      if (requestGeneration === gdRequestGenerationRef.current) setGdAuthStarting(false);
    }
  };

  const handleExchangeGDriveCode = async () => {
    const requestGeneration = gdRequestGenerationRef.current;
    if (!gdSession?.session_id) {
      notify.warning('请先点击「生成 PKCE 授权链接」创建授权会话');
      return;
    }
    if (!state.gdCallbackInput.trim()) {
      notify.warning('请粘贴浏览器重定向后的 127.0.0.1 回调地址或授权码');
      return;
    }
    setGdExchanging(true);
    try {
      const res = await api.exchangeGDriveCode({
        session_id: gdSession.session_id,
        callback_input: state.gdCallbackInput.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (requestGeneration !== gdRequestGenerationRef.current) return;
      onChange({ gdExchangedToken: res.token_json });
      setGdSession(null);
      setGdTokenExpiry(res.expiry || '');
      onVerifiedSummary?.('Google Drive 已授权');
      notify.success('Google Drive Token 换取成功并已自动填充');
    } catch (err) {
      if (requestGeneration === gdRequestGenerationRef.current) {
        notify.error(err instanceof Error ? err.message : '换取 Google Drive Token 失败');
      }
    } finally {
      if (requestGeneration === gdRequestGenerationRef.current) setGdExchanging(false);
    }
  };

  const handleStartHuaweiDriveAuth = async () => {
    const requestGeneration = huaweiRequestGenerationRef.current;
    if (!state.huaweiClientId.trim() || !state.huaweiClientSecret.trim()) {
      notify.warning('请先填写华为应用 Client ID 和 Client Secret');
      return;
    }
    setHwAuthStarting(true);
    setHwAuthorized(false);
    setHwTokenExpiry('');
    try {
      const res = await api.startHuaweiDriveOAuth({
        client_id: state.huaweiClientId.trim(),
        client_secret: state.huaweiClientSecret.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (requestGeneration !== huaweiRequestGenerationRef.current) return;
      setHwSession(res);
      setHwCallbackInput('');
      notify.success('已生成华为云空间授权链接，正在打开登录页…');
      void openExternalUrl(res.auth_url);
    } catch (err) {
      if (requestGeneration === huaweiRequestGenerationRef.current) {
        notify.error(err instanceof Error ? err.message : '生成华为云空间授权链接失败');
      }
    } finally {
      if (requestGeneration === huaweiRequestGenerationRef.current) setHwAuthStarting(false);
    }
  };

  const handleExchangeHuaweiDriveCode = async () => {
    const requestGeneration = huaweiRequestGenerationRef.current;
    if (!hwSession?.session_id) {
      notify.warning('请先点击「生成华为授权链接」创建授权会话');
      return;
    }
    if (!hwCallbackInput.trim()) {
      notify.warning('请粘贴浏览器重定向后的回调 URL 或授权码');
      return;
    }
    setHwExchanging(true);
    try {
      const res = await api.exchangeHuaweiDriveOAuth({
        session_id: hwSession.session_id,
        callback_input: hwCallbackInput.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (requestGeneration !== huaweiRequestGenerationRef.current) return;
      onChange({ huaweiTokenJson: res.token_json });
      setHwTokenExpiry(res.expiry || '');
      setHwAuthorized(true);
      onVerifiedSummary?.('华为云空间已授权');
      notify.success(
        res.expiry
          ? `华为云空间 Token 换取成功，已自动填入（有效期至 ${res.expiry}）`
          : '华为云空间 Token 换取成功并已自动填入',
      );
    } catch (err) {
      if (requestGeneration === huaweiRequestGenerationRef.current) {
        notify.error(err instanceof Error ? err.message : '换取华为云空间 Token 失败');
      }
    } finally {
      if (requestGeneration === huaweiRequestGenerationRef.current) setHwExchanging(false);
    }
  };

  const handleFetchSFTPHostKey = async () => {
    const requestGeneration = requestGenerationRef.current;
    const host = state.sftpHost.trim();
    const port = state.sftpPort.trim() || '22';
    if (!host) {
      notify.warning('请先填写 SFTP 主机地址');
      return;
    }
    if (!isValidPortString(port)) {
      notify.warning('SFTP 端口必须为 1~65535 之间的整数');
      return;
    }
    setSftpHostKeyLoading(true);
    try {
      const res = await api.fetchSFTPHostKey({ host, port, proxy_url: proxyUrl || undefined });
      if (requestGeneration !== requestGenerationRef.current) return;
      onChange({ sftpHostKeys: res.known_host_line || res.host_key });
      setSftpHostKeyInfo(res);
      onVerifiedSummary?.(`${host}:${port}`);
      notify.success(`已捕获主机公钥（${res.key_type} · ${res.fingerprint_sha256}）`);
    } catch (err) {
      if (requestGeneration === requestGenerationRef.current) {
        notify.error(err instanceof Error ? err.message : '获取 SFTP 主机公钥失败');
      }
    } finally {
      if (requestGeneration === requestGenerationRef.current) setSftpHostKeyLoading(false);
    }
  };

  const handleVerifyS3 = async () => {
    const requestGeneration = requestGenerationRef.current;
    const endpoint = state.s3Endpoint.trim();
    const bucket = state.s3Bucket.trim();
    const accessKeyId = state.s3AccessKeyId.trim();
    if (s3PresetFor(state.s3Provider).endpointRequired && !endpoint) {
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
    if (!state.s3SecretAccessKey) {
      notify.warning(
        isEdit
          ? '验证新存储桶连通性需填写 Secret Access Key（或保存后使用「测试连通性」）'
          : '请先填写 Secret Access Key',
      );
      return;
    }

    const payload: S3VerifyPayload = buildS3VerifyPayload(state, proxyUrl);

    setS3Verifying(true);
    try {
      const res = await api.verifyS3(payload);
      if (requestGeneration !== requestGenerationRef.current) return;
      setS3VerifyResult(res);
      if (res.valid) {
        onVerifiedSummary?.(`${state.s3Provider} / ${res.bucket}`);
        notify.success(`存储桶连通正常：${res.bucket}${res.region ? ` (${res.region})` : ''}`);
      } else {
        notify.error('S3 存储桶连通性验证失败，请检查 Endpoint、Bucket 与密钥权限');
      }
    } catch (err) {
      if (requestGeneration !== requestGenerationRef.current) return;
      notify.error(err instanceof Error ? err.message : '验证 S3 存储桶连通性失败');
    } finally {
      if (requestGeneration === requestGenerationRef.current) setS3Verifying(false);
    }
  };

  const renderQuarkVerifyCard = (res: QuarkVerifyResult | null, provider: 'quark' | 'uc') => {
    if (!res || !res.valid) return null;
    const isUC = provider === 'uc';
    const percent =
      res.total_capacity > 0 ? Math.min(100, Math.round((res.use_capacity / res.total_capacity) * 100)) : 0;
    return (
      <Card
        style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
        bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
      >
        <div style={FIELD_HEADER_STYLE}>
          <Space spacing={6}>
            <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
            <Text strong>{res.nickname || (isUC ? 'UC 账号' : '夸克账号')}</Text>
            {res.member_type && (
              <Tag size="small" color="grey" type="light">
                {res.member_type}
              </Tag>
            )}
          </Space>
          <Text type="secondary" size="small" className="cs-mono">
            {formatBytes(res.use_capacity)} / {formatBytes(res.total_capacity)} ({percent}%)
          </Text>
        </div>
        <Progress
          percent={percent}
          size="small"
          stroke={percent > 90 ? 'var(--semi-color-danger)' : 'var(--semi-color-primary)'}
          aria-label={isUC ? 'UC 网盘容量使用率' : '夸克网盘容量使用率'}
        />
        {res.refreshed_cookie && (
          <Text type="secondary" size="small">
            已自动同步服务端下发的新 Cookie（__puus）
          </Text>
        )}
      </Card>
    );
  };

  const renderPan123VerifyCard = (res: Pan123VerifyResult | null) => {
    if (!res || !res.valid) return null;
    const percent =
      res.total_bytes > 0 ? Math.min(100, Math.round((res.used_bytes / res.total_bytes) * 100)) : 0;
    return (
      <Card
        style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
        bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
      >
        <div style={FIELD_HEADER_STYLE}>
          <Space spacing={6}>
            <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
            <Text strong>{res.nickname || '123 云盘账号'}</Text>
            {res.uid > 0 && (
              <Tag size="small" color="grey" type="light" className="cs-mono">
                UID: {res.uid}
              </Tag>
            )}
          </Space>
          <Text type="secondary" size="small" className="cs-mono">
            {formatBytes(res.used_bytes)} / {formatBytes(res.total_bytes)} ({percent}%)
          </Text>
        </div>
        <Progress
          percent={percent}
          size="small"
          stroke={percent > 90 ? 'var(--semi-color-danger)' : 'var(--semi-color-primary)'}
          aria-label="123 云盘容量使用率"
        />
        <div style={FIELD_HEADER_STYLE}>
          <Text type="tertiary" size="small" className="cs-mono">
            剩余空间：{formatBytes(res.free_bytes)}
          </Text>
          {res.access_token && (
            <Text type="secondary" size="small">
              已同步 Access Token{res.token_expires_at ? `（至 ${res.token_expires_at}）` : ''}
            </Text>
          )}
        </div>
      </Card>
    );
  };

  if (driver === 'wps') {
    return (
      <WPSAuthFields
        state={state.wps}
        onChange={(patch) => onChangeRef.current({ wps: { ...stateRef.current.wps, ...patch } })}
        isEdit={isEdit}
        maskedCookie={isEdit && Boolean(existingConfig?.cookie)}
        disabled={!active}
        onVerify={async (wpsState) => {
          const requestGeneration = requestGenerationRef.current;
          const result = await api.verifyWPS({
            cookie: wpsState.cookie,
            mode: wpsState.mode,
            user_agent: wpsState.userAgent.trim() || undefined,
            proxy_url: proxyUrl.trim() || undefined,
          });
          if (requestGeneration !== requestGenerationRef.current) return result;
          onVerifiedSummaryRef.current?.(
            result.is_company_account || result.mode === 'business'
              ? 'WPS 365 企业云盘验证成功'
              : 'WPS 个人云盘验证成功',
          );
          return result;
        }}
      />
    );
  }

  if (driver === 'xunlei') {
    return (
      <XunleiAuthFields
        values={state.xunlei}
        onChange={(patch) => onChangeRef.current({ xunlei: { ...stateRef.current.xunlei, ...patch } })}
        isEdit={isEdit}
        disabled={!active}
        onVerify={async (payload) => {
          const requestGeneration = requestGenerationRef.current;
          const submittedDeviceId = stateRef.current.xunlei.deviceId;
          const verifyPayload = { ...payload };
          for (const key of ['access_token', 'refresh_token', 'client_secret', 'captcha_token']) {
            if (verifyPayload[key] && isMaskedPlaceholder(verifyPayload[key])) delete verifyPayload[key];
          }
          if (!verifyPayload.access_token && !verifyPayload.refresh_token) {
            throw new Error('请填写迅雷云盘 Refresh Token 或 Access Token');
          }
          const applyCredentials = (result: XunleiVerifyResult) => {
            if (requestGeneration !== requestGenerationRef.current) return;
            const latest = stateRef.current.xunlei;
            const patch: Partial<XunleiAuthValues> = {};
            if (result.access_token) patch.accessToken = result.access_token;
            if (result.refresh_token) patch.refreshToken = result.refresh_token;
            if (result.token_expires_at !== undefined) patch.tokenExpiresAt = result.token_expires_at;
            if (result.device_id && latest.deviceId === submittedDeviceId) patch.deviceId = result.device_id;
            if (result.user_id) patch.userId = result.user_id;
            if (result.captcha_token) patch.captchaToken = result.captcha_token;
            if (result.captcha_token_expires_at !== undefined) patch.captchaTokenExpiresAt = result.captcha_token_expires_at;
            if (Object.keys(patch).length > 0) {
              onChangeRef.current({ xunlei: { ...latest, ...patch } });
            }
          };
          const result = await api.verifyXunlei({ ...verifyPayload, proxy_url: proxyUrl.trim() || undefined }, applyCredentials);
          if (requestGeneration !== requestGenerationRef.current) return;
          applyCredentials(result);
          onVerifiedSummaryRef.current?.('迅雷云盘凭据验证成功');
        }}
      />
    );
  }

  if (driver === 'guangyapan') {
    return (
      <GuangYaPanAuthFields
        values={state.guangyapan}
        onChange={(patch) => onChangeRef.current({ guangyapan: { ...stateRef.current.guangyapan, ...patch } })}
        isEdit={isEdit}
        existingConfig={existingConfig ?? {}}
        active={active}
        disabled={!active}
        proxyUrl={proxyUrl}
        onVerify={async (payload) => {
          const requestGeneration = requestGenerationRef.current;
          const result = await api.verifyGuangYaPan({
            ...payload,
            proxy_url: proxyUrl.trim() || undefined,
          });
          if (requestGeneration !== requestGenerationRef.current) return;
          if (!result.valid) {
            throw new Error('光鸭云盘凭据校验未通过');
          }
          const latest = stateRef.current.guangyapan;
          const patch: Partial<GuangYaPanAuthValues> = {};
          if (result.access_token?.trim()) patch.accessToken = result.access_token.trim();
          if (result.refresh_token?.trim()) patch.refreshToken = result.refresh_token.trim();
          if (result.token_expires_at?.trim()) patch.tokenExpiresAt = result.token_expires_at.trim();
          if (Object.keys(patch).length > 0) {
            onChangeRef.current({
              guangyapan: {
                ...latest,
                ...patch,
              },
            });
          }
          onVerifiedSummaryRef.current?.('光鸭云盘连接验证成功');
          return result;
        }}
      />
    );
  }

  if (driver === 'pikpak') {
    return (
      <PikPakAuthFields
        value={state.pikpak}
        onChange={(patch) => onChangeRef.current({ pikpak: { ...stateRef.current.pikpak, ...patch } })}
        mode={isEdit ? 'edit' : 'create'}
        existingConfig={existingConfig ?? {}}
        disabled={!active}
        verifying={pikpakVerifying}
        onVerify={async () => {
          const requestGeneration = requestGenerationRef.current;
          const submitted = stateRef.current.pikpak;
          const built = buildPikPakConfig(submitted, isEdit ? 'edit' : 'create', existingConfig ?? {});
          if ('error' in built) {
            notify.error(built.error);
            return;
          }
          setPikpakVerifying(true);
          try {
            const result = await api.verifyPikPak({
              ...built.config,
              proxy_url: proxyUrl.trim() || undefined,
            });
            if (requestGeneration !== requestGenerationRef.current) return;
            const latest = stateRef.current.pikpak;
            const patch: Partial<PikPakAuthState> = {};
            if (result.access_token) patch.accessToken = result.access_token;
            if (result.refresh_token) patch.refreshToken = result.refresh_token;
            if (result.token_expires_at !== undefined) patch.tokenExpiresAt = result.token_expires_at;
            if (result.device_id && latest.deviceId === submitted.deviceId) {
              patch.deviceId = result.device_id;
            }
            if (result.root_folder_id && latest.rootFolderId === submitted.rootFolderId) {
              patch.rootFolderId = result.root_folder_id;
            }
            if (
              (result.platform === 'android' || result.platform === 'pc') &&
              latest.platform === submitted.platform
            ) {
              patch.platform = result.platform;
            }
            if (Object.keys(patch).length > 0) {
              onChangeRef.current({
                pikpak: {
                  ...latest,
                  ...patch,
                },
              });
            }
            onVerifiedSummaryRef.current?.('PikPak 连接验证成功');
            notify.success('PikPak 连接验证成功');
          } catch (err) {
            if (requestGeneration === requestGenerationRef.current) {
              notify.error(err instanceof Error ? err.message : 'PikPak 连接验证失败');
            }
          } finally {
            if (requestGeneration === requestGenerationRef.current) {
              setPikpakVerifying(false);
            }
          }
        }}
      />
    );
  }

  if (
    driver === 'dropbox' ||
    driver === 'mega' ||
    driver === 'pcloud' ||
    driver === 'iclouddrive'
  ) {
    return (
      <InternationalRcloneAuthFields
        driver={driver}
        state={state.intl}
        onChange={(patch) => onChange({ intl: { ...state.intl, ...patch } })}
        isEdit={isEdit}
        proxyUrl={proxyUrl}
        insecureSkipVerify={/^(1|true|yes|on)$/i.test(existingConfig?.insecure_skip_verify?.trim() ?? '')}
      />
    );
  }

  if (driver === 'box' || driver === 'azureblob' || driver === 'seafile') {
    return (
      <RcloneStorageAuthFields
        driver={driver}
        state={state.rcloneStorage}
        onChange={(patch) => onChange({ rcloneStorage: { ...state.rcloneStorage, ...patch } })}
        isEdit={isEdit}
        existingConfig={existingConfig ?? {}}
        proxyUrl={proxyUrl}
        disabled={!active}
      />
    );
  }

  if (driver === 'webdav') {
    const nutstore = state.wdVendor === 'nutstore';
    return (
      <div style={SECTION_STYLE}>
        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>WebDAV 服务地址 (URL){nutstore ? '' : ' *'}</label>
            <Input
              value={state.wdUrl}
              onChange={(val) => onChange({ wdUrl: val })}
              placeholder={nutstore ? NUTSTORE_DAV_URL : 'https://dav.example.com/remote.php/dav/files/user'}
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>服务端类型 (Vendor)</label>
            <Select
              style={{ width: '100%' }}
              value={state.wdVendor}
              onChange={(val) => onChange({ wdVendor: String(val ?? 'standard') })}
              optionList={[
                { value: 'standard', label: '标准 WebDAV (Standard)' },
                { value: 'nutstore', label: '坚果云' },
                { value: 'nextcloud', label: 'Nextcloud (支持 Mtime 与校验和)' },
                { value: 'owncloud', label: 'OwnCloud' },
                { value: 'openlist', label: 'OpenList / AList' },
              ]}
            />
          </div>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>{nutstore ? '坚果云账号 *' : '用户名'}</label>
            <Input
              value={state.wdUser}
              onChange={(val) => onChange({ wdUser: val })}
              placeholder={nutstore ? '坚果云账号邮箱' : 'WebDAV 登录账号'}
            />
          </div>
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>
                {nutstore ? '第三方应用密码' : '密码 / 应用专用密码'}{isEdit ? '（留空不变）' : nutstore ? ' *' : ''}
              </label>
              {isEdit && state.wdHasPass && (
                <Tag size="small" color="grey" type="light">
                  已配置密码
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              value={state.wdPass}
              onChange={(val) => onChange({ wdPass: val })}
              placeholder={isEdit ? '留空保留原已加密密码' : '将加密保存'}
            />
          </div>
        </div>

        {nutstore ? (
          <span style={HINT_STYLE}>在坚果云网页版的账户信息 → 安全选项 → 第三方应用管理中生成应用密码。</span>
        ) : (
          <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
            <Switch
              checked={state.wdInsecure}
              onChange={(checked) => onChange({ wdInsecure: checked })}
              size="small"
            />
            <Text size="small">允许自签名 HTTPS 证书（仅建议局域网内 OpenList / Nextcloud 开启）</Text>
          </div>
        )}
      </div>
    );
  }

  if (driver === 'quark') {
    return (
      <div style={SECTION_STYLE}>
        <Tabs
          activeKey={state.quarkTab}
          onChange={(k) => {
            const nextTab = k as 'qr' | 'cookie';
            if (nextTab !== 'qr') {
              quarkQr.cancelIfWaiting();
            }
            onChange({ quarkTab: nextTab });
          }}
          type="line"
        >
          <TabPane tab={isEdit ? '扫码续期（推荐）' : '扫码登录（推荐）'} itemKey="qr">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
              >
                <div style={FIELD_HEADER_STYLE}>
                  <Space spacing={6}>
                    <IconQrCode style={{ color: 'var(--semi-color-primary)' }} />
                    <Text strong>夸克 App 扫码登录</Text>
                    {!isEdit && (
                      <Tag size="small" color="grey" type="light">
                        默认限频 2.0 QPS
                      </Tag>
                    )}
                  </Space>
                  <Space spacing={6}>
                    {quarkQr.status === 'confirmed' && (
                      <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                        已获取 Cookie
                      </Tag>
                    )}
                    {quarkQr.status !== 'expired' && (
                      <Button
                        size="small"
                        type={
                          quarkQr.status === 'idle' || quarkQr.status === 'error'
                            ? 'primary'
                            : 'tertiary'
                        }
                        theme={
                          quarkQr.status === 'idle' || quarkQr.status === 'error'
                            ? 'solid'
                            : 'light'
                        }
                        icon={
                          quarkQr.session || quarkQr.status === 'error' ? (
                            <IconRefresh />
                          ) : (
                            <IconQrCode />
                          )
                        }
                        loading={quarkQr.starting}
                        onClick={() => void quarkQr.start()}
                      >
                        {quarkQr.status === 'idle'
                          ? '获取登录二维码'
                          : quarkQr.status === 'confirmed'
                            ? '重新扫码'
                            : '刷新二维码'}
                      </Button>
                    )}
                  </Space>
                </div>

                {quarkQr.starting ? (
                  <QrCodeSkeleton />
                ) : quarkQr.status === 'confirmed' ? (
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                    <div style={FIELD_HEADER_STYLE}>
                      <Space spacing={6}>
                        <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                        <Text strong>
                          {quarkQr.nickname ? `已登录账号：${quarkQr.nickname}` : '扫码登录成功'}
                        </Text>
                      </Space>
                      <Button
                        size="small"
                        type="primary"
                        theme="light"
                        icon={<IconCheckCircleStroked />}
                        loading={quarkVerifying}
                        disabled={!state.quarkCookie.trim()}
                        onClick={() => void handleVerifyQuarkOrUC('quark')}
                      >
                        校验并查看容量
                      </Button>
                    </div>
                    <Text size="small" type="secondary">
                      {isEdit
                        ? '新 Cookie 已自动填入，点击下方「保存更新」即可立即生效并恢复同步。'
                        : '夸克登录态 Cookie 已自动填入，可继续下一步设置同步目录，或切至「手动 Cookie」查看详情。'}
                    </Text>
                  </div>
                ) : quarkQr.session ? (
                  <div
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: 16,
                      padding: 12,
                      borderRadius: 6,
                      border: '1px dashed var(--semi-color-border)',
                      backgroundColor: 'var(--semi-color-bg-1)',
                      flexWrap: 'wrap',
                    }}
                  >
                    <div
                      style={{
                        position: 'relative',
                        display: 'inline-flex',
                        padding: 8,
                        borderRadius: 6,
                        backgroundColor: '#ffffff',
                        border: '1px solid var(--semi-color-border)',
                        flexShrink: 0,
                      }}
                    >
                      <img
                        src={quarkQr.session.qr_code_image}
                        alt="夸克 App 扫码登录二维码"
                        style={{
                          display: 'block',
                          width: 144,
                          height: 144,
                          objectFit: 'contain',
                          opacity: quarkQr.status === 'expired' ? 0.25 : 1,
                        }}
                      />
                      {quarkQr.status === 'expired' && (
                        <div
                          style={{
                            position: 'absolute',
                            inset: 0,
                            display: 'flex',
                            alignItems: 'center',
                            justifyContent: 'center',
                          }}
                        >
                          <Button
                            size="small"
                            type="primary"
                            theme="solid"
                            icon={<IconRefresh />}
                            onClick={() => void quarkQr.start()}
                          >
                            刷新二维码
                          </Button>
                        </div>
                      )}
                    </div>
                    <div
                      style={{
                        flex: '1 1 180px',
                        minWidth: 0,
                        display: 'flex',
                        flexDirection: 'column',
                        gap: 8,
                      }}
                    >
                      <Space spacing={6} wrap>
                        {quarkQr.status === 'waiting' && (
                          <>
                            <Spin size="small" />
                            <Tag size="small" color="blue" type="light">
                              等待扫码确认
                            </Tag>
                            <Tag
                              size="small"
                              color="grey"
                              type="light"
                              className="cs-mono"
                            >
                              剩余 {formatCountdown(quarkQr.remainingSec)}
                            </Tag>
                          </>
                        )}
                        {quarkQr.status === 'expired' && (
                          <Tag size="small" color="red" type="light">
                            二维码已过期
                          </Tag>
                        )}
                      </Space>
                      <Text size="small" strong={quarkQr.status === 'waiting'}>
                        {quarkQr.message || '请使用夸克 App 扫描二维码并在手机上确认'}
                      </Text>
                      <Text size="small" type="tertiary">
                        打开手机「夸克 App」→ 点击右上角扫一扫 → 扫描左侧二维码并在手机端点击「确认登录」。
                      </Text>
                    </div>
                  </div>
                ) : quarkQr.status === 'error' ? (
                  <Banner
                    fullMode={false}
                    type="danger"
                    bordered
                    closeIcon={null}
                    description={`获取二维码失败：${quarkQr.message || '请检查网络连接或代理配置后重试'}`}
                  />
                ) : (
                  <EmptyState
                    variant="idle"
                    layout="horizontal"
                    compact
                    title="尚未生成登录二维码"
                    description={
                      isEdit
                        ? '点击右上角「获取登录二维码」扫码续期；如仅修改名称或根目录，留空保存将保留原 Cookie'
                        : '点击右上角「获取登录二维码」，使用手机夸克 App 扫码确认即可自动填入 Cookie'
                    }
                  />
                )}
              </Card>
              {renderQuarkVerifyCard(quarkVerifyResult, 'quark')}
            </div>
          </TabPane>

          <TabPane tab="手动 Cookie" itemKey="cookie">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>
                    {isEdit ? '更新夸克 Cookie（留空保持不变）' : '浏览器 Cookie *'}
                  </label>
                  <Button
                    size="small"
                    type="primary"
                    theme="light"
                    icon={<IconCheckCircleStroked />}
                    loading={quarkVerifying}
                    disabled={!state.quarkCookie.trim()}
                    onClick={() => void handleVerifyQuarkOrUC('quark')}
                  >
                    {isEdit ? '校验新 Cookie' : '校验 Cookie'}
                  </Button>
                </div>
                <TextArea
                  rows={4}
                  className="cs-mono"
                  value={state.quarkCookie}
                  onChange={(val) => {
                    onChange({ quarkCookie: val });
                    if (quarkVerifyResult) setQuarkVerifyResult(null);
                  }}
                  placeholder={
                    isEdit
                      ? '仅在 Cookie 失效续期时粘贴新值；留空将保留原 Cookie 不变'
                      : '粘贴完整 Cookie 字符串，需包含 __pus / __puus 等登录态字段...'
                  }
                />
                <span style={HINT_STYLE}>
                  获取方式：登录 <Text code size="small">pan.quark.cn</Text> → 按 F12 打开开发者工具 → 切至 Network
                  面板 → 任选一条发往 <Text code size="small">drive-pc.quark.cn</Text> 的请求并复制完整 Cookie。
                </span>
              </div>
              {renderQuarkVerifyCard(quarkVerifyResult, 'quark')}
            </div>
          </TabPane>
        </Tabs>

        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>根目录 FID（可选，默认 0 为网盘根目录）</label>
          <Input
            className="cs-mono"
            value={state.quarkRootFolderId}
            onChange={(val) => onChange({ quarkRootFolderId: val })}
            placeholder="0（留空表示整个网盘根目录，也可填特定文件夹 FID 隔离同步范围）"
          />
        </div>

        <Banner
          fullMode={false}
          type="warning"
          bordered
          closeIcon={null}
          description="夸克为非官方协议，存在风控限流或登录态过期风险，请勿作为唯一备份介质。"
        />
      </div>
    );
  }

  if (driver === 'uc') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>
              {isEdit ? '更新 UC 网盘 Cookie（留空保持不变）' : '浏览器 Cookie *'}
              {!isEdit && (
                <Tag size="small" color="grey" type="light">
                  默认限频 2.0 QPS
                </Tag>
              )}
            </label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={ucVerifying}
              disabled={!state.ucCookie.trim()}
              onClick={() => void handleVerifyQuarkOrUC('uc')}
            >
              {isEdit ? '校验新 Cookie' : '校验 Cookie'}
            </Button>
          </div>
          <TextArea
            rows={4}
            className="cs-mono"
            value={state.ucCookie}
            onChange={(val) => onChange({ ucCookie: val })}
            placeholder={
              isEdit
                ? '仅在 Cookie 失效续期时粘贴新值；留空将保留原 Cookie 不变'
                : '粘贴完整 UC 网盘 Cookie 字符串，需包含 __pus / __puus 等登录态字段...'
            }
          />
          <span style={HINT_STYLE}>
            获取方式：登录 <Text code size="small">drive.uc.cn</Text> → 按 F12 打开开发者工具 → 切至 Network
            面板 → 任选一条发往 <Text code size="small">pc-api.uc.cn</Text> 的请求并复制完整 Cookie。
          </span>
        </div>

        {renderQuarkVerifyCard(currentUcVerifyResult, 'uc')}

        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>根目录 FID（可选，默认 0 为网盘根目录）</label>
          <Input
            className="cs-mono"
            value={state.ucRootFolderId}
            onChange={(val) => onChange({ ucRootFolderId: val })}
            placeholder="0（留空表示整个网盘根目录）"
          />
        </div>

        <Banner
          fullMode={false}
          type="warning"
          bordered
          closeIcon={null}
          description="UC 网盘为非官方 Cookie 协议，存在风控限流或过期风险，请勿作为唯一备份介质。"
        />
      </div>
    );
  }

  if (driver === 'pan123') {
    const clearVerify = () => {
      requestGenerationRef.current += 1;
      setP123Verifying(false);
      if (p123VerifyResult) setP123VerifyResult(null);
    };
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>
              接入协议
              {!isEdit && (
                <Tag size="small" color="grey" type="light">
                  默认限频 3.0 QPS
                </Tag>
              )}
            </label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={p123Verifying}
              onClick={() => void handleVerifyPan123()}
            >
              校验凭证并查看配额
            </Button>
          </div>
          <RadioGroup
            type="button"
            value={state.p123Protocol}
            onChange={(e) => {
              const protocol = e.target.value as 'open_api' | 'web';
              if (protocol === state.p123Protocol) return;
              onChange({ p123Protocol: protocol, p123AccessToken: '', p123TokenExpiresAt: '' });
              clearVerify();
            }}
          >
            <Radio value="open_api">开放平台 OpenAPI（推荐）</Radio>
            <Radio value="web">个人盘 Web 协议</Radio>
          </RadioGroup>
        </div>

        {state.p123Protocol === 'open_api' ? (
          <div style={SECTION_STYLE}>
            <div className="cs-grid-2">
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>Client ID</label>
                <Input
                  value={state.p123ClientId}
                  onChange={(val) => {
                    onChange({ p123ClientId: val });
                    clearVerify();
                  }}
                  placeholder={isEdit ? '留空保持不变' : '123 云盘开放平台 Client ID'}
                />
              </div>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>Client Secret{isEdit ? '（留空不变）' : ''}</label>
                  {isEdit && state.p123HasClientSecret && (
                    <Tag size="small" color="grey" type="light">
                      已配置
                    </Tag>
                  )}
                </div>
                <Input
                  mode="password"
                  value={state.p123ClientSecret}
                  onChange={(val) => {
                    onChange({ p123ClientSecret: val });
                    clearVerify();
                  }}
                  placeholder={isEdit ? '留空保持原有 Secret' : '将加密保存并自动刷新 Token'}
                />
              </div>
            </div>

            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>Access Token（可选，填写 Client ID/Secret 时可留空）</label>
                {state.p123TokenExpiresAt && (
                  <Tag size="small" color="grey" type="light" className="cs-mono">
                    有效期至 {state.p123TokenExpiresAt}
                  </Tag>
                )}
              </div>
              <Input
                mode="password"
                className="cs-mono"
                value={state.p123AccessToken}
                onChange={(val) => {
                  onChange({ p123AccessToken: val, p123TokenExpiresAt: '' });
                  clearVerify();
                }}
                placeholder={
                  isEdit
                    ? '留空保持原有 Token 不变'
                    : '留空则自动通过 Client ID/Secret 换取，或粘贴已有静态 Token'
                }
              />
              <span style={HINT_STYLE}>
                推荐使用 Client ID + Client Secret 自动签发并续期官方 OpenAPI Token，稳定免维护。
              </span>
            </div>
          </div>
        ) : (
          <div style={SECTION_STYLE}>
            <div className="cs-grid-2">
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>手机号或邮箱 (web_user)</label>
                <Input
                  value={state.p123WebUser}
                  onChange={(val) => {
                    onChange({ p123WebUser: val });
                    clearVerify();
                  }}
                  placeholder={isEdit ? '留空保持不变' : '123 云盘账号手机号或邮箱'}
                />
              </div>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>登录密码{isEdit ? '（留空不变）' : ''}</label>
                  {isEdit && state.p123HasWebPassword && (
                    <Tag size="small" color="grey" type="light">
                      已配置
                    </Tag>
                  )}
                </div>
                <Input
                  mode="password"
                  value={state.p123WebPassword}
                  onChange={(val) => {
                    onChange({ p123WebPassword: val });
                    clearVerify();
                  }}
                  placeholder={isEdit ? '留空保持原有密码' : '将加密保存'}
                />
              </div>
            </div>

            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>Web Access Token（可选，可替代账号密码）</label>
                {state.p123TokenExpiresAt && (
                  <Tag size="small" color="grey" type="light" className="cs-mono">
                    有效期至 {state.p123TokenExpiresAt}
                  </Tag>
                )}
              </div>
              <Input
                mode="password"
                className="cs-mono"
                value={state.p123AccessToken}
                onChange={(val) => {
                  onChange({ p123AccessToken: val, p123TokenExpiresAt: '' });
                  clearVerify();
                }}
                placeholder={
                  isEdit ? '留空保持原有 Token 不变' : '可选：粘贴网页端登录后的 Authorization Token'
                }
              />
              <Text size="small" type="warning">
                若账号触发短信/微信安全验证，请先在官方网页登录并填写 Web Access Token。
              </Text>
            </div>
          </div>
        )}

        {renderPan123VerifyCard(p123VerifyResult)}

        <Card
          style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
          bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 ID（可选，默认 0）</label>
              <Input
                className="cs-mono"
                value={state.p123RootFolderId}
                onChange={(val) => onChange({ p123RootFolderId: val })}
                placeholder="0（纯数字目录 ID，留空为根目录）"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数（1~8）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={1}
                max={8}
                step={1}
                value={state.p123UploadConcurrency}
                onChange={(val) =>
                  onChange({ p123UploadConcurrency: Math.min(8, Math.max(1, Number(val) || 3)) })
                }
              />
            </div>
          </div>

          {state.p123Protocol === 'open_api' && (
            <>
              <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
                <Switch
                  checked={state.p123UseDirectLink}
                  onChange={(checked) => onChange({ p123UseDirectLink: checked })}
                  size="small"
                />
                <Text size="small">启用直链空间下载（适合已开通直链流量的开放平台账号）</Text>
              </div>
              {state.p123UseDirectLink && (
                <div className="cs-grid-2">
                  <div style={FIELD_STYLE}>
                    <div style={FIELD_HEADER_STYLE}>
                      <label style={LABEL_STYLE}>
                        直链鉴权密钥{isEdit ? '（留空不变）' : ''}
                      </label>
                      {isEdit && state.p123HasDirectLinkKey && (
                        <Tag size="small" color="grey" type="light">
                          已配置
                        </Tag>
                      )}
                    </div>
                    <Input
                      mode="password"
                      value={state.p123DirectLinkKey}
                      onChange={(val) => onChange({ p123DirectLinkKey: val })}
                      placeholder={isEdit ? '留空保持原有密钥' : '可选，未开启鉴权可留空'}
                    />
                  </div>
                  <div style={FIELD_STYLE}>
                    <label style={LABEL_STYLE}>直链有效期（分钟）</label>
                    <InputNumber
                      style={{ width: '100%' }}
                      min={1}
                      max={1440}
                      step={5}
                      value={state.p123DirectLinkTtl}
                      onChange={(val) =>
                        onChange({ p123DirectLinkTtl: Math.max(1, Number(val) || 30) })
                      }
                    />
                  </div>
                </div>
              )}
            </>
          )}
        </Card>
      </div>
    );
  }

  if (driver === 'cloud189' || driver === 'cloud139' || driver === 'pan115' || driver === 'aliyundrive' || driver === 'baidupan') {
    return (
      <CloudDriversAuthFields
        driver={driver}
        state={state}
        onChange={onChange}
        proxyUrl={proxyUrl}
        isEdit={isEdit}
        active={active}
      />
    );
  }

  if (driver === 'wopan') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <label htmlFor="wopan-refresh-token" style={LABEL_STYLE}>Refresh Token</label>
          <Input
            id="wopan-refresh-token"
            mode="password"
            value={state.wopanRefreshToken}
            onChange={(wopanRefreshToken) => onChange({ wopanRefreshToken })}
            placeholder={state.wopanHasRefreshToken ? '已保存，留空保留' : '粘贴沃盘网页的 Refresh Token'}
          />
          <Text size="small" type="tertiary">
            登录 pan.wo.cn 后，在浏览器开发者工具的网络响应中查找 refresh_token。
          </Text>
        </div>
        <div style={FIELD_STYLE}>
          <label htmlFor="wopan-access-token" style={LABEL_STYLE}>Access Token（可选）</label>
          <Input
            id="wopan-access-token"
            mode="password"
            value={state.wopanAccessToken}
            onChange={(wopanAccessToken) => onChange({ wopanAccessToken })}
            placeholder={state.wopanHasAccessToken ? '已保存，留空保留' : '仅使用此令牌时需要在到期后更新'}
          />
        </div>
        <Collapse>
          <Collapse.Panel header="高级配置" itemKey="wopan-advanced">
            <div className="cs-grid-2">
              <div style={FIELD_STYLE}>
                <label htmlFor="wopan-root-id" style={LABEL_STYLE}>根目录 ID</label>
                <Input
                  id="wopan-root-id"
                  value={state.wopanRootFolderId}
                  placeholder="默认 0"
                  onChange={(wopanRootFolderId) => onChange({ wopanRootFolderId })}
                />
              </div>
              <div style={FIELD_STYLE}>
                <label htmlFor="wopan-family-id" style={LABEL_STYLE}>家庭空间 ID</label>
                <Input
                  id="wopan-family-id"
                  value={state.wopanFamilyId}
                  placeholder="留空使用个人空间"
                  onChange={(wopanFamilyId) => onChange({ wopanFamilyId })}
                />
              </div>
            </div>
            <div style={FIELD_STYLE}>
              <label htmlFor="wopan-user-agent" style={LABEL_STYLE}>User-Agent</label>
              <Input
                id="wopan-user-agent"
                value={state.wopanUserAgent}
                placeholder="默认使用浏览器 User-Agent"
                onChange={(wopanUserAgent) => onChange({ wopanUserAgent })}
              />
            </div>
          </Collapse.Panel>
        </Collapse>
      </div>
    );
  }

  if (driver === 'ctfile') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <label htmlFor="ctfile-session" style={LABEL_STYLE}>开放接口 Session</label>
          <Input
            id="ctfile-session"
            mode="password"
            autoComplete="off"
            value={state.ctfileSession}
            onChange={(ctfileSession) => onChange({ ctfileSession })}
            placeholder={state.ctfileHasSession ? '留空保留已保存的 Session' : '粘贴开放接口 Session'}
          />
          <Text size="small" type="tertiary">在城通网盘后台「开放接口登录密钥管理」中生成。</Text>
        </div>
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>存储空间</label>
          <RadioGroup
            type="button"
            value={state.ctfileCloudType}
            onChange={(e) => onChange({ ctfileCloudType: e.target.value as 'public' | 'private' })}
          >
            <Radio value="public">公共空间</Radio>
            <Radio value="private">私有空间</Radio>
          </RadioGroup>
        </div>
        <div style={FIELD_STYLE}>
          <label htmlFor="ctfile-root" style={LABEL_STYLE}>根目录 ID（可选）</label>
          <Input
            id="ctfile-root"
            value={state.ctfileRootFolderId}
            onChange={(ctfileRootFolderId) => onChange({ ctfileRootFolderId })}
            placeholder="如 d123456，留空使用空间根目录"
          />
        </div>
      </div>
    );
  }

  if (driver === 'huaweidrive') {
    return (
      <div style={SECTION_STYLE}>
        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE} htmlFor="huawei-client-id">Client ID *</label>
            <Input
              id="huawei-client-id"
              value={state.huaweiClientId}
              placeholder="华为应用 OAuth Client ID"
              onChange={(value) => {
                onChange({ huaweiClientId: value, huaweiTokenJson: '' });
                resetHuaweiTransient();
              }}
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE} htmlFor="huawei-client-secret">
              Client Secret{isEdit ? '（重新授权时填写）' : ' *'}
            </label>
            <Input
              id="huawei-client-secret"
              mode="password"
              value={state.huaweiClientSecret}
              placeholder={
                isEdit && state.huaweiHasClientSecret
                  ? '已配置；重新授权时填写原 Secret'
                  : '华为应用的 OAuth Client Secret'
              }
              onChange={(value) => {
                onChange({ huaweiClientSecret: value, huaweiTokenJson: '' });
                resetHuaweiTransient();
              }}
            />
          </div>
        </div>
        <Tabs
          type="card"
          activeKey={hwTab}
          onChange={(key) => setHwTab(key as 'oauth' | 'token')}
        >
          <TabPane tab="华为网页授权（推荐）" itemKey="oauth">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Banner
                type="info"
                closeIcon={null}
                description="在 AppGallery Connect 创建 Web 应用并启用云盘服务，把回调地址配置为 http://127.0.0.1:53682/，然后使用同一应用的 Client ID / Client Secret 完成授权。"
              />

              <Space wrap spacing={8}>
                <Button
                  size="small"
                  type={hwSession?.auth_url ? 'tertiary' : 'primary'}
                  theme={hwSession?.auth_url ? 'light' : 'solid'}
                  icon={hwSession?.auth_url ? <IconRefresh /> : <IconLink />}
                  loading={hwAuthStarting}
                  onClick={() => void handleStartHuaweiDriveAuth()}
                >
                  {hwSession?.auth_url ? '重新生成授权链接' : '生成华为授权链接'}
                </Button>
                {hwSession?.auth_url && (
                  <>
                    <Button
                      size="small"
                      type="primary"
                      theme="solid"
                      icon={<IconExternalOpen />}
                      onClick={() => void openExternalUrl(hwSession.auth_url)}
                    >
                      打开华为授权页
                    </Button>
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={async () => {
                        const ok = await copyText(hwSession.auth_url);
                        if (ok) {
                          notify.success('华为授权链接已复制');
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

              {hwSession && (
                <>
                  <span style={HINT_STYLE}>
                    回调地址：<Text code size="small">{hwSession.redirect_uri}</Text>
                    （授权后浏览器提示无法连接属正常现象，复制地址栏完整 URL 粘贴到下方）
                  </span>
                  <div style={FIELD_STYLE}>
                    <label style={LABEL_STYLE}>粘贴回调 URL（或授权码）并换取 Token</label>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                      <Input
                        style={{ flex: 1 }}
                        value={hwCallbackInput}
                        onChange={setHwCallbackInput}
                        placeholder="http://127.0.0.1:53682/?code=...&state=..."
                      />
                      <Button
                        type="primary"
                        theme="solid"
                        loading={hwExchanging}
                        disabled={!hwCallbackInput.trim()}
                        onClick={() => void handleExchangeHuaweiDriveCode()}
                      >
                        换取 Token
                      </Button>
                    </div>
                  </div>
                </>
              )}

              {hwAuthorized && (
                <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
                  Token 已换取并自动填入{hwTokenExpiry ? ` · 有效期至 ${hwTokenExpiry}` : ''}
                </Tag>
              )}
            </div>
          </TabPane>

          <TabPane tab="手动导入 Token" itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Banner
                type="warning"
                closeIcon={null}
                description="备用方式：仍可使用 rclone 授权后导出的 Token JSON。需包含 refresh_token，并与上方 Client ID / Client Secret 来自同一个华为应用。"
              />
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE} htmlFor="huawei-token">Token JSON{isEdit ? '（留空沿用）' : ' *'}</label>
                <TextArea
                  id="huawei-token"
                  rows={4}
                  className="cs-mono"
                  value={state.huaweiTokenJson}
                  placeholder={
                    isEdit && state.huaweiHasToken
                      ? '已配置，留空沿用；如需替换请粘贴完整新 JSON'
                      : '粘贴包含 refresh_token 的 JSON'
                  }
                  onChange={(value) => onChange({ huaweiTokenJson: value })}
                />
              </div>
            </div>
          </TabPane>
        </Tabs>
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE} htmlFor="huawei-root-folder">根目录 ID（可选）</label>
          <Input
            id="huawei-root-folder"
            value={state.huaweiRootFolderId}
            placeholder="留空使用华为云盘根目录"
            onChange={(value) => onChange({ huaweiRootFolderId: value })}
          />
        </div>
      </div>
    );
  }

  if (driver === 'onedrive') {
    const odStepCurrent = odAuthorized ? 2 : odAuthSession ? 2 : state.odClientId.trim() ? 1 : 0;
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>OneDrive 服务区域</label>
          <RadioGroup
            type="button"
            value={state.odRegion}
            onChange={(e) => {
              onChange({ odRegion: e.target.value as 'global' | 'cn' });
              resetOneDriveTransient();
            }}
          >
            <Radio value="global">国际版 (Global / Microsoft 365)</Radio>
            <Radio value="cn">中国版 (21Vianet 世纪互联)</Radio>
          </RadioGroup>
        </div>

        <Tabs
          activeKey={state.odTab}
          onChange={(k) => {
            const nextTab = k as 'auth_code' | 'device_code' | 'rclone_token';
            if (nextTab === state.odTab) return;
            onChange({ odTab: nextTab, odTokenJson: '' });
            resetOneDriveTransient();
          }}
          type="card"
        >
          <TabPane tab="OAuth 授权码（推荐）" itemKey="auth_code">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Steps type="basic" size="small" direction={isMobile ? 'vertical' : 'horizontal'} current={odStepCurrent}>
                <Steps.Step title="填入 Azure 凭证" description="Client ID 与密钥" />
                <Steps.Step title="打开微软授权页" description="登录并同意访问" />
                <Steps.Step title="换取 Token" description="自动填充 Token" />
              </Steps>

              <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>Azure Client ID *</label>
                  <Input
                    value={state.odClientId}
                    onChange={(val) => {
                      onChange({ odClientId: val });
                      if (odAuthSession || odAuthStarting || odExchanging || odAuthorized) resetOneDriveTransient();
                    }}
                    placeholder="应用程序(客户端) ID，如 xxxxxxxx-xxxx-..."
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <div style={FIELD_HEADER_STYLE}>
                    <label style={LABEL_STYLE}>
                      客户端密钥 (Client Secret){isEdit ? '（留空不变）' : ''}
                    </label>
                    {isEdit && state.odHasClientSecret && (
                      <Tag size="small" color="grey" type="light">
                        已配置
                      </Tag>
                    )}
                  </div>
                  <Input
                    mode="password"
                    value={state.odClientSecret}
                    onChange={(val) => {
                      onChange({ odClientSecret: val });
                      if (odAuthSession || odAuthStarting || odExchanging || odAuthorized) resetOneDriveTransient();
                    }}
                    placeholder={
                      isEdit
                        ? '留空保留原有密钥；如需在线重新授权请填写'
                        : '填写「证书和密码」中的「值 (Value)」'
                    }
                  />
                </div>
              </div>
              <span style={HINT_STYLE}>
                Azure Web 应用须填写客户端密码的 <strong>值 (Value)</strong>（不是 Secret ID）；移动/桌面公共客户端可留空。
              </span>

              <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>Tenant ID（可选）</label>
                  <Input
                    value={state.odTenantId}
                    onChange={(val) => {
                      onChange({ odTenantId: val });
                      if (odAuthSession || odAuthStarting || odExchanging || odAuthorized) resetOneDriveTransient();
                    }}
                    placeholder="默认 common（单租户商业版填目录租户 ID）"
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <div style={FIELD_HEADER_STYLE}>
                    <label style={LABEL_STYLE}>回调地址 (Redirect URI)</label>
                    <Text
                      link
                      size="small"
                      onClick={() =>
                        void handleCopy(state.odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI, '回调地址')
                      }
                    >
                      复制
                    </Text>
                  </div>
                  <Input
                    className="cs-mono"
                    value={state.odRedirectUri}
                    onChange={(val) => {
                      onChange({ odRedirectUri: val });
                      if (odAuthSession || odAuthStarting || odExchanging || odAuthorized) resetOneDriveTransient();
                    }}
                    placeholder={ONEDRIVE_REDIRECT_URI}
                  />
                </div>
              </div>

              <Space wrap spacing={8}>
                <Button
                  size="small"
                  type={odAuthSession?.auth_url ? 'tertiary' : 'primary'}
                  theme={odAuthSession?.auth_url ? 'light' : 'solid'}
                  icon={<IconLink />}
                  loading={odAuthStarting}
                  disabled={odAuthStarting || !state.odClientId.trim()}
                  onClick={() => void handleStartOneDriveAuth()}
                >
                  {odAuthSession?.auth_url ? '重新生成链接' : '生成微软授权链接'}
                </Button>
                {odAuthSession?.auth_url && (
                  <>
                    <Button
                      size="small"
                      type="primary"
                      theme="solid"
                      icon={<IconExternalOpen />}
                      onClick={() => void openExternalUrl(odAuthSession.auth_url)}
                    >
                      打开微软授权页
                    </Button>
                    <Button
                      size="small"
                      type="tertiary"
                      theme="light"
                      icon={<IconCopy />}
                      onClick={() => void handleCopy(odAuthSession.auth_url, 'OneDrive 授权链接')}
                    >
                      复制链接
                    </Button>
                  </>
                )}
              </Space>

              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>粘贴回调 URL（或授权码）并换取 Token</label>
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
                    disabled={odExchanging || !odAuthSession?.session_id || !odCallbackInput.trim()}
                    onClick={() => void handleExchangeOneDriveCode()}
                  >
                    换取 Token
                  </Button>
                </div>
                <Space wrap spacing={6}>
                  {parsedOdCode && !odAuthorized && (
                    <Tag size="small" color="blue" type="light">
                      已识别授权码：{parsedOdCode.slice(0, 14)}…（点击右侧换取 Token）
                    </Tag>
                  )}
                  {odAuthorized && (
                    <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                      Token 已换取并自动填入{odTokenExpiry ? ` · 有效期至 ${odTokenExpiry}` : ''}
                    </Tag>
                  )}
                </Space>
              </div>
            </div>
          </TabPane>

          <TabPane tab="在线设备码（无需密钥）" itemKey="device_code">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Banner
                fullMode={false}
                type="warning"
                bordered
                closeIcon={null}
                description="设备码属于公共客户端流（不使用客户端密钥）：须先在 Azure 门户「身份验证 → 高级设置」开启「允许公共客户端流（Allow public client flows）」。"
              />

              <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>Azure Client ID *</label>
                  <Input
                    value={state.odClientId}
                    onChange={(val) => {
                      onChange({ odClientId: val });
                      if (odSession || odStarting || odAuthorized) resetOneDriveTransient();
                    }}
                    placeholder="填写已开启公共客户端流的 Azure Client ID"
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>Tenant ID（可选）</label>
                  <Input
                    value={state.odTenantId}
                    onChange={(val) => {
                      onChange({ odTenantId: val });
                      if (odSession || odStarting || odAuthorized) resetOneDriveTransient();
                    }}
                    placeholder="默认 common"
                  />
                </div>
              </div>

              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
              >
                <div style={FIELD_HEADER_STYLE}>
                  <Space spacing={6}>
                    <IconKey />
                    <Text strong>在线设备码授权（Device Code）</Text>
                  </Space>
                  <Space spacing={6}>
                    {odAuthorized && (
                      <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                        已授权
                      </Tag>
                    )}
                    <Button
                      size="small"
                      type="primary"
                      theme="solid"
                      icon={<IconKey />}
                      loading={odStarting}
                      disabled={odStarting}
                      onClick={() => void handleStartOneDriveDevice()}
                    >
                      {odSession ? '重新获取设备码' : '获取设备码'}
                    </Button>
                  </Space>
                </div>

                {odStarting ? (
                  <ListSkeleton rows={2} compact />
                ) : !odSession ? (
                  <EmptyState
                    variant="idle"
                    layout="horizontal"
                    compact
                    title="尚未获取设备码"
                    description="点击右上角「获取设备码」向微软申请一次性授权码，无需配置重定向 URI 与客户端密钥"
                  />
                ) : (
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                    <div
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        gap: 12,
                        padding: '10px 14px',
                        borderRadius: 6,
                        border: '1px dashed var(--semi-color-primary)',
                        backgroundColor: 'var(--semi-color-primary-light-default)',
                        flexWrap: 'wrap',
                      }}
                    >
                      <div>
                        <Text size="small" type="secondary" style={{ display: 'block' }}>
                          设备验证码（User Code）
                        </Text>
                        <span
                          className="cs-mono"
                          style={{
                            fontSize: 'var(--fn-font-xl)',
                            fontWeight: 700,
                            letterSpacing: 3,
                            color: 'var(--semi-color-primary)',
                            userSelect: 'all',
                          }}
                        >
                          {odSession.user_code}
                        </span>
                      </div>
                      <Space spacing={6}>
                        <Button
                          size="small"
                          type="primary"
                          theme="light"
                          icon={<IconCopy />}
                          onClick={() => void handleCopy(odSession.user_code, '设备码')}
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
                      </Space>
                    </div>

                    <div style={FIELD_HEADER_STYLE}>
                      <Space spacing={6}>
                        {(odPollStatus === 'pending' || odPollStatus === 'slow_down') && (
                          <>
                            <Spin size="small" />
                            <Tag size="small" color="blue" type="light">
                              等待授权（每 {odPollIntervalSec}s 轮询）
                            </Tag>
                          </>
                        )}
                        {odPollStatus === 'authorized' && (
                          <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                            授权成功，Token JSON 已自动填入
                          </Tag>
                        )}
                        {(odPollStatus === 'expired' || odPollStatus === 'denied') && (
                          <Tag size="small" color="red" type="light">
                            {odPollStatus === 'denied' ? '授权已拒绝' : '设备码已过期'}
                          </Tag>
                        )}
                      </Space>
                      {(odPollStatus === 'pending' || odPollStatus === 'slow_down') && (
                        <Tag size="small" color="grey" type="light" className="cs-mono">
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

          <TabPane tab="导入 rclone Token" itemKey="rclone_token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Space wrap spacing={8}>
                <Text size="small">在任意电脑终端执行：</Text>
                <Text
                  code
                  size="small"
                  copyable={{
                    content: 'rclone authorize "onedrive"',
                    onCopy: () => notify.success('已复制 rclone 命令'),
                  }}
                >
                  rclone authorize &quot;onedrive&quot;
                </Text>
              </Space>
              <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>自定义 Client ID（可选）</label>
                  <Input
                    value={state.odClientId}
                    onChange={(val) => onChange({ odClientId: val })}
                    placeholder="仅在使用自有 Azure App 时填写"
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>自定义 Client Secret（可选）</label>
                  <Input
                    mode="password"
                    value={state.odClientSecret}
                    onChange={(val) => onChange({ odClientSecret: val })}
                    placeholder="仅在使用自有 Azure 客户端密钥时填写"
                  />
                </div>
              </div>
              <span style={HINT_STYLE}>
                将终端输出的完整 Token JSON（支持直接粘贴带 ---&gt; 标记的整段输出）填入下方输入框。
              </span>
            </div>
          </TabPane>
        </Tabs>

        {(state.odDriveId || odDriveMeta) && (
          <Card
            style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
            bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 4 }}
          >
            <div style={FIELD_HEADER_STYLE}>
              <Space spacing={6}>
                <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                <Text strong>
                  {odDriveMeta?.owner_name
                    ? `已识别账号：${odDriveMeta.owner_name}`
                    : odDriveMeta?.drive_name || '已识别 OneDrive 驱动器'}
                </Text>
                {state.odDriveType && (
                  <Tag size="small" color="grey" type="light">
                    {state.odDriveType}
                  </Tag>
                )}
              </Space>
              {typeof odDriveMeta?.total_bytes === 'number' && odDriveMeta.total_bytes > 0 && (
                <Text type="secondary" size="small" className="cs-mono">
                  {formatBytes(odDriveMeta.used_bytes ?? 0)} / {formatBytes(odDriveMeta.total_bytes)}
                </Text>
              )}
            </div>
            {state.odDriveId && (
              <Text type="tertiary" size="small" className="cs-mono">
                Drive ID: {state.odDriveId}
              </Text>
            )}
          </Card>
        )}

        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>
              Token JSON{isEdit ? '（留空保持原有 Token 不变）' : ' *（授权后自动填充，也可手动粘贴）'}
            </label>
            {(odAuthorized || (isEdit && state.odHasToken)) && (
              <Tag size="small" color="grey" type="light">
                {odAuthorized ? '已自动填充新 Token' : '已配置 Token'}
              </Tag>
            )}
          </div>
          <TextArea
            rows={2}
            className="cs-mono"
            value={state.odTokenJson}
            onChange={(val) => onChange({ odTokenJson: val })}
            placeholder={
              isEdit
                ? '留空保留原 Token；完成上方重新授权或手动粘贴新 Token JSON 将自动覆盖'
                : '{"access_token":"...","refresh_token":"...","expiry":"..."}'
            }
          />
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>Drive ID（可选，自动探测）</label>
            <Input
              className="cs-mono"
              value={state.odDriveId}
              onChange={(val) => {
                if (val.trim() === state.odDriveId.trim()) {
                  onChange({ odDriveId: val });
                } else {
                  onChange({ odDriveId: val, odDriveType: '' });
                  setOdDriveMeta(null);
                }
              }}
              placeholder="留空自动探测主驱动器（SharePoint 可手填）"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>Drive Type（可选）</label>
            <Select
              style={{ width: '100%' }}
              value={state.odDriveType}
              onChange={(val) => onChange({ odDriveType: String(val ?? '') })}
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
    );
  }

  if (driver === 'gdrive') {
    const storedTab = gdriveAuthTab(existingConfig);
    const gdStepCurrent = state.gdExchangedToken
      ? 2
      : gdSession
        ? 2
        : state.gdClientId && state.gdClientSecret
          ? 1
          : 0;
    return (
      <div style={SECTION_STYLE}>
        <Tabs
          activeKey={state.gdTab}
          onChange={(k) => {
            const tab = k as 'byoc' | 'token';
            resetGDriveTransient();
            onChange({
              gdTab: tab,
              gdClientId: isEdit && tab === storedTab && !isMaskedPlaceholder(existingConfig?.client_id)
                ? existingConfig?.client_id ?? ''
                : '',
              gdClientSecret: '',
              gdCallbackInput: '',
              gdExchangedToken: '',
              gdRcloneToken: '',
            });
          }}
          type="card"
        >
          <TabPane tab="BYOC 桌面应用 OAuth（推荐）" itemKey="byoc">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Steps type="basic" size="small" direction={isMobile ? 'vertical' : 'horizontal'} current={gdStepCurrent}>
                <Steps.Step title="填入桌面端凭证" description="GCP Desktop App" />
                <Steps.Step title="生成 PKCE 授权" description="登录 Google 同意" />
                <Steps.Step title="换取 Token" description="粘贴回调 URL" />
              </Steps>

              <Banner
                fullMode={false}
                type="warning"
                bordered
                closeIcon={null}
                description="在 GCP「OAuth 同意屏幕」务必点击「发布应用（In Production）」，否则测试模式 Token 将在 7 天后失效。"
              />

              <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>Client ID{isEdit ? '' : ' *'}</label>
                  <Input
                    value={state.gdClientId}
                    onChange={(val) => {
                      onChange({ gdClientId: val, gdExchangedToken: '', gdCallbackInput: '' });
                      resetGDriveTransient();
                    }}
                    placeholder="xxxx.apps.googleusercontent.com"
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <div style={FIELD_HEADER_STYLE}>
                    <label style={LABEL_STYLE}>
                      Client Secret{isEdit ? '（留空不变）' : ' *'}
                    </label>
                    {isEdit && storedTab === 'byoc' && state.gdHasClientSecret && (
                      <Tag size="small" color="grey" type="light">
                        已配置
                      </Tag>
                    )}
                  </div>
                  <Input
                    mode="password"
                    value={state.gdClientSecret}
                    onChange={(val) => {
                      onChange({ gdClientSecret: val, gdExchangedToken: '', gdCallbackInput: '' });
                      resetGDriveTransient();
                    }}
                    placeholder={isEdit ? '留空保留原 Secret；重新授权请填写' : 'GOCSPX-...'}
                  />
                </div>
              </div>

              <Space wrap spacing={8}>
                <Button
                  size="small"
                  type={gdSession?.auth_url ? 'tertiary' : 'primary'}
                  theme={gdSession?.auth_url ? 'light' : 'solid'}
                  icon={<IconLink />}
                  loading={gdAuthStarting}
                  disabled={!state.gdClientId.trim() || !state.gdClientSecret.trim()}
                  onClick={() => void handleStartGDriveAuth()}
                >
                  {gdSession?.auth_url ? '重新生成链接' : '生成 PKCE 授权链接'}
                </Button>
                {gdSession?.auth_url && (
                  <>
                    <Button
                      size="small"
                      type="primary"
                      theme="solid"
                      icon={<IconExternalOpen />}
                      onClick={() => void openExternalUrl(gdSession.auth_url)}
                    >
                      打开 Google 授权页
                    </Button>
                    <Button
                      size="small"
                      type="tertiary"
                      theme="light"
                      icon={<IconCopy />}
                      onClick={() => void handleCopy(gdSession.auth_url, 'PKCE 授权链接')}
                    >
                      复制链接
                    </Button>
                  </>
                )}
              </Space>

              <span style={HINT_STYLE}>
                回调地址：<Text code size="small">{gdSession?.redirect_uri || GDRIVE_REDIRECT_URI}</Text>
                （跳转后提示无法访问属正常现象，复制地址栏完整 URL 粘贴到下方即可）
              </span>

              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>粘贴回调 URL（或授权码）并换取 Token</label>
                <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                  <Input
                    style={{ flex: 1 }}
                    value={state.gdCallbackInput}
                    onChange={(val) => onChange({ gdCallbackInput: val })}
                    placeholder="http://127.0.0.1:53682/?code=4/0A...&state=..."
                  />
                  <Button
                    type="primary"
                    theme="solid"
                    loading={gdExchanging}
                    disabled={!gdSession?.session_id || !state.gdCallbackInput.trim()}
                    onClick={() => void handleExchangeGDriveCode()}
                  >
                    换取 Token
                  </Button>
                </div>
                <Space wrap spacing={6}>
                  {parsedGdCode && !state.gdExchangedToken && (
                    <Tag size="small" color="blue" type="light">
                      已识别授权码：{parsedGdCode.slice(0, 14)}…（点击右侧换取 Token）
                    </Tag>
                  )}
                  {state.gdExchangedToken && (
                    <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                      Token 已换取并自动填入{gdTokenExpiry ? ` · 有效期至 ${gdTokenExpiry}` : ''}
                    </Tag>
                  )}
                  {isEdit && storedTab === 'byoc' && state.gdHasToken && !state.gdExchangedToken && (
                    <Tag size="small" color="grey" type="light">
                      当前已配置 Token（留空保持不变）
                    </Tag>
                  )}
                </Space>
              </div>
            </div>
          </TabPane>

          <TabPane tab='导入 rclone Token' itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <Space wrap spacing={8}>
                <Text size="small">在任意电脑终端执行：</Text>
                <Text
                  code
                  size="small"
                  copyable={{
                    content: 'rclone authorize "drive"',
                    onCopy: () => notify.success('已复制 rclone 命令'),
                  }}
                >
                  rclone authorize &quot;drive&quot;
                </Text>
              </Space>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>
                    粘贴 rclone 输出的 Token JSON{isEdit ? '（留空保持不变）' : ' *'}
                  </label>
                  {isEdit && storedTab === 'token' && state.gdHasToken && (
                    <Tag size="small" color="grey" type="light">
                      已配置 Token
                    </Tag>
                  )}
                </div>
                <TextArea
                  rows={4}
                  className="cs-mono"
                  value={state.gdRcloneToken}
                  onChange={(val) => onChange({ gdRcloneToken: val })}
                  placeholder={
                    isEdit
                      ? '仅在重新授权时粘贴新 Token JSON；留空保持原 Token 不变'
                      : '{"access_token":"ya29...","token_type":"Bearer","refresh_token":"1//...","expiry":"..."}'
                  }
                />
              </div>
              <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE} htmlFor="gdrive-rclone-client-id">Client ID（可选）</label>
                  <Input
                    id="gdrive-rclone-client-id"
                    value={state.gdClientId}
                    onChange={(val) => onChange({ gdClientId: val })}
                    placeholder="使用自定义 rclone 客户端时填写"
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE} htmlFor="gdrive-rclone-client-secret">Client Secret（可选）</label>
                  <Input
                    id="gdrive-rclone-client-secret"
                    mode="password"
                    value={state.gdClientSecret}
                    onChange={(val) => onChange({ gdClientSecret: val })}
                  />
                </div>
              </div>
            </div>
          </TabPane>
        </Tabs>
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE} htmlFor="gdrive-team-drive-id">共享云端硬盘 ID（可选）</label>
          <Input
            id="gdrive-team-drive-id"
            value={state.gdTeamDriveId}
            onChange={(val) => onChange({ gdTeamDriveId: val })}
            placeholder="留空使用我的云端硬盘"
          />
          {isEdit && <span style={HINT_STYLE}>更换授权方式或云端硬盘时，请选择「更换账号或目录」以重建同步基线。</span>}
        </div>
      </div>
    );
  }

  if (driver === 'sftp') {
    const showPass = state.sftpAuthMode === 'password' || state.sftpAuthMode === 'both';
    const showKey = state.sftpAuthMode === 'key' || state.sftpAuthMode === 'both';
    return (
      <div style={SECTION_STYLE}>
        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>主机地址 (Host) *</label>
            <Input
              value={state.sftpHost}
              onChange={(val) => {
                onChange({ sftpHost: val });
                if (sftpHostKeyInfo) setSftpHostKeyInfo(null);
              }}
              placeholder="例如：192.168.1.50 或 sftp.example.com"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>端口 (Port)</label>
            <Input
              className="cs-mono"
              value={state.sftpPort}
              onChange={(val) => {
                onChange({ sftpPort: val });
                if (sftpHostKeyInfo) setSftpHostKeyInfo(null);
              }}
              placeholder="22"
            />
          </div>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>用户名 (User) *</label>
            <Input
              value={state.sftpUser}
              onChange={(val) => onChange({ sftpUser: val })}
              placeholder="SSH 登录账号，如 root / backup"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>认证方式</label>
            <RadioGroup
              type="button"
              value={state.sftpAuthMode}
              onChange={(e) =>
                onChange({ sftpAuthMode: e.target.value as 'password' | 'key' | 'both' })
              }
            >
              <Radio value="password">SSH 密码</Radio>
              <Radio value="key">PEM 私钥</Radio>
              <Radio value="both">密码 + 私钥</Radio>
            </RadioGroup>
          </div>
        </div>

        {showPass && (
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>
                SSH 密码{isEdit ? '（留空保持不变）' : state.sftpAuthMode === 'password' ? ' *' : ''}
              </label>
              {isEdit && state.sftpHasPass && (
                <Tag size="small" color="grey" type="light">
                  已配置密码
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              value={state.sftpPass}
              onChange={(val) => onChange({ sftpPass: val })}
              placeholder={isEdit ? '留空则保留原已加密密码' : '将加密保存'}
            />
          </div>
        )}

        {showKey && (
          <div style={SECTION_STYLE}>
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>
                  PEM 私钥 (key_pem){isEdit ? '（留空保持不变）' : state.sftpAuthMode === 'key' ? ' *' : ''}
                </label>
                {isEdit && state.sftpHasKeyPem && (
                  <Tag size="small" color="grey" type="light">
                    已配置私钥
                  </Tag>
                )}
              </div>
              <TextArea
                rows={4}
                className="cs-mono"
                value={state.sftpKeyPem}
                onChange={(val) => onChange({ sftpKeyPem: val })}
                placeholder={
                  isEdit
                    ? '仅在更换密钥时粘贴新私钥；留空保留原私钥不变'
                    : '-----BEGIN OPENSSH PRIVATE KEY-----\n...\n-----END OPENSSH PRIVATE KEY-----'
                }
              />
            </div>

            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>
                  私钥口令 (key_file_pass，可选){isEdit ? '（留空不变）' : ''}
                </label>
                {isEdit && state.sftpHasKeyFilePass && (
                  <Tag size="small" color="grey" type="light">
                    已配置口令
                  </Tag>
                )}
              </div>
              <Input
                mode="password"
                value={state.sftpKeyFilePass}
                onChange={(val) => onChange({ sftpKeyFilePass: val })}
                placeholder={isEdit ? '留空保持原有私钥口令' : '若私钥未设口令请留空'}
              />
            </div>
          </div>
        )}

        {/* TOFU Host Key Pinning */}
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>
              主机公钥固定 (host_keys · TOFU)
              {state.sftpHostKeys.trim() && (
                <Tag size="small" color="grey" type="light" prefixIcon={<IconShield size="small" />}>
                  已固定
                </Tag>
              )}
            </label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconKey />}
              loading={sftpHostKeyLoading}
              disabled={!state.sftpHost.trim()}
              onClick={() => void handleFetchSFTPHostKey()}
            >
              获取主机公钥
            </Button>
          </div>
          <TextArea
            rows={2}
            className="cs-mono"
            value={state.sftpHostKeys}
            onChange={(val) => {
              onChange({ sftpHostKeys: val });
              if (!val.trim() && sftpHostKeyInfo) setSftpHostKeyInfo(null);
            }}
            placeholder="点击右上角「获取主机公钥」自动捕获，或粘贴 ssh-ed25519 AAAA... / known_hosts 行"
          />
          {sftpHostKeyInfo ? (
            <Card
              style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
              bodyStyle={{ padding: '8px 10px', display: 'flex', flexDirection: 'column', gap: 4 }}
            >
              <Space spacing={6} wrap>
                <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                <Tag size="small" color="grey" type="light" className="cs-mono">
                  {sftpHostKeyInfo.key_type}
                </Tag>
                <Text size="small" type="secondary" className="cs-mono">
                  {sftpHostKeyInfo.addr}
                </Text>
              </Space>
              <Text
                size="small"
                code
                copyable={{
                  content: sftpHostKeyInfo.fingerprint_sha256,
                  onCopy: () => notify.success('已复制主机公钥指纹'),
                }}
                style={{ wordBreak: 'break-all' }}
              >
                SHA256 指纹：{sftpHostKeyInfo.fingerprint_sha256}
              </Text>
            </Card>
          ) : (
            <span style={HINT_STYLE}>
              推荐点击「获取主机公钥」通过 TOFU 捕获并核对服务端 SHA256 指纹，防范中间人攻击。
            </span>
          )}
        </div>
      </div>
    );
  }

  if (driver === 'smb') {
    return (
      <div style={SECTION_STYLE}>
        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>服务器地址 / IP (Host) *</label>
            <Input
              value={state.smbHost}
              onChange={(val) => onChange({ smbHost: val })}
              placeholder="例如：192.168.1.100 或 nas.local"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>端口 (Port)</label>
            <Input
              className="cs-mono"
              value={state.smbPort}
              onChange={(val) => onChange({ smbPort: val })}
              placeholder="445"
            />
          </div>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>用户名 (User)</label>
            <Input
              value={state.smbUser}
              onChange={(val) => onChange({ smbUser: val })}
              placeholder="SMB 登录账号（匿名共享可留空）"
            />
          </div>
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>密码{isEdit ? '（留空保持不变）' : ''}</label>
              {isEdit && state.smbHasPass && (
                <Tag size="small" color="grey" type="light">
                  已配置密码
                </Tag>
              )}
            </div>
            <Input
              mode="password"
              value={state.smbPass}
              onChange={(val) => onChange({ smbPass: val })}
              placeholder={isEdit ? '留空保留原已加密密码' : '将加密保存'}
            />
          </div>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>工作组 / 域 (Domain)</label>
            <Input
              value={state.smbDomain}
              onChange={(val) => onChange({ smbDomain: val })}
              placeholder="WORKGROUP"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>SPN（可选，集群 / Kerberos）</label>
            <Input
              className="cs-mono"
              value={state.smbSpn}
              onChange={(val) => onChange({ smbSpn: val })}
              placeholder="可选，如 cifs/nas.corp.local"
            />
          </div>
        </div>

        <Card
          style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
          bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
            <Switch
              checked={state.smbHideSpecialShare}
              onChange={(checked) => onChange({ smbHideSpecialShare: checked })}
              size="small"
            />
            <Text size="small">隐藏系统特殊共享（如 IPC$、print$，默认开启）</Text>
          </div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
            <Switch
              checked={state.smbCaseInsensitive}
              onChange={(checked) => onChange({ smbCaseInsensitive: checked })}
              size="small"
            />
            <Text size="small">文件名不区分大小写（Windows / Samba 默认开启）</Text>
          </div>
        </Card>

        <span style={HINT_STYLE}>
          提示：配置同步任务时，远端路径的第一级目录对应 SMB 共享名称，例如{' '}
          <Text code size="small">/ShareName/Backup</Text>。
        </span>
      </div>
    );
  }

  // S3 Object Storage
  const s3Preset = s3PresetFor(state.s3Provider);
  const endpointRequired = s3Preset.endpointRequired;
  const s3UserAgentSuffix = state.s3UserAgentSuffix.trim();
  const s3ProviderOptions = S3_PROVIDER_PRESETS.map(({ value, label }) => ({ value, label }));
  if (!S3_PROVIDER_PRESETS.some((preset) => preset.value === state.s3Provider)) {
    s3ProviderOptions.push({ value: state.s3Provider, label: `${state.s3Provider}（保留原厂商）` });
  }
  const clearS3Verify = () => {
    requestGenerationRef.current += 1;
    setS3Verifying(false);
    setS3VerifyResult(null);
    onVerifiedSummary?.('');
  };

  return (
    <div style={SECTION_STYLE}>
      <div style={FIELD_STYLE}>
        <div style={FIELD_HEADER_STYLE}>
          <label style={LABEL_STYLE}>厂商预设 (Provider)</label>
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={s3Verifying}
            onClick={() => void handleVerifyS3()}
          >
            验证存储桶连通性
          </Button>
        </div>
        <Select
          style={{ width: '100%' }}
          value={state.s3Provider}
          onChange={(val) => {
            const nextProvider = String(val ?? 'AWS');
            onChange(applyS3PresetPatch(nextProvider));
            clearS3Verify();
          }}
          optionList={s3ProviderOptions}
        />
        <Text
          size="small"
          type={state.s3Provider === 'TencentCOS' ? 'warning' : 'tertiary'}
        >
          {s3Preset.note}
        </Text>
      </div>

      <div className="cs-grid-2">
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>Endpoint URL{endpointRequired ? ' *' : '（可留空）'}</label>
          <Input
            className="cs-mono"
            value={state.s3Endpoint}
            onChange={(val) => {
              onChange({ s3Endpoint: val });
              clearS3Verify();
            }}
            placeholder={s3Preset.endpointHint}
          />
        </div>
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>Region（区域）</label>
          <Input
            className="cs-mono"
            value={state.s3Region}
            onChange={(val) => {
              onChange({ s3Region: val });
              clearS3Verify();
            }}
            placeholder={s3Preset.regionDefault}
          />
        </div>
      </div>

      <div className="cs-grid-2">
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>存储桶名称 (Bucket) *</label>
          <Input
            className="cs-mono"
            value={state.s3Bucket}
            onChange={(val) => {
              onChange({ s3Bucket: val });
              clearS3Verify();
            }}
            placeholder="例如：my-nas-backup"
          />
        </div>
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>Access Key ID *</label>
          <Input
            className="cs-mono"
            value={state.s3AccessKeyId}
            onChange={(val) => {
              onChange({ s3AccessKeyId: val });
              clearS3Verify();
            }}
            placeholder="AKIA... / 访问密钥 ID"
          />
        </div>
      </div>

      <div className="cs-grid-2">
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>
              Secret Access Key{isEdit ? '（留空不变）' : ' *'}
            </label>
            {isEdit && state.s3HasSecret && (
              <Tag size="small" color="grey" type="light">
                已配置密钥
              </Tag>
            )}
          </div>
          <Input
            mode="password"
            className="cs-mono"
            value={state.s3SecretAccessKey}
            onChange={(val) => {
              onChange({ s3SecretAccessKey: val });
              clearS3Verify();
            }}
            placeholder={isEdit ? '留空保留原有 Secret Access Key' : '将加密保存'}
          />
        </div>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>
              临时 Session Token（可选）{isEdit ? '（留空不变）' : ''}
            </label>
            {isEdit && state.s3HasSessionToken && (
              <Tag size="small" color="grey" type="light">
                已配置
              </Tag>
            )}
          </div>
          <Input
            mode="password"
            className="cs-mono"
            value={state.s3SessionToken}
            onChange={(val) => {
              onChange({ s3SessionToken: val });
              clearS3Verify();
            }}
            placeholder="仅 STS 临时凭证需要填写"
          />
        </div>
      </div>

      {s3VerifyResult && s3VerifyResult.valid && (
        <Card
          style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
          bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 4 }}
        >
          <div style={FIELD_HEADER_STYLE}>
            <Space spacing={6}>
              <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
              <Text strong>存储桶连通正常：{s3VerifyResult.bucket}</Text>
              {s3VerifyResult.region && (
                <Tag size="small" color="grey" type="light" className="cs-mono">
                  {s3VerifyResult.region}
                </Tag>
              )}
            </Space>
            <Tag size="small" color="grey" type="light">
              已验证
            </Tag>
          </div>
          {s3VerifyResult.endpoint && (
            <Text type="tertiary" size="small" className="cs-mono" style={{ wordBreak: 'break-all' }}>
              Endpoint: {s3VerifyResult.endpoint}
            </Text>
          )}
        </Card>
      )}

      <Collapse>
        <Collapse.Panel header="S3 高级传输选项（寻址 / 列表 / ETag / HTTP/2 / 分片 / 存储）" itemKey="s3-adv">
          <div style={SECTION_STYLE}>
            <div className="cs-grid-2">
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>寻址风格 (force_path_style)</label>
                <Select
                  style={{ width: '100%' }}
                  value={state.s3ForcePathStyle}
                  onChange={(val) => {
                    onChange({ s3ForcePathStyle: String(val ?? '') });
                    clearS3Verify();
                  }}
                  optionList={[
                    { value: '', label: '自动（推荐）' },
                    { value: 'true', label: 'Path-Style（路径风格，如 MinIO）' },
                    { value: 'false', label: 'Virtual-Host（虚拟主机风格）' },
                  ]}
                />
              </div>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>分片上传大小 (chunk_size)</label>
                <Input
                  className="cs-mono"
                  value={state.s3ChunkSize}
                  onChange={(val) => onChange({ s3ChunkSize: val })}
                  placeholder="默认 8M（最小 5M）"
                />
              </div>
            </div>
            <div className="cs-grid-2">
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>存储类型 (storage_class，可选)</label>
                <Input
                  className="cs-mono"
                  value={state.s3StorageClass}
                  onChange={(val) => onChange({ s3StorageClass: val })}
                  placeholder="如 STANDARD / STANDARD_IA / GLACIER"
                />
              </div>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>服务端加密 (SSE，可选)</label>
                <Input
                  className="cs-mono"
                  value={state.s3Sse}
                  onChange={(val) => onChange({ s3Sse: val })}
                  placeholder="如 AES256 / aws:kms"
                />
              </div>
            </div>
            <div className="cs-grid-2">
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>对象列表版本 (list_version)</label>
                <Select
                  style={{ width: '100%' }}
                  value={state.s3ListVersion}
                  onChange={(val) => {
                    onChange({ s3ListVersion: String(val ?? 'auto') as S3ListVersionDefault });
                    clearS3Verify();
                  }}
                  optionList={[
                    { value: 'auto', label: '自动（按厂商预设）' },
                    { value: '1', label: 'V1（ListObjects）' },
                    { value: '2', label: 'V2（ListObjectsV2）' },
                  ]}
                />
              </div>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>ETag MD5 信任策略 (etag_md5)</label>
                <Select
                  style={{ width: '100%' }}
                  value={state.s3EtagMd5}
                  onChange={(val) => {
                    onChange({ s3EtagMd5: String(val ?? 'auto') as S3EtagMd5Default });
                    clearS3Verify();
                  }}
                  optionList={[
                    { value: 'auto', label: '自动（推荐）' },
                    { value: 'true', label: '信任（ETag 为 MD5）' },
                    { value: 'false', label: '不信任（忽略 ETag）' },
                  ]}
                />
              </div>
            </div>
            <div style={FIELD_STYLE}>
              <label htmlFor="s3-user-agent-suffix" style={LABEL_STYLE}>User-Agent 后缀（可选）</label>
              <Input
                id="s3-user-agent-suffix"
                className="cs-mono"
                value={state.s3UserAgentSuffix}
                onChange={(value) => {
                  onChange({ s3UserAgentSuffix: value });
                  clearS3Verify();
                }}
                placeholder="仅限英文字母、数字、点、下划线和连字符"
              />
              <span style={HINT_STYLE}>
                请在网关白名单中登记完整标识{' '}
                <Text code size="small">opensync-s3/1.0{s3UserAgentSuffix && ` (${s3UserAgentSuffix})`}</Text>。
              </span>
            </div>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <Switch
                checked={state.s3DisableHttp2}
                onChange={(checked) => {
                  onChange({ s3DisableHttp2: checked });
                  clearS3Verify();
                }}
                size="small"
              />
              <Text size="small">禁用 HTTP/2（火山引擎 TOS 等兼容性要求）</Text>
            </div>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <Switch
                checked={state.s3Insecure}
                onChange={(checked) => {
                  onChange({ s3Insecure: checked });
                  clearS3Verify();
                }}
                size="small"
              />
              <Text size="small">允许自签名 HTTPS 证书（方便局域网自建 MinIO / Ceph）</Text>
            </div>
          </div>
        </Collapse.Panel>
      </Collapse>
    </div>
  );
}

/* =====================================================================
   4-Step Synology Cloud Sync Connection Creation Wizard
   ===================================================================== */

export interface CreateConnectionWizardProps {
  visible: boolean;
  initialDriver?: DriverKey | null;
  existingRemoteCount: number;
  existingTasks?: SyncTaskItem[];
  onCancel: () => void;
  onCreated: (result: { remote: RemoteItem; task?: SyncTaskItem }) => void;
}

export default function CreateConnectionWizard({
  visible,
  initialDriver,
  existingRemoteCount,
  existingTasks,
  onCancel,
  onCreated,
}: CreateConnectionWizardProps) {
  const queryClient = useQueryClient();
  const { isMobile } = useViewport();

  const [step, setStep] = useState(0);
  const [driver, setDriver] = useState<DriverKey>('onedrive');
  const [driverSelected, setDriverSelected] = useState(false);
  const [connectionOnly, setConnectionOnly] = useState(false);
  const [authState, setAuthState] = useState<DriverAuthState>(() => createDefaultDriverAuthState());
  const nutstore = driver === 'webdav' && authState.wdVendor === 'nutstore';

  // Step 1 connection & network state
  const [connName, setConnName] = useState('');
  const [proxyMode, setProxyMode] = useState<'global' | 'direct' | 'custom'>('global');
  const [customProxyUrl, setCustomProxyUrl] = useState('');
  const [rateLimitQps, setRateLimitQps] = useState<number>(0);
  const [verifiedSummary, setVerifiedSummary] = useState('');

  // Draft remote created at Step 1 -> Step 2 so Step 2 can browse real remote directories
  const [draftRemote, setDraftRemote] = useState<RemoteItem | null>(null);
  const draftRemoteRef = useRef<RemoteItem | null>(null);
  const existingRemoteCountRef = useRef(existingRemoteCount);
  existingRemoteCountRef.current = existingRemoteCount;
  const completedRef = useRef(false);
  const submittingRef = useRef(false);
  const [stepSubmitting, setStepSubmitting] = useState(false);

  // Step 2 task settings
  const [localPath, setLocalPath] = useState('');
  const localPathEditedRef = useRef(false);
  const [remotePath, setRemotePath] = useState('/');
  const [excludePersonalVault, setExcludePersonalVault] = useState(true);
  const [syncMode, setSyncMode] = useState<SyncModeKey>(DEFAULT_NEW_TASK_MODE);
  const [mirrorAck, setMirrorAck] = useState('');
  const [mirrorDeletePolicy, setMirrorDeletePolicy] = useState('trash_local');
  const [deletePolicy, setDeletePolicy] = useState<string>(BACKUP_POLICY.delete_policy);
  const [conflictPolicy, setConflictPolicy] = useState<string>(BACKUP_POLICY.conflict_policy);
  const mirrorMode = isMirrorMode(syncMode);
  const mirrorScope = JSON.stringify([syncMode, localPath.trim(), normalizeRemotePathInput(remotePath)]);

  // Step 2 encryption (rclone crypt)
  const [cryptEnabled, setCryptEnabled] = useState(false);
  const [cryptPassword, setCryptPassword] = useState('');
  const [cryptPassword2, setCryptPassword2] = useState('');
  const [cryptFilenameEnc, setCryptFilenameEnc] = useState('standard');
  const [cryptDirNameEnc, setCryptDirNameEnc] = useState(true);
  const [cryptAck, setCryptAck] = useState(false);
  const [decryptDocOpen, setDecryptDocOpen] = useState(false);
  const [compressionEnabled, setCompressionEnabled] = useState(false);
  const [compressionMode, setCompressionMode] = useState<'gzip' | 'zstd'>('gzip');
  const [compressionLevel, setCompressionLevel] = useState(0);
  const [normalizeNFC, setNormalizeNFC] = useState(false);

  // Step 2 bottom-left Advanced Settings sub-modal
  const [advOpen, setAdvOpen] = useState(false);
  const [maxFileSizeMB, setMaxFileSizeMB] = useState(0);
  const [excludedTypes, setExcludedTypes] = useState<string[]>(['temp', 'code']);
  const [excludedCategories, setExcludedCategories] = useState<string[]>([]);
  const [customExtensions, setCustomExtensions] = useState<string[]>([]);
  const [rawIgnoreText, setRawIgnoreText] = useState('');
  const [massDeleteThresholdPct, setMassDeleteThresholdPct] = useState(50);
  const [deleteGuardDisabled, setDeleteGuardDisabled] = useState(false);
  const defaultPollingIntervalSec = nutstore
    ? 3600
    : defaultConnectionPollingIntervalSec(driver, cryptEnabled);
  const [customPollingIntervalSec, setCustomPollingIntervalSec] = useState<number>();
  const pollingIntervalSec = customPollingIntervalSec ?? defaultPollingIntervalSec;
  const [bwUpKbps, setBwUpKbps] = useState(0);
  const [bwDownKbps, setBwDownKbps] = useState(0);

  // Step 3 option
  const [startMode, setStartMode] = useState<'immediate' | 'scheduled' | 'paused'>('immediate');

  // Folder picker sub-modal
  const [pickerMode, setPickerMode] = useState<'local' | 'remote' | null>(null);
  const pendingDraftCleanupRef = useRef<RemoteItem | null>(null);
  const cleanupInFlightRef = useRef(false);

  const discardDraft = useCallback(async (id: string) => {
    try {
      await api.deleteRemote(id);
    } catch (err) {
      if (!(err instanceof Error && 'code' in err && err.code === 'REMOTE_IN_USE')) throw err;
      notify.warning('该连接已有关联任务，已保留连接和任务');
      void queryClient.invalidateQueries({ queryKey: ['tasks'] });
    }
    void queryClient.invalidateQueries({ queryKey: ['remotes'] });
  }, [queryClient]);

  const cleanupOrphanDraft = useCallback(() => {
    const orphan = pendingDraftCleanupRef.current ?? draftRemoteRef.current;
    if (!orphan || completedRef.current || cleanupInFlightRef.current) return;
    pendingDraftCleanupRef.current = orphan;
    cleanupInFlightRef.current = true;
    void discardDraft(orphan.id)
      .then(() => {
        if (pendingDraftCleanupRef.current?.id === orphan.id) {
          pendingDraftCleanupRef.current = null;
          if (draftRemoteRef.current?.id === orphan.id) {
            draftRemoteRef.current = null;
            setDraftRemote(null);
          }
        }
      })
      .catch(() => undefined)
      .finally(() => {
        cleanupInFlightRef.current = false;
      });
  }, [discardDraft]);

  const applyDriverDefaults = useCallback(
    (nextDrv: DriverKey, resetName = true) => {
      const defProxy = getDefaultProxyForDriver(nextDrv);
      setProxyMode(defProxy === 'direct' ? 'direct' : 'global');
      setCustomProxyUrl('');
      setRateLimitQps(0);
      setVerifiedSummary('');
      if (resetName) {
        const count = existingRemoteCountRef.current;
        const suffix = count > 0 ? ` ${count + 1}` : '';
        setConnName(`${DRIVER_META[nextDrv].label}${suffix}`);
      }
    },
    [],
  );

  const { data: localRootsResp } = useQuery({
    queryKey: ['folders', ''],
    queryFn: () => api.listFolders(''),
    enabled: visible,
    staleTime: 30_000,
  });

  const defaultLocalRoot = useMemo(() => {
    if (!localRootsResp) return '';
    const entries = localRootsResp.entries ?? [];
    const available = entries.find(
      (entry) => !findLocalPathConflict(entry.path, existingTasks, draftRemote?.id),
    );
    return available?.path ?? entries[0]?.path ?? '/';
  }, [localRootsResp, existingTasks, draftRemote?.id]);

  // Initialize wizard whenever opened
  useEffect(() => {
    if (!visible) {
      cleanupOrphanDraft();
      return;
    }
    if (pendingDraftCleanupRef.current) cleanupOrphanDraft();
    completedRef.current = false;
    submittingRef.current = false;
    draftRemoteRef.current = null;
    setDraftRemote(null);
    setStepSubmitting(false);

    const startDriver = initialDriver || 'onedrive';
    setDriver(startDriver);
    setDriverSelected(Boolean(initialDriver));
    setConnectionOnly(false);
    setStep(initialDriver ? 1 : 0);
    setAuthState(createDefaultDriverAuthState());
    applyDriverDefaults(startDriver, true);

    localPathEditedRef.current = false;
    setLocalPath('');
    setRemotePath('/');
    setSyncMode(DEFAULT_NEW_TASK_MODE);
    setMirrorAck('');
    setMirrorDeletePolicy('trash_local');
    setDeletePolicy(BACKUP_POLICY.delete_policy);
    setConflictPolicy(BACKUP_POLICY.conflict_policy);

    setCryptEnabled(false);
    setCryptPassword('');
    setCryptPassword2('');
    setCryptFilenameEnc('standard');
    setCryptDirNameEnc(true);
    setCryptAck(false);

    setAdvOpen(false);
    setMaxFileSizeMB(0);
    setExcludedTypes(['temp', 'code']);
    setExcludedCategories([]);
    setCustomExtensions([]);
    setRawIgnoreText('');
    setExcludePersonalVault(true);
    setMassDeleteThresholdPct(50);
    setDeleteGuardDisabled(false);
    setCustomPollingIntervalSec(undefined);
    setBwUpKbps(0);
    setBwDownKbps(0);

    setStartMode('immediate');
    setPickerMode(null);
  }, [visible, initialDriver, applyDriverDefaults, cleanupOrphanDraft]);

  useEffect(() => {
    if (!visible || localPathEditedRef.current || !defaultLocalRoot || localPath) return;
    setLocalPath(defaultLocalRoot);
  }, [visible, defaultLocalRoot, localPath]);

  // Cleanup orphan draft remote on unmount
  useEffect(() => {
    return () => {
      cleanupOrphanDraft();
    };
  }, [cleanupOrphanDraft]);

  const effectiveProxyUrl = useMemo(() => {
    if (proxyMode === 'direct') return 'direct';
    if (proxyMode === 'custom') return customProxyUrl.trim();
    return '';
  }, [proxyMode, customProxyUrl]);

  const vaultFilter = usePersonalVaultFilter(
    visible && step >= 2 && !cryptEnabled ? draftRemote : null, remotePath,
  );
  const skipVault = vaultFilter.available && excludePersonalVault;

  const composedIgnoreRules = useMemo(() => {
    const rawLines = rawIgnoreText
      .split('\n')
      .map((line) => line.trim())
      .filter(Boolean);
    return composeIgnoreRules({
      excludedFolders: skipVault ? PERSONAL_VAULT_FOLDERS : [],
      excludedTypes,
      customIgnores: [...customExtensions, ...rawLines],
    });
  }, [excludedTypes, customExtensions, rawIgnoreText, skipVault]);

  const filterOptions = {
    ignore_rules: composedIgnoreRules,
    excluded_categories: excludedCategories,
    max_file_size_bytes: Math.max(0, Math.round(maxFileSizeMB)) * 1024 * 1024,
    normalize_nfc: normalizeNFC,
  };
  const precheck = useTaskPrecheck({
    ...filterOptions, remote_id: draftRemote?.id ?? '', local_path: localPath.trim(),
    remote_path: normalizeRemotePathInput(remotePath), mode: syncMode,
  }, visible && step === 3 && Boolean(draftRemote));
  const precheckReady = Boolean(precheck.data && !precheck.error && !precheck.isFetching &&
    !precheck.data.remote_path_issues?.some((issue) => issue.severity === 'blocked'));

  const handleSelectDriver = (nextDrv: DriverKey) => {
    setDriverSelected(true);
    if (nextDrv !== driver) {
      setDriver(nextDrv);
      applyDriverDefaults(nextDrv, true);
    }
  };

  const handleWizardCancel = () => {
    if (stepSubmitting || submittingRef.current) return;
    if (step === 0) {
      cleanupOrphanDraft();
      onCancel();
      return;
    }
    Modal.confirm({
      title: '放弃创建云端连接？',
      content: '当前步骤已填写的内容将被丢弃，已创建的临时连接也会清理。',
      okText: '放弃并退出',
      okType: 'danger',
      cancelText: '继续填写',
      onOk: () => {
        cleanupOrphanDraft();
        onCancel();
      },
    });
  };

  const handleNext = async () => {
    if (submittingRef.current) return;
    if (step === 0) {
      if (!driverSelected) {
        notify.warning('请先选择云提供商或通用协议');
        return;
      }
      setStep(1);
      return;
    }

    if (step === 1) {
      const trimmedConnName = connName.trim() || DRIVER_META[driver].label;
      if (proxyMode === 'custom' && !customProxyUrl.trim()) {
        notify.warning('已选择自定义代理，请填写代理地址（如 http://127.0.0.1:7890）');
        return;
      }
      const editingWopanDraft = driver === 'wopan' && draftRemoteRef.current?.driver === driver;
      const editingRcloneStorageDraft =
        (driver === 'box' || driver === 'azureblob' || driver === 'seafile') &&
        draftRemoteRef.current?.driver === driver;
      const built = validateAndBuildDriverConfig({
        driver,
        mode: editingWopanDraft || editingRcloneStorageDraft ? 'edit' : 'create',
        state: authState,
        existingConfig: editingRcloneStorageDraft ? draftRemoteRef.current?.config : undefined,
      });
      if ('error' in built) {
        notify.warning(built.error);
        return;
      }

      submittingRef.current = true;
      setStepSubmitting(true);
      try {
        let savedRemote: RemoteItem;
        let activeDraft = draftRemoteRef.current;
        if (activeDraft && activeDraft.driver !== driver) {
          const oldId = activeDraft.id;
          draftRemoteRef.current = null;
          setDraftRemote(null);
          try {
            await discardDraft(oldId);
          } catch (err) {
            notify.error(err instanceof Error ? err.message : '无法清理旧云端连接，请稍后重试');
            draftRemoteRef.current = activeDraft;
            setDraftRemote(activeDraft);
            return;
          }
          activeDraft = null;
        }

        if (activeDraft) {
          const updated = await api.updateRemote(activeDraft.id, {
            name: trimmedConnName,
            config: built.config,
            proxy_url: effectiveProxyUrl,
            rate_limit_qps: rateLimitQps,
            polling_interval_sec: Math.max(10, pollingIntervalSec),
          });
          draftRemoteRef.current = updated;
          setDraftRemote(updated);
          savedRemote = updated;
        } else {
          const created = await api.createRemote({
            name: trimmedConnName,
            driver,
            config: built.config,
            proxy_url: effectiveProxyUrl,
            rate_limit_qps: rateLimitQps,
            crypt_enabled: false,
            polling_interval_sec: Math.max(10, pollingIntervalSec),
          });
          draftRemoteRef.current = created;
          setDraftRemote(created);
          savedRemote = created;
        }
        if (driver === 'wopan') {
          // Browsing the draft may rotate its credentials before the user returns to this step.
          const config = draftRemoteRef.current?.config;
          setAuthState((prev) => ({
            ...prev,
            wopanRefreshToken: '',
            wopanAccessToken: '',
            wopanHasRefreshToken: Boolean(config?.refresh_token),
            wopanHasAccessToken: Boolean(config?.access_token),
          }));
        }
        if (driver === 'box' && authState.rcloneStorage.box.authMode === 'token') {
          // Box refresh tokens are single-use. Do not resend the old token after
          // the draft has been opened/browsed and rclone may have rotated it.
          setAuthState((prev) => ({
            ...prev,
            rcloneStorage: {
              ...prev.rcloneStorage,
              box: { ...prev.rcloneStorage.box, token: '', hasToken: true },
            },
          }));
        }
        if (connectionOnly) {
          completedRef.current = true;
          draftRemoteRef.current = null;
          setDraftRemote(null);
          queryClient.invalidateQueries({ queryKey: ['remotes'] });
          queryClient.invalidateQueries({ queryKey: ['system-info'] });
          notify.success('网盘连接已保存，可在连接页稍后创建同步任务');
          onCreated({ remote: savedRemote });
          return;
        }
        setConnName(trimmedConnName);
        setStep(2);
      } catch (err) {
        notify.error(err instanceof Error ? err.message : '保存云端连接凭据失败');
      } finally {
        submittingRef.current = false;
        setStepSubmitting(false);
      }
      return;
    }

    if (step === 2) {
      if (!connName.trim()) {
        notify.warning('请填写连接名称');
        return;
      }
      if (!localPath.trim()) {
        notify.warning('请选择本地 NAS 授权目录');
        return;
      }
      const pathConflict = findLocalPathConflict(localPath, existingTasks, draftRemote?.id);
      if (pathConflict) {
        notify.warning(formatLocalPathConflictMessage(pathConflict, localPath));
        return;
      }
      if (!remotePath.trim()) {
        notify.warning('请填写或选择云端远程路径');
        return;
      }
      if (driver === 'smb' && normalizeRemotePathInput(remotePath) === '/') {
        notify.warning('SMB 远端路径必须包含共享名称，例如 /ShareName/Backup');
        return;
      }
      if (mirrorMode && mirrorAck !== mirrorScope) {
        notify.warning('请确认已了解目标目录的镜像清理和覆盖规则');
        return;
      }
      if (cryptEnabled) {
        if (!cryptPassword) {
          notify.warning('启用数据加密时必须设置加密密码');
          return;
        }
        if (!cryptAck) {
          notify.warning('请勾选确认「我已妥善备份加密密码与盐值，了解遗失后数据将无法解密」');
          return;
        }
      }
      setStep(3);
    }
  };

  const handleFinish = async () => {
    if (submittingRef.current || !precheckReady) return;
    const activeDraft = draftRemoteRef.current;
    if (!activeDraft) {
      notify.error('未找到待完成的云端连接，请返回上一步重新认证');
      return;
    }

    const finalConnName = connName.trim() || DRIVER_META[driver].label;
    const normalizedRemote = normalizeRemotePathInput(remotePath);
    const effectiveDirEnc = cryptFilenameEnc === 'off' ? 'false' : cryptDirNameEnc ? 'true' : 'false';

    submittingRef.current = true;
    setStepSubmitting(true);
    try {
      const updatedRemote = await api.updateRemote(activeDraft.id, {
        name: finalConnName,
        polling_interval_sec: Math.max(10, pollingIntervalSec),
        bandwidth_up_kbps: Math.max(0, bwUpKbps),
        bandwidth_down_kbps: Math.max(0, bwDownKbps),
        crypt_enabled: cryptEnabled,
        ...(cryptEnabled
          ? {
              crypt_config: {
                filename_encryption: cryptFilenameEnc,
                directory_name_encryption: effectiveDirEnc,
                password: cryptPassword,
                ...(cryptPassword2 ? { password2: cryptPassword2 } : {}),
              },
            }
          : {}),
      });

      const createdTask = await api.createTask({
        remote_id: updatedRemote.id,
        local_path: localPath.trim(),
        remote_path: normalizedRemote,
        mode: syncMode,
        conflict_policy: syncMode === 'mirror_download' ? 'remote_wins' : syncMode === 'mirror_upload' ? 'local_wins' : conflictPolicy,
        delete_policy: syncMode === 'mirror_download' ? mirrorDeletePolicy : syncMode === 'mirror_upload' ? 'propagate' : deletePolicy,
        ignore_rules: composedIgnoreRules,
        excluded_categories: excludedCategories,
        watch_enabled: true,
        concurrency: 0,
        scan_interval_sec: 0,
        delta_interval_sec: 0,
        bandwidth_up_kbps: Math.max(0, bwUpKbps),
        bandwidth_down_kbps: Math.max(0, bwDownKbps),
        max_file_size_bytes: Math.max(0, Math.round(maxFileSizeMB)) * 1024 * 1024,
        mass_delete_threshold: Math.min(1, Math.max(0.1, massDeleteThresholdPct / 100)),
        delete_guard_disabled: deleteGuardDisabled,
        compression_enabled: compressionEnabled,
        compression_mode: compressionEnabled ? compressionMode : '',
        compression_level: compressionEnabled ? compressionLevel : 0,
        normalize_nfc: normalizeNFC,
        start_mode: startMode,
      });

      // Mark completed before any further calls so modal close never deletes the remote
      completedRef.current = true;
      draftRemoteRef.current = null;
      setDraftRemote(null);

      if (createdTask.start_warning) notify.warning(createdTask.start_warning);

      queryClient.invalidateQueries({ queryKey: ['remotes'] });
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      notify.success('云端连接与同步任务创建成功');
      onCreated({ remote: updatedRemote, task: createdTask });
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '完成创建失败，请检查配置后重试');
    } finally {
      submittingRef.current = false;
      setStepSubmitting(false);
    }
  };

  const advancedCustomizedCount = useMemo(() => {
    let n = 0;
    if (maxFileSizeMB > 0) n += 1;
    if (excludedTypes.length > 0 || excludedCategories.length > 0) n += 1;
    if (customExtensions.length > 0 || rawIgnoreText.trim()) n += 1;
    if (massDeleteThresholdPct !== 50) n += 1;
    if (pollingIntervalSec !== defaultPollingIntervalSec) n += 1;
    if (bwUpKbps > 0 || bwDownKbps > 0) n += 1;
    return n;
  }, [
    maxFileSizeMB,
    excludedTypes,
    excludedCategories,
    customExtensions,
    rawIgnoreText,
    massDeleteThresholdPct,
    pollingIntervalSec,
    defaultPollingIntervalSec,
    bwUpKbps,
    bwDownKbps,
  ]);

  const localPathConflict = useMemo(
    () => findLocalPathConflict(localPath, existingTasks, draftRemote?.id),
    [localPath, existingTasks, draftRemote?.id],
  );

  const wizardStepTitles = connectionOnly
    ? WIZARD_STEP_TITLES.slice(0, 2)
    : WIZARD_STEP_TITLES;

  return (
    <>
      <SideSheet
        visible={visible}
        title="OpenSync — 创建云端连接"
        placement="right"
        width="min(1000px, 100vw)"
        className="cs-app-drawer"
        maskClosable={!stepSubmitting}
        onCancel={stepSubmitting ? undefined : handleWizardCancel}
        bodyStyle={{ padding: 0 }}
        footer={
          <div className="cs-modal-footer">
            <Space spacing={8} wrap>
              {step === 2 && (
                <Button
                  theme="light"
                  type="tertiary"
                  icon={<IconSetting />}
                  onClick={() => setAdvOpen(true)}
                >
                  高级设置{advancedCustomizedCount > 0 ? ` (${advancedCustomizedCount})` : ''}
                </Button>
              )}
              <Button theme="borderless" type="tertiary" onClick={handleWizardCancel} disabled={stepSubmitting}>
                取消
              </Button>
              {step > 0 && (
                <Button
                  theme="light"
                  type="tertiary"
                  disabled={stepSubmitting}
                  onClick={() => setStep((s) => Math.max(0, s - 1))}
                >
                  上一步
                </Button>
              )}
              {step < 3 ? (
                <Button
                  theme="solid"
                  type="primary"
                  loading={stepSubmitting || (step === 2 && vaultFilter.loading)}
                  disabled={stepSubmitting || (step === 2 && vaultFilter.loading) || (step === 0 && !driverSelected)}
                  onClick={() => void handleNext()}
                >
                  {step === 1 && connectionOnly ? '保存连接' : '下一步'}
                </Button>
              ) : (
                <Button
                  theme="solid"
                  type="primary"
                  loading={stepSubmitting}
                  disabled={stepSubmitting || !precheckReady}
                  onClick={() => void handleFinish()}
                >
                  完成
                </Button>
              )}
            </Space>
          </div>
        }
      >
        {/* Top Synology-style progress bar */}
        <div className="cs-wizard-steps">
          {isMobile ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                <Text strong>
                  {wizardStepTitles[Math.min(step, wizardStepTitles.length - 1)]}
                </Text>
                <Text size="small" type="tertiary" className="cs-mono">
                  步骤 {step + 1} / {wizardStepTitles.length}
                </Text>
              </div>
              <Progress
                percent={Math.round(((step + 1) / wizardStepTitles.length) * 100)}
                size="small"
                aria-label={`创建步骤 ${step + 1} / ${wizardStepTitles.length}`}
              />
            </div>
          ) : (
            <Steps current={step} size="small" type="basic">
              {wizardStepTitles.map((title) => (
                <Steps.Step key={title} title={title} />
              ))}
            </Steps>
          )}
        </div>

        {/* Scrollable Step Body */}
        <Spin spinning={stepSubmitting} tip="正在保存配置…">
          <div className="cs-wizard-body">
          {/* Step 0: Provider Selection */}
          {step === 0 && (
            <>
              <CapabilityComparison driver={driver} />
              <ProviderPickerWall compact selectedDriver={driverSelected ? driver : null} onSelectDriver={handleSelectDriver} />
            </>
          )}

          {/* Step 1: Account Authentication */}
          {step === 1 && (
            <>
              <div
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  gap: 10,
                  paddingBottom: 12,
                  borderBottom: '1px solid var(--semi-color-border)',
                  flexWrap: 'wrap',
                }}
              >
                <Space spacing={10}>
                  <ProviderIcon
                    driver={driver}
                    vendor={driver === 'webdav' ? authState.wdVendor : undefined}
                    size="md"
                    framed
                  />
                  <div>
                    <Text strong className="cs-section-title" style={{ display: 'block' }}>
                      连接至 {DRIVER_META[driver].label}
                    </Text>
                    <Text size="small" type="tertiary">
                      {DRIVER_META[driver].subtitle}
                    </Text>
                  </div>
                </Space>
                <Space spacing={6}>
                  {verifiedSummary && (
                    <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                      已验证：{verifiedSummary}
                    </Tag>
                  )}
                  {draftRemote && draftRemote.driver === driver && (
                    <Tag size="small" color="grey" type="light">
                      草稿连接已就绪
                    </Tag>
                  )}
                </Space>
              </div>

              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>连接名称 *</label>
                <Input
                  value={connName}
                  onChange={setConnName}
                  placeholder={`例如：家庭 ${DRIVER_META[driver].label}`}
                  maxLength={48}
                />
              </div>

              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 4 }}
              >
                <Checkbox
                  checked={connectionOnly}
                  onChange={(e) => setConnectionOnly(Boolean(e.target.checked))}
                >
                  仅保存网盘连接，暂不创建同步任务
                </Checkbox>
                <Text size="small" type="tertiary">
                  保存后可在连接页调整限速，或点击「新建任务」选择本地目录和同步策略。数据加密只能在创建连接时启用；如需加密，请取消勾选并继续下一步。
                </Text>
              </Card>

              <DriverAuthPanel
                driver={driver}
                mode="create"
                active={visible && step === 1}
                state={authState}
                proxyUrl={effectiveProxyUrl}
                rateLimitQps={rateLimitQps}
                onChange={(patch) => setAuthState((prev) => ({ ...prev, ...patch }))}
                onSuggestedName={(suggested) =>
                  setConnName((prev) => {
                    const defaultPrefix = DRIVER_META[driver].label;
                    if (!prev.trim() || prev.trim().startsWith(defaultPrefix)) {
                      return suggested;
                    }
                    return prev;
                  })
                }
                onVerifiedSummary={setVerifiedSummary}
              />

              <Collapse>
                <Collapse.Panel header="网络与高级选项（代理策略与 API 限频）" itemKey="net">
                  <div style={SECTION_STYLE}>
                    <div style={FIELD_STYLE}>
                      <label style={LABEL_STYLE}>代理模式</label>
                      <RadioGroup
                        type="button"
                        buttonSize="small"
                        value={proxyMode}
                        onChange={(e) =>
                          setProxyMode(e.target.value as 'global' | 'direct' | 'custom')
                        }
                      >
                        <Radio value="global">继承全局代理</Radio>
                        <Radio value="direct">强制直连 (direct)</Radio>
                        <Radio value="custom">自定义代理</Radio>
                      </RadioGroup>
                      {proxyMode === 'custom' && (
                        <Input
                          value={customProxyUrl}
                          onChange={setCustomProxyUrl}
                          placeholder="例如：http://127.0.0.1:7890 或 socks5://127.0.0.1:7891"
                          className="cs-mono" style={{ marginTop: 6 }}
                        />
                      )}
                    </div>

                    <div style={FIELD_STYLE}>
                      <label style={LABEL_STYLE}>API 请求限频（QPS）</label>
                      <InputNumber
                        style={{ width: '100%', maxWidth: 220 }}
                        min={0}
                        max={MAX_CONNECTION_QPS}
                        step={nutstore ? 0.1 : 0.5}
                        value={rateLimitQps}
                        onChange={(val) => setRateLimitQps(Number(val) || 0)}
                      />
                      <span style={HINT_STYLE}>{getQpsHintForDriver(driver, authState.wdVendor)}</span>
                    </div>
                  </div>
                </Collapse.Panel>
              </Collapse>
            </>
          )}

          {/* Step 2: Task Settings */}
          {step === 2 && (
            <>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>连接名称 *</label>
                <Input value={connName} onChange={setConnName} maxLength={48} />
              </div>

              <Row gutter={[12, 12]}>
                <Col xs={24} sm={12}>
                  <div style={FIELD_STYLE}>
                    <label style={LABEL_STYLE}>{syncMode === 'mirror_download' ? '目标目录' : '源目录'}（NAS 已授权目录）*</label>
                    <InputGroup style={{ display: 'flex', width: '100%' }}>
                      <Input
                        value={localPath}
                        onChange={(val) => {
                          localPathEditedRef.current = true;
                          setLocalPath(val);
                        }}
                        prefix={<IconFolder />}
                        placeholder="/"
                        className="cs-mono" style={{ flex: 1 }}
                      />
                      <Button theme="light" type="tertiary" onClick={() => setPickerMode('local')}>
                        浏览
                      </Button>
                    </InputGroup>
                  </div>
                </Col>
                <Col xs={24} sm={12}>
                  <div style={FIELD_STYLE}>
                    <label style={LABEL_STYLE}>{syncMode === 'mirror_upload' ? '目标目录' : syncMode === 'mirror_download' ? '源目录' : '远程路径'}（云端目录）*</label>
                    <InputGroup style={{ display: 'flex', width: '100%' }}>
                      <Input
                        value={remotePath}
                        onChange={setRemotePath}
                        prefix={<IconCloud />}
                        placeholder="/"
                        className="cs-mono" style={{ flex: 1 }}
                      />
                      <Button theme="light" type="tertiary" onClick={() => setPickerMode('remote')}>
                        浏览
                      </Button>
                    </InputGroup>
                  </div>
                </Col>
              </Row>

              {localPathConflict && (
                <Banner
                  fullMode={false}
                  type="warning"
                  bordered
                  closeIcon={null}
                  description={formatLocalPathConflictMessage(localPathConflict, localPath)}
                />
              )}

              {vaultFilter.unknown && <Text type="tertiary">未能识别 OneDrive 类型，可在文件过滤中手动排除个人保管库。</Text>}
              {vaultFilter.available && (
                <Checkbox
                  checked={excludePersonalVault}
                  onChange={(e) => setExcludePersonalVault(Boolean(e.target.checked))}
                >
                  跳过个人保管库（按根目录名称匹配：{PERSONAL_VAULT_FOLDERS.join('、')}）
                </Checkbox>
              )}

              {!mirrorMode && <CapabilityRecommendations
                remote={draftRemote}
                current={{ conflict_policy: conflictPolicy }}
                onApply={(field, value) => {
                  if (field === 'conflict_policy' && typeof value === 'string') setConflictPolicy(value);
                }}
                note={
                  cryptEnabled
                    ? '启用数据加密后，云盘的 Delta 与内容 Hash 将不可用；创建完成后可在连接总览查看加密后的能力。'
                    : undefined
                }
              />}
              <CapabilityComparison driver={driver} current={draftRemote} crypt={cryptEnabled} compression={compressionEnabled} />

              {/* Sync Direction */}
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>同步方向 *</label>
                <RadioGroup
                  type="pureCard"
                  direction="horizontal"
                  value={syncMode}
                  onChange={(e) => {
                    const selected = e.target.value as SyncModeKey;
                    setSyncMode(selected);
                    if (selected === 'upload_only') setDeletePolicy(BACKUP_POLICY.delete_policy);
                  }}
                  className="cs-grid-3"
                >
                  {(['bidirectional', 'download_only', 'upload_only', 'mirror_upload', 'mirror_download'] as const).map((k) => (
                    <Radio
                      key={k}
                      value={k}
                      extra={SYNOLOGY_MODE_LABELS[k].desc}
                      style={{ width: '100%' }}
                    >
                      {SYNOLOGY_MODE_LABELS[k].label}
                    </Radio>
                  ))}
                </RadioGroup>
              </div>

              <div><Button size="small" onClick={() => {
                setSyncMode(BACKUP_POLICY.mode);
                setDeletePolicy(BACKUP_POLICY.delete_policy);
                setConflictPolicy(BACKUP_POLICY.conflict_policy);
              }}>使用安全备份预设</Button></div>

              {mirrorMode && (
                <MirrorModeNotice
                  upload={syncMode === 'mirror_upload'}
                  localPath={localPath}
                  remotePath={remotePath}
                  checked={mirrorAck === mirrorScope}
                  onChange={(checked) => setMirrorAck(checked ? mirrorScope : '')}
                />
              )}
              {syncMode === 'mirror_download' && (
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>多余文件处理方式</label>
                  <Select
                    value={mirrorDeletePolicy}
                    onChange={(value) => setMirrorDeletePolicy(String(value ?? 'trash_local'))}
                    optionList={MIRROR_LOCAL_DELETE_OPTIONS}
                    style={{ width: '100%' }}
                  />
                </div>
              )}
              {!mirrorMode && <div className="cs-grid-2">
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>删除策略</label>
                  <Select
                    value={deletePolicy}
                    onChange={(v) => setDeletePolicy(String(v ?? 'propagate'))}
                    style={{ width: '100%' }}
                    optionList={[
                      ...(syncMode === 'upload_only' ? [] : [{ value: 'trash_local', label: '移入本地回收站 (.opensync_trash)' }]),
                      { value: 'ignore_delete', label: '忽略删除操作（保留副本）' },
                      { value: 'propagate', label: '同步传播删除' },
                    ]}
                  />
                </div>
                <div style={FIELD_STYLE}>
                  <label style={LABEL_STYLE}>冲突处理策略</label>
                  <Select
                    value={conflictPolicy}
                    onChange={(v) => setConflictPolicy(String(v ?? 'local_wins'))}
                    style={{ width: '100%' }}
                    optionList={Object.entries(CONFLICT_POLICY_LABELS).map(([k, label]) => ({
                      value: k,
                      label,
                    }))}
                  />
                </div>
              </div>}
              {syncMode === 'upload_only' && deletePolicy === 'propagate' && (
                <Banner type="warning" fullMode={false} closeIcon={null} description="删除 NAS 文件会同步删除云端副本。" />
              )}

              {/* Client-side Data Encryption (rclone crypt) */}
              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
              >
                <div style={FIELD_HEADER_STYLE}>
                  <Checkbox
                    checked={cryptEnabled}
                    onChange={(e) => setCryptEnabled(Boolean(e.target.checked))}
                  >
                    <Space spacing={6}>
                      <IconLock size="small" />
                      <Text strong>数据加密（rclone crypt 客户端端到端加密）</Text>
                    </Space>
                  </Checkbox>
                  <Text size="small" type="tertiary">
                    兼容开源 rclone 独立解密
                  </Text>
                </div>

                {cryptEnabled && (
                  <>
                    <Banner
                      fullMode={false}
                      type="warning"
                      bordered
                      closeIcon={null}
                      description="一旦启用数据加密，此连接创建后将无法停用加密或更改密码，系统亦无法找回明文密码。遗失密码与盐值将导致云端密文永久无法解密，请务必妥善离线备份。"
                    />
                    <Text size="small" type="tertiary">
                      加密大文件的中断恢复成本高于明文任务：下载支持从已下载位置 Range 续传；上传仅在底层驱动支持分片续传时可跨重启继续，否则中断后需整文件重传。
                    </Text>

                    <Text size="small" type="tertiary">
                      加密格式与官方 rclone crypt 完全兼容，脱离 OpenSync 也能用 rclone 挂载或解密云端数据。
                      <Button
                        theme="borderless"
                        size="small"
                        icon={<IconLink />}
                        style={{ padding: '0 4px', height: 'auto' }}
                        onClick={() => setDecryptDocOpen(true)}
                      >
                        查看离线解密说明
                      </Button>
                    </Text>

                    <div className="cs-grid-2">
                      <div style={FIELD_STYLE}>
                        <label style={LABEL_STYLE}>加密密码 (password) *</label>
                        <Input
                          mode="password"
                          value={cryptPassword}
                          onChange={setCryptPassword}
                          placeholder="强口令，用于加密文件数据"
                        />
                      </div>
                      <div style={FIELD_STYLE}>
                        <label style={LABEL_STYLE}>盐值密码 (password2，推荐)</label>
                        <Input
                          mode="password"
                          value={cryptPassword2}
                          onChange={setCryptPassword2}
                          placeholder="可选盐值，增强加密安全性"
                        />
                      </div>
                    </div>

                    <div className="cs-grid-2">
                      <div style={FIELD_STYLE}>
                        <label style={LABEL_STYLE}>文件名加密模式</label>
                        <Select
                          style={{ width: '100%' }}
                          value={cryptFilenameEnc}
                          onChange={(val) => {
                            const next = String(val ?? 'standard');
                            setCryptFilenameEnc(next);
                            if (next === 'off') {
                              setCryptDirNameEnc(false);
                            }
                          }}
                          optionList={[
                            { value: 'standard', label: 'standard（标准文件名加密，推荐）' },
                            { value: 'obfuscate', label: 'obfuscate（轻度混淆，避免长路径超限）' },
                            { value: 'off', label: 'off（仅加密文件内容，保留原文件名）' },
                          ]}
                        />
                      </div>
                      <div style={FIELD_STYLE}>
                        <label style={LABEL_STYLE}>目录名加密 (directory_name_encryption)</label>
                        <div style={{ height: 32, display: 'flex', alignItems: 'center', gap: 10 }}>
                          <Switch
                            size="small"
                            disabled={cryptFilenameEnc === 'off'}
                            checked={cryptFilenameEnc !== 'off' && cryptDirNameEnc}
                            onChange={setCryptDirNameEnc}
                          />
                          <Text size="small" type="secondary">
                            {cryptFilenameEnc === 'off'
                              ? '保留原文件名时目录名不加密'
                              : cryptDirNameEnc
                                ? '加密目录名称'
                                : '保留目录明文名称'}
                          </Text>
                        </div>
                      </div>
                    </div>

                    <Checkbox
                      checked={cryptAck}
                      onChange={(e) => setCryptAck(Boolean(e.target.checked))}
                    >
                      <Text strong type="danger" size="small">
                        我已妥善备份加密密码与盐值，了解遗失后数据将无法解密
                      </Text>
                    </Checkbox>
                  </>
                )}
              </Card>

              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
              >
                <div style={FIELD_HEADER_STYLE}>
                  <Checkbox
                    checked={compressionEnabled}
                    onChange={(e) => setCompressionEnabled(Boolean(e.target.checked))}
                  >
                    <Text strong>客户端压缩（rclone compress）</Text>
                  </Checkbox>
                  <Text size="small" type="tertiary">
                    云端使用可被上游 rclone 读取的压缩布局；首次同步后不能切换布局。压缩上传为流式写入，大文件中断后需整文件重传；下载支持 Range 续传。
                  </Text>
                </div>
                {compressionEnabled && (
                  <div className="cs-grid-2">
                    <div style={FIELD_STYLE}>
                      <label style={LABEL_STYLE}>压缩算法</label>
                      <Select
                        value={compressionMode}
                        style={{ width: '100%' }}
                        optionList={[
                          { value: 'gzip', label: 'gzip（兼容性优先）' },
                          { value: 'zstd', label: 'zstd（速度与压缩率更均衡）' },
                        ]}
                        onChange={(value) => {
                          setCompressionMode(value === 'zstd' ? 'zstd' : 'gzip');
                          setCompressionLevel(0);
                        }}
                      />
                    </div>
                    <div style={FIELD_STYLE}>
                      <label style={LABEL_STYLE}>压缩级别（0=默认）</label>
                      <InputNumber
                        value={compressionLevel}
                        min={compressionMode === 'zstd' ? 0 : -2}
                        max={compressionMode === 'zstd' ? 4 : 9}
                        style={{ width: '100%' }}
                        onChange={(value) => {
                          const next = Number(value) || 0;
                          setCompressionLevel(
                            compressionMode === 'zstd'
                              ? Math.max(0, Math.min(4, next))
                              : Math.max(-2, Math.min(9, next)),
                          );
                        }}
                      />
                    </div>
                  </div>
                )}
              </Card>

              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 6 }}
              >
                <div style={FIELD_HEADER_STYLE}>
                  <Checkbox
                    checked={normalizeNFC}
                    onChange={(e) => setNormalizeNFC(Boolean(e.target.checked))}
                  >
                    <Text strong>NFD 文件名规范化为 NFC</Text>
                  </Checkbox>
                  <Text size="small" type="tertiary">
                    将 macOS 等系统产生的 NFD 分解文件名统一规范化为 NFC 进行比对与新文件写入，并兼容已有原始路径。
                  </Text>
                </div>
              </Card>
            </>
          )}

          {/* Step 3: Summary & Confirmation */}
          {step === 3 && (
            <>
              <Banner
                fullMode={false}
                type="info"
                bordered
                closeIcon={null}
                description="请核对以下连接与同步任务摘要，点击「完成」后将保存配置并生效。"
              />
              <Card bodyStyle={{ padding: '12px 16px' }}>
                <Descriptions
                  row={false}
                  align="left"
                  size="small"
                  data={[
                    {
                      key: '云提供商',
                      value: (
                        <Space spacing={6}>
                          <ProviderIcon
                            driver={driver}
                            vendor={driver === 'webdav' ? authState.wdVendor : undefined}
                            size="xs"
                          />
                          <span>
                            {DRIVER_META[driver].label}
                            {verifiedSummary ? `（${verifiedSummary}）` : ''}
                          </span>
                        </Space>
                      ),
                    },
                    { key: '连接名称', value: connName.trim() || DRIVER_META[driver].label },
                    {
                      key: syncMode === 'mirror_download' ? '目标目录（NAS）' : '源目录',
                      value: <span className="cs-mono">{localPath}</span>,
                    },
                    {
                      key: syncMode === 'mirror_upload' ? '目标目录（云盘）' : syncMode === 'mirror_download' ? '源目录（云盘）' : '远程路径',
                      value: (
                        <span className="cs-mono">
                          {normalizeRemotePathInput(remotePath)}
                        </span>
                      ),
                    },
                    { key: '同步方向', value: SYNOLOGY_MODE_LABELS[syncMode].label },
                    {
                      key: '删除策略',
                      value: syncMode === 'mirror_upload' ? '清理云端多余项' : syncMode === 'mirror_download'
                        ? MIRROR_LOCAL_DELETE_OPTIONS.find((option) => option.value === mirrorDeletePolicy)?.label
                        : DELETE_POLICY_LABELS[deletePolicy] || deletePolicy,
                    },
                    {
                      key: '冲突处理',
                      value: mirrorMode ? '以源目录内容为准' : CONFLICT_POLICY_LABELS[conflictPolicy] || conflictPolicy,
                    },
                    {
                      key: '数据加密',
                      value: cryptEnabled
                        ? `已启用 (rclone crypt · ${cryptFilenameEnc}${cryptFilenameEnc !== 'off' && cryptDirNameEnc ? ' · 含目录名加密' : ''}${cryptPassword2 ? ' · 含盐值' : ''})`
                        : '未启用（明文传输）',
                    },
                    {
                      key: '客户端压缩',
                      value: compressionEnabled
                        ? `已启用 (${compressionMode} · level ${compressionLevel || '自动'})`
                        : '未启用',
                    },
                    {
                      key: '文件过滤',
                      value: `排除 ${excludedTypes.length + excludedCategories.length} 类文件 · 共 ${composedIgnoreRules.length} 条忽略规则 · 最大文件 ${maxFileSizeMB > 0 ? `${maxFileSizeMB} MB` : '无限制'}`,
                    },
                    {
                      key: '保护与限速',
                      value: `熔断阈值 ${massDeleteThresholdPct}% · 处理周期 ${pollingIntervalSec}s · 上传 ${formatSpeedLimitHint(bwUpKbps)} / 下载 ${formatSpeedLimitHint(bwDownKbps)}`,
                    },
                  ]}
                />
              </Card>

              <TaskPolicyExamples mode={syncMode} deletion={syncMode === 'mirror_download' ? mirrorDeletePolicy : deletePolicy} conflict={conflictPolicy} />
              <TaskPrecheckResult query={precheck} />
              <TaskStartOptions value={startMode} onChange={setStartMode} />
            </>
          )}
          </div>
        </Spin>
      </SideSheet>

      <DecryptDocSheet visible={decryptDocOpen} zIndex={1004} onClose={() => setDecryptDocOpen(false)} />

      {/* Advanced Settings Nested Drawer (Synology Cloud Sync style) */}
      <SideSheet
        visible={advOpen}
        title="高级设置（文件过滤、安全阈值与连接限速）"
        placement="right"
        width="min(760px, 100vw)"
        className="cs-app-drawer"
        zIndex={1004}
        onCancel={() => setAdvOpen(false)}
        bodyStyle={{ paddingTop: isMobile ? 8 : 10 }}
        footer={
          <div className="cs-modal-footer">
            <Text size="small" type="tertiary">
              这些设置仅作用于当前连接
            </Text>
            <Space spacing={8}>
              <Button theme="borderless" type="tertiary" onClick={() => setAdvOpen(false)}>
                关闭
              </Button>
              <Button theme="solid" type="primary" onClick={() => setAdvOpen(false)}>
                确定
              </Button>
            </Space>
          </div>
        }
      >
        <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
          <TaskFilterTester options={filterOptions} />
          {/* Max File Size */}
          <div style={{ display: 'flex', alignItems: 'center', gap: 10, flexWrap: 'wrap' }}>
            <Checkbox
              checked={maxFileSizeMB > 0}
              onChange={(e) => setMaxFileSizeMB(e.target.checked ? 1024 : 0)}
            >
              不同步大于以下大小的文件
            </Checkbox>
            <InputNumber
              size="small"
              min={0}
              disabled={maxFileSizeMB <= 0}
              value={maxFileSizeMB}
              onChange={(v) => setMaxFileSizeMB(Math.max(0, Number(v) || 0))}
              style={{ width: 120 }}
            />
            <Text size="small" type="tertiary">
              MB（0 表示不限制）
            </Text>
          </div>

          {/* File Category Filters */}
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>按文件类别排除</label>
            <FileCategoryCheckboxes
              value={excludedCategories}
              onChange={setExcludedCategories}
              enabled={visible}
            />
          </div>

          {/* File Type Filter Groups */}
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>排除系统与缓存文件</label>
            <CheckboxGroup
              value={excludedTypes}
              onChange={(vals) => setExcludedTypes(vals as string[])}
              className="cs-grid-2"
            >
              {FILE_TYPE_GROUPS.map((g) => (
                <Checkbox
                  key={g.id}
                  value={g.id}
                  extra={<span className="cs-mono">{g.hint}</span>}
                >
                  {g.label}
                </Checkbox>
              ))}
            </CheckboxGroup>
          </div>

          {/* Custom Extension Exclusions */}
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>自定义扩展名或文件名排除（回车添加）</label>
            <TagInput
              value={customExtensions}
              onChange={setCustomExtensions}
              placeholder="例如：*.log、*.bak、cache/"
              addOnBlur
              showClear
            />
          </div>

          {/* Raw Ignore Patterns */}
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>自定义忽略规则（gitignore 语法，每行一条）</label>
            <TextArea
              rows={2}
              className="cs-mono"
              value={rawIgnoreText}
              onChange={setRawIgnoreText}
              placeholder={'*.part\n/temp_cache/\n!important.tmp'}
            />
          </div>

          <Divider margin={2} />

          {/* Safety & Polling */}
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>删除保护总开关</label>
              <Switch
                size="small"
                checked={!deleteGuardDisabled}
                onChange={(checked) => setDeleteGuardDisabled(!checked)}
              />
            </div>
            <span style={HINT_STYLE}>
              {deleteGuardDisabled
                ? '已关闭：批量删除熔断、整目录删除保护、首次镜像删除/覆盖确认等全部停用，删除与覆盖会直接执行。'
                : '开启：统一启用批量删除熔断、整目录删除保护、首次镜像删除/覆盖确认等全部保护。'}
            </span>
          </div>

          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>大量删除熔断阈值</label>
                <Text size="small" className="cs-mono">
                  {deleteGuardDisabled ? '已关闭' : `${massDeleteThresholdPct}%`}
                </Text>
              </div>
              <Slider
                min={10}
                max={100}
                step={5}
                disabled={deleteGuardDisabled}
                value={massDeleteThresholdPct}
                onChange={(v) => setMassDeleteThresholdPct(Number(v) || 50)}
              />
              <span style={HINT_STYLE}>单次计划删除比例超过阈值时自动暂停等待人工确认</span>
            </div>

            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>连接处理周期（秒）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={10}
                max={86400}
                step={10}
                value={pollingIntervalSec}
                onChange={(v) => setCustomPollingIntervalSec(Number(v) ? Math.max(10, Number(v)) : undefined)}
              />
              <span style={HINT_STYLE}>
                所有同步任务默认按该周期检测云端变化；任务级覆盖可在任务「高级设置」中调整。
              </span>
            </div>
          </div>

          {/* Connection Bandwidth Limits */}
          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>连接上传限速（KB/s）</label>
                <Text size="small" type="tertiary" className="cs-mono">
                  {formatSpeedLimitHint(bwUpKbps)}
                </Text>
              </div>
              <InputNumber
                style={{ width: '100%' }}
                min={0}
                step={256}
                value={bwUpKbps}
                onChange={(v) => setBwUpKbps(Math.max(0, Number(v) || 0))}
              />
            </div>

            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>连接下载限速（KB/s）</label>
                <Text size="small" type="tertiary" className="cs-mono">
                  {formatSpeedLimitHint(bwDownKbps)}
                </Text>
              </div>
              <InputNumber
                style={{ width: '100%' }}
                min={0}
                step={256}
                value={bwDownKbps}
                onChange={(v) => setBwDownKbps(Math.max(0, Number(v) || 0))}
              />
            </div>
          </div>
        </div>
      </SideSheet>

      {/* Local / Remote Folder Picker Sub-Modal */}
      <FolderPickerModal
        visible={pickerMode !== null}
        mode={pickerMode === 'remote' ? 'remote' : 'local'}
        remoteId={draftRemote?.id}
        remoteName={connName}
        initialPath={pickerMode === 'remote' ? remotePath : localPath}
        existingTasks={existingTasks}
        onCancel={() => setPickerMode(null)}
        onSelect={(picked) => {
          if (pickerMode === 'remote') {
            setRemotePath(picked);
          } else {
            localPathEditedRef.current = true;
            setLocalPath(picked);
          }
          setPickerMode(null);
        }}
      />
    </>
  );
}
