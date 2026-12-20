import { lazy, Suspense, useCallback, useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Collapse,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  Select,
  Space,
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
  IconCopy,
  IconExternalOpen,
  IconKey,
  IconShield,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type GDriveAuthExchangeResult,
  type GDriveAuthStartResult,
  type OneDriveAuthExchangeResult,
  type OneDriveAuthStartResult,
  type OneDriveDevicePollResult,
  type OneDriveDeviceStartResult,
  type Pan123VerifyPayload,
  type Pan123VerifyResult,
  type ProviderOAuthExchangeResult,
  type ProviderOAuthStartResult,
  type QuarkQRPollResult,
  type QuarkQRStartResult,
  type QuarkVerifyResult,
  type RemoteItem,
  type S3VerifyPayload,
  type S3VerifyResult,
  type SFTPHostKeyResult,
  type XunleiVerifyResult,
} from '../../../lib/api';
import { copyText } from '../../../lib/clipboard';
import { openExternalUrl } from '../../../lib/fnosSdk';
import { formatBytes, isNutstoreWebDAV, NUTSTORE_DAV_URL, type DriverKey } from '../../../lib/format';
import { notify } from '../../../lib/notify';
import { useViewport } from '../../../lib/useViewport';
import { EmptyState, ListSkeleton } from '../../SemiFeedback';
import { buildCloud139Config, type Cloud139AuthState } from '../cloud139Config';
import { buildCloud189Config } from '../cloud189Config';
import { buildPan115Config, type Pan115AuthState } from '../pan115Config';
import {
  buildAzureBlobConfig,
  buildBoxConfig,
  buildSeafileConfig,
  defaultRcloneStorageAuthState,
  rcloneStorageAuthStateFromRemote,
  type RcloneStorageAuthState,
} from '../rcloneStorageConfig';
import {
  applyS3PresetPatch,
  buildS3Config,
  buildS3VerifyPayload,
  S3_PROVIDER_PRESETS,
  s3PresetFor,
  type S3EtagMd5Default,
  type S3ListVersionDefault,
} from '../s3Config';
import {
  AUTH_FIELD_HEADER_STYLE,
  AUTH_HINT_STYLE,
  AuthField,
  AuthSection,
  QuotaVerifyCard,
  SavedSecretTag,
  VerifyResultCard,
} from '../shared/AuthFormPrimitives';
import { extractTokenJson, isMaskedSecret } from '../shared/credentialUtils';
import OAuthCodeFlowPanel from '../shared/OAuthCodeFlowPanel';
import QrLoginCard, { formatCountdown } from '../shared/QrLoginCard';
import { useOAuthCodeFlow } from '../shared/useOAuthCodeFlow';
import { useQrAuthSession } from '../shared/useQrAuthSession';
import {
  buildInternationalRcloneConfig,
  buildPikPakConfig,
  buildWPSConfig,
  createDefaultPikPakAuthState,
  DEFAULT_GUANGYAPAN_AUTH_VALUES,
  DEFAULT_GUANGYAPAN_CLIENT_ID,
  DEFAULT_WPS_AUTH_STATE,
  DEFAULT_XUNLEI_AUTH_VALUES,
  defaultInternationalRcloneAuthState,
  toGuangYaPanConfigPayload,
  toXunleiConfigPayload,
  type GuangYaPanAuthValues,
  type InternationalRcloneAuthState,
  type PikPakAuthState,
  type WPSAuthState,
  type XunleiAuthValues,
} from './extraDriverConfigs';

const CloudDriversAuthFields = lazy(() => import('../CloudDriversAuthFields'));
const InternationalRcloneAuthFields = lazy(() => import('../InternationalRcloneAuthFields'));
const RcloneStorageAuthFields = lazy(() => import('../RcloneStorageAuthFields'));
const PikPakAuthFields = lazy(() => import('../PikPakAuthFields'));
const WPSAuthFields = lazy(() => import('../WPSAuthFields'));
const XunleiAuthFields = lazy(() => import('../XunleiAuthFields'));
const GuangYaPanAuthFields = lazy(() => import('../GuangYaPanAuthFields'));

const { Text } = Typography;

const GDRIVE_REDIRECT_URI = 'http://127.0.0.1:53682/';
const ONEDRIVE_REDIRECT_URI = 'http://localhost:53682/';

function isValidPortString(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed) return true;
  if (!/^\d+$/.test(trimmed)) return false;
  const n = Number(trimmed);
  return Number.isInteger(n) && n >= 1 && n <= 65535;
}

function gdriveAuthTab(config?: Record<string, string>): 'byoc' | 'token' {
  if (config?.auth_mode === 'byoc_desktop') return 'byoc';
  if (config?.auth_mode === 'rclone_token') return 'token';
  return config && isMaskedSecret(config.client_id, { treatEmptyAsMasked: true }) ? 'token' : 'byoc';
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

/* =====================================================================
   Shared Driver Auth State & Validation (Wizard Step 1 & Reauth Modal)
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
  const isMasked = (value: string | undefined) => isMaskedSecret(value, { treatEmptyAsMasked: true });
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
    p123ClientId: isMasked(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    p123ClientSecret: '',
    p123HasClientSecret: Boolean(cfg.client_secret),
    p123AccessToken: '',
    p123TokenExpiresAt: pan123Protocol === 'web' || pan123Protocol === 'personal' ? '' : (cfg.token_expires_at || ''),
    p123WebUser: isMasked(cfg.web_user) ? '' : (cfg.web_user ?? ''),
    p123WebPassword: '',
    p123HasWebPassword: Boolean(cfg.web_password),
    p123RootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',
    p123UploadConcurrency: Math.min(8, Math.max(1, Number(cfg.upload_concurrency) || 3)),
    p123UseDirectLink: cfg.use_direct_link === 'true',
    p123DirectLinkKey: '',
    p123HasDirectLinkKey: Boolean(cfg.direct_link_key),
    p123DirectLinkTtl: Math.max(1, Number(cfg.direct_link_ttl) || 30),

    c189Type: cfg.type === 'family' ? 'family' : 'personal',
    c189Username: isMasked(cfg.username) ? '' : (cfg.username ?? ''),
    c189Password: '',
    c189HasPassword: Boolean(cfg.password),
    c189SmsCode: '',
    c189AccessToken: '',
    c189RefreshToken: '',
    c189HasRefreshToken: Boolean(cfg.refresh_token),
    c189SessionKey: '',
    c189SessionSecret: '',
    c189DeviceId: isMasked(cfg.device_id) ? '' : (cfg.device_id ?? ''),
    c189UserFinger: isMasked(cfg.user_finger) ? '' : (cfg.user_finger ?? ''),
    c189FamilyId: isMasked(cfg.family_id) ? '' : (cfg.family_id ?? ''),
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
    p115ClientId: isMasked(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    p115AccessToken: '',
    p115HasAccessToken: Boolean(cfg.access_token),
    p115RefreshToken: '',
    p115HasRefreshToken: Boolean(cfg.refresh_token),
    p115TokenExpiresAt: '',
    p115RootFolderId: cfg.root_folder_id && cfg.root_folder_id !== '0' ? cfg.root_folder_id : '',
    p115UploadConcurrency: Math.min(6, Math.max(1, Number(cfg.upload_concurrency) || 2)),

    aliDriveType:
      cfg.drive_type === 'backup' ? 'backup' : cfg.drive_type === 'default' ? 'default' : 'resource',
    aliDriveId: isMasked(cfg.drive_id) ? '' : (cfg.drive_id ?? ''),
    aliClientId: isMasked(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    aliClientSecret: '',
    aliHasClientSecret: Boolean(cfg.client_secret),
    aliRefreshToken: '',
    aliHasRefreshToken: Boolean(cfg.refresh_token),
    aliAccessToken: '',
    aliTokenExpiresAt: '',
    aliApiUrlAddress:
      !isMasked(cfg.api_url_address) && cfg.api_url_address
        ? cfg.api_url_address
        : 'https://api.oplist.org/alicloud/renewapi',
    aliRootFolderId: cfg.root_folder_id && cfg.root_folder_id !== 'root' ? cfg.root_folder_id : '',
    aliRemoveWay: cfg.remove_way === 'delete' ? 'delete' : 'trash',
    aliRapidUpload: cfg.rapid_upload !== 'false',
    aliUploadConcurrency: Math.min(6, Math.max(1, Number(cfg.upload_concurrency) || 2)),

    baiduClientId: isMasked(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    baiduClientSecret: '',
    baiduHasClientSecret: Boolean(cfg.client_secret),
    baiduRefreshToken: '',
    baiduHasRefreshToken: Boolean(cfg.refresh_token),
    baiduAccessToken: '',
    baiduTokenExpiresAt: '',
    baiduApiUrlAddress:
      !isMasked(cfg.api_url_address) && cfg.api_url_address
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
    odClientId: isMasked(cfg.client_id) ? '' : (cfg.client_id ?? ''),
    odClientSecret: '',
    odHasClientSecret: Boolean(cfg.client_secret),
    odTenantId: cfg.tenant_id || 'common',
    odRedirectUri: cfg.redirect_uri || ONEDRIVE_REDIRECT_URI,
    odDriveId: isMasked(cfg.drive_id) ? '' : (cfg.drive_id ?? ''),
    odDriveType: cfg.drive_type || '',
    odTokenJson: '',
    odHasToken: Boolean(cfg.token),

    gdTab: gdriveAuthTab(cfg),
    gdClientId: isMasked(cfg.client_id) ? '' : (cfg.client_id ?? ''),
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
    sftpUser: isMasked(cfg.user) ? '' : (cfg.user ?? ''),
    sftpAuthMode,
    sftpPass: '',
    sftpHasPass,
    sftpKeyPem: '',
    sftpHasKeyPem: sftpHasKey,
    sftpKeyFilePass: '',
    sftpHasKeyFilePass: Boolean(cfg.key_file_pass),
    sftpHostKeys: isMasked(cfg.host_keys) ? '' : (cfg.host_keys ?? ''),

    smbHost: cfg.host || '',
    smbPort: cfg.port || '445',
    smbUser: isMasked(cfg.user) ? '' : (cfg.user ?? ''),
    smbPass: '',
    smbHasPass: Boolean(cfg.pass),
    smbDomain: cfg.domain || 'WORKGROUP',
    smbSpn: isMasked(cfg.spn) ? '' : (cfg.spn ?? ''),
    smbHideSpecialShare: cfg.hide_special_share !== 'false',
    smbCaseInsensitive: cfg.case_insensitive !== 'false',

    s3Provider: cfg.provider || 'AWS',
    s3Endpoint: cfg.endpoint || '',
    s3Region: cfg.region || 'us-east-1',
    s3Bucket: cfg.bucket || '',
    s3AccessKeyId: isMasked(cfg.access_key_id) ? '' : (cfg.access_key_id ?? ''),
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
        cfg.client_id && !isMasked(cfg.client_id)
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
  const isMasked = (value: string | undefined) => isMaskedSecret(value, { treatEmptyAsMasked: true });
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
        !user ||
        user.includes(':') ||
        isMasked(user) ||
        (pass && isMasked(pass)) ||
        (!pass && !(isEdit && state.wdHasPass))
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
      if (payload[key] && isMasked(payload[key])) delete payload[key];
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
    const refreshToken = isMasked(state.wopanRefreshToken) ? '' : state.wopanRefreshToken.trim();
    const accessToken = isMasked(state.wopanAccessToken) ? '' : state.wopanAccessToken.trim();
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
    if (isMasked(session) && !(isEdit && state.ctfileHasSession)) {
      return { error: '请填写城通网盘开放接口 Session' };
    }
    const root = state.ctfileRootFolderId.trim();
    if (root && !/^d?\d+$/.test(root)) {
      return { error: '根目录 ID 必须为数字或 d 加数字' };
    }
    if (!isMasked(session)) config.session = session;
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
      const extracted = extractTokenJson(state.huaweiTokenJson);
      const refreshToken = extracted?.data.refresh_token;
      if (!extracted || typeof refreshToken !== 'string' || !refreshToken.trim()) {
        return { error: '请粘贴包含 refresh_token 的华为云空间 Token JSON' };
      }
      config.token = extracted.json;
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
      const extracted = extractTokenJson(state.odTokenJson);
      if (!extracted) {
        return { error: 'OneDrive Token JSON 格式不正确，请检查粘贴内容' };
      }
      config.token = extracted.json;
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
    const existingClientId = isMasked(existingConfig?.client_id) ? '' : existingConfig?.client_id.trim();
    const clientIdChanged = clientId !== existingClientId;
    const rawToken = (byoc ? state.gdExchangedToken : state.gdRcloneToken).trim();
    if (rawToken) {
      const extracted = extractTokenJson(rawToken);
      if (!extracted) {
        return { error: 'Google Drive Token JSON 格式不合法' };
      }
      if (byoc && (!clientId || (!clientSecret && !(sameTab && !clientIdChanged && state.gdHasClientSecret)))) {
        return { error: '请填写 Google Cloud Desktop App 的 Client ID 和 Client Secret' };
      }
      if (!sameTab) config.auth_mode = byoc ? 'byoc_desktop' : 'rclone_token';
      config.token = extracted.json;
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
   Driver Auth Panel (Wizard Step 1 & Reauth Modal)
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

function renderQuarkVerifyCard(res: QuarkVerifyResult | null, provider: 'quark' | 'uc') {
  if (!res || !res.valid) return null;
  const isUC = provider === 'uc';
  return (
    <QuotaVerifyCard
      title={res.nickname || (isUC ? 'UC 账号' : '夸克账号')}
      badge={res.member_type ? <Tag size="small" color="grey" type="light">{res.member_type}</Tag> : undefined}
      usedBytes={res.use_capacity}
      totalBytes={res.total_capacity}
      progressLabel={isUC ? 'UC 网盘容量使用率' : '夸克网盘容量使用率'}
      footer={
        res.refreshed_cookie ? (
          <Text type="secondary" size="small">
            已自动同步服务端下发的新 Cookie（__puus）
          </Text>
        ) : undefined
      }
    />
  );
}

function QuarkAuthSection({
  active,
  mode,
  state,
  proxyUrl,
  onChange,
  onSuggestedName,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const isEdit = mode === 'edit';
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<QuarkVerifyResult | null>(null);
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onSuggestedNameRef = useRef(onSuggestedName);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onSuggestedNameRef.current = onSuggestedName;
  onVerifiedSummaryRef.current = onVerifiedSummary;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerifyResult(null);
    }
  }, [active]);

  const qr = useQrAuthSession<QuarkQRStartResult, QuarkQRPollResult>({
    active: active && state.quarkTab === 'qr',
    pollIntervalMs: 2000,
    defaultExpiresInSec: 180,
    minExpiresInSec: 30,
    initialMessage: '请使用夸克 App 扫描二维码并在手机上确认',
    expiredMessage: '二维码已过期，请点击「刷新二维码」重新获取',
    startErrorMessage: '获取夸克登录二维码失败',
    startSession: () => api.startQuarkQR({ proxy_url: proxyUrl.trim() || undefined }),
    pollSession: (sid) => api.pollQuarkQR(sid),
    cancelSession: (sid) => api.cancelQuarkQR(sid),
    evaluatePoll: (res) => {
      if (res.status === 'confirmed') {
        const nick = res.nickname?.trim() || '';
        return {
          kind: 'confirmed',
          nickname: nick,
          message:
            res.message ||
            (nick ? `已扫码确认登录：${nick}，Cookie 已自动填入` : '扫码登录成功，Cookie 已自动填入'),
        };
      }
      if (res.status === 'expired') {
        return {
          kind: 'expired',
          message: res.message || '二维码已过期，请点击「刷新二维码」重新获取',
        };
      }
      return { kind: 'continue', status: 'waiting', message: res.message };
    },
    onConfirmed: (res) => {
      if (res.cookie?.trim()) {
        onChangeRef.current({ quarkCookie: res.cookie.trim() });
        setVerifyResult(null);
      }
      const trimmedNick = res.nickname?.trim() || '';
      if (trimmedNick) {
        onSuggestedNameRef.current?.(`夸克网盘 - ${trimmedNick}`);
        onVerifiedSummaryRef.current?.(trimmedNick);
        notify.success(`夸克扫码登录成功：${trimmedNick}，Cookie 已自动填入`);
      } else {
        onVerifiedSummaryRef.current?.('夸克扫码已确认');
        notify.success('夸克扫码登录成功，Cookie 已自动填入');
      }
    },
    onExpired: () => notify.warning('夸克登录二维码已过期，请点击刷新重试'),
    onStartError: (_err, msg) => notify.error(msg),
    onPollError: (err) => ({
      status: 'waiting',
      stop: false,
      message: err instanceof Error ? `轮询暂遇异常：${err.message}` : '轮询暂遇异常，稍后重试…',
    }),
  });

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const rawCookie = submitted.quarkCookie.trim();
    if (!rawCookie) {
      notify.warning('请先粘贴夸克网盘 Cookie 再执行校验');
      return;
    }
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyQuarkCookie({
        cookie: rawCookie,
        provider: 'quark',
        root_folder_id: submitted.quarkRootFolderId.trim() || undefined,
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      if (res.valid) {
        if (res.refreshed_cookie?.trim()) {
          onChangeRef.current({ quarkCookie: res.refreshed_cookie.trim() });
        }
        const nick = res.nickname || '夸克账号';
        onVerifiedSummaryRef.current?.(nick);
        if (res.nickname?.trim()) {
          onSuggestedNameRef.current?.(`夸克网盘 - ${res.nickname.trim()}`);
        }
        notify.success(
          res.refreshed_cookie?.trim()
            ? `校验通过：${nick}（已自动应用刷新后的 Cookie）`
            : `校验通过：${nick}`,
        );
      } else {
        notify.error('Cookie 无效或已过期，请重新登录 pan.quark.cn 获取最新 Cookie');
      }
    } catch (err) {
      if (isCurrent(gen)) notify.error(err instanceof Error ? err.message : '校验夸克网盘 Cookie 失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  return (
    <AuthSection>
      <Tabs
        activeKey={state.quarkTab}
        onChange={(k) => {
          const nextTab = k as 'qr' | 'cookie';
          if (nextTab !== 'qr') {
            qr.cancelIfWaiting();
          }
          onChange({ quarkTab: nextTab });
        }}
        type="line"
      >
        <TabPane tab={isEdit ? '扫码续期（推荐）' : '扫码登录（推荐）'} itemKey="qr">
          <AuthSection style={{ paddingTop: 10 }}>
            <QrLoginCard
              title="夸克 App 扫码登录"
              titleExtra={
                <>
                  {!isEdit && (
                    <Tag size="small" color="grey" type="light">
                      默认限频 2.0 QPS
                    </Tag>
                  )}
                  {qr.status === 'confirmed' && (
                    <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                      已获取 Cookie
                    </Tag>
                  )}
                </>
              }
              qrImage={qr.session?.qr_code_image}
              qrAlt="夸克 App 扫码登录二维码"
              starting={qr.starting}
              status={qr.status}
              message={qr.message}
              remainingSec={qr.remainingSec}
              hideActionOnExpired
              idleDescription={
                isEdit
                  ? '点击右上角「获取登录二维码」扫码续期；如仅修改名称或根目录，留空保存将保留原 Cookie'
                  : '点击右上角「获取登录二维码」，使用手机夸克 App 扫码确认即可自动填入 Cookie'
              }
              scanGuide="打开手机「夸克 App」→ 点击右上角扫一扫 → 扫描左侧二维码并在手机端点击「确认登录」。"
              onStart={() => void qr.start()}
              confirmedSlot={
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <div style={AUTH_FIELD_HEADER_STYLE}>
                    <Space spacing={6}>
                      <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
                      <Text strong>
                        {qr.nickname ? `已登录账号：${qr.nickname}` : '扫码登录成功'}
                      </Text>
                    </Space>
                    <Button
                      size="small"
                      type="primary"
                      theme="light"
                      icon={<IconCheckCircleStroked />}
                      loading={verifying}
                      disabled={!state.quarkCookie.trim()}
                      onClick={() => void handleVerify()}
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
              }
            />
            {renderQuarkVerifyCard(verifyResult, 'quark')}
          </AuthSection>
        </TabPane>

        <TabPane tab="手动 Cookie" itemKey="cookie">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
              label={isEdit ? '更新夸克 Cookie（留空保持不变）' : '浏览器 Cookie *'}
              extra={
                <Button
                  size="small"
                  type="primary"
                  theme="light"
                  icon={<IconCheckCircleStroked />}
                  loading={verifying}
                  disabled={!state.quarkCookie.trim()}
                  onClick={() => void handleVerify()}
                >
                  {isEdit ? '校验新 Cookie' : '校验 Cookie'}
                </Button>
              }
              hint={
                <>
                  获取方式：登录 <Text code size="small">pan.quark.cn</Text> → 按 F12 打开开发者工具 → 切至 Network
                  面板 → 任选一条发往 <Text code size="small">drive-pc.quark.cn</Text> 的请求并复制完整 Cookie。
                </>
              }
            >
              <TextArea
                rows={4}
                className="cs-mono"
                value={state.quarkCookie}
                onChange={(val) => {
                  onChange({ quarkCookie: val });
                  if (verifyResult) setVerifyResult(null);
                }}
                placeholder={
                  isEdit
                    ? '仅在 Cookie 失效续期时粘贴新值；留空将保留原 Cookie 不变'
                    : '粘贴完整 Cookie 字符串，需包含 __pus / __puus 等登录态字段...'
                }
              />
            </AuthField>
            {renderQuarkVerifyCard(verifyResult, 'quark')}
          </AuthSection>
        </TabPane>
      </Tabs>

      <AuthField label="根目录 FID（可选，默认 0 为网盘根目录）">
        <Input
          className="cs-mono"
          value={state.quarkRootFolderId}
          onChange={(val) => onChange({ quarkRootFolderId: val })}
          placeholder="0（留空表示整个网盘根目录，也可填特定文件夹 FID 隔离同步范围）"
        />
      </AuthField>

      <Banner
        fullMode={false}
        type="warning"
        bordered
        closeIcon={null}
        description="夸克为非官方协议，存在风控限流或登录态过期风险，请勿作为唯一备份介质。"
      />
    </AuthSection>
  );
}

function UCAuthSection({
  active,
  mode,
  state,
  existingConfig,
  proxyUrl,
  rateLimitQps,
  onChange,
  onSuggestedName,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const isEdit = mode === 'edit';
  const [verifying, setVerifying] = useState(false);
  const [ucVerifyResult, setUcVerifyResult] = useState<{
    key: string;
    result: QuarkVerifyResult;
  } | null>(null);
  const onChangeRef = useRef(onChange);
  const onSuggestedNameRef = useRef(onSuggestedName);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  onChangeRef.current = onChange;
  onSuggestedNameRef.current = onSuggestedName;
  onVerifiedSummaryRef.current = onVerifiedSummary;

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
  const currentVerifyResult = ucVerifyResult?.key === ucVerifyKey ? ucVerifyResult.result : null;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setUcVerifyResult(null);
    }
  }, [active]);

  useEffect(() => {
    if (!currentVerifyResult?.valid) onVerifiedSummaryRef.current?.('');
  }, [currentVerifyResult]);

  const handleVerify = async () => {
    if (!ucVerifyRequest.cookie) {
      notify.warning('请先粘贴 UC 网盘 Cookie 再执行校验');
      return;
    }
    const gen = ++genRef.current;
    setUcVerifyResult(null);
    setVerifying(true);
    try {
      const res = await api.verifyQuarkCookie(ucVerifyRequest);
      if (!isCurrent(gen) || ucVerifyKey !== ucVerifyKeyRef.current) return;
      const cookie = (res.valid && res.refreshed_cookie?.trim()) || ucVerifyRequest.cookie;
      setUcVerifyResult({ key: JSON.stringify({ ...ucVerifyRequest, cookie }), result: res });
      if (res.valid) {
        if (res.refreshed_cookie?.trim()) {
          onChangeRef.current({ ucCookie: res.refreshed_cookie.trim() });
        }
        const nick = res.nickname || 'UC 账号';
        onVerifiedSummaryRef.current?.(nick);
        if (res.nickname?.trim()) {
          onSuggestedNameRef.current?.(`UC 网盘 - ${res.nickname.trim()}`);
        }
        notify.success(
          res.refreshed_cookie?.trim()
            ? `校验通过：${nick}（已自动应用刷新后的 Cookie）`
            : `校验通过：${nick}`,
        );
      } else {
        notify.error('Cookie 无效或已过期，请重新登录 drive.uc.cn 获取最新 Cookie');
      }
    } catch (err) {
      if (isCurrent(gen) && ucVerifyKey === ucVerifyKeyRef.current) {
        notify.error(err instanceof Error ? err.message : '校验 UC 网盘 Cookie 失败');
      }
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  return (
    <AuthSection>
      <AuthField
        label={
          <>
            {isEdit ? '更新 UC 网盘 Cookie（留空保持不变）' : '浏览器 Cookie *'}
            {!isEdit && (
              <Tag size="small" color="grey" type="light">
                默认限频 2.0 QPS
              </Tag>
            )}
          </>
        }
        extra={
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={verifying}
            disabled={!state.ucCookie.trim()}
            onClick={() => void handleVerify()}
          >
            {isEdit ? '校验新 Cookie' : '校验 Cookie'}
          </Button>
        }
        hint={
          <>
            获取方式：登录 <Text code size="small">drive.uc.cn</Text> → 按 F12 打开开发者工具 → 切至 Network
            面板 → 任选一条发往 <Text code size="small">pc-api.uc.cn</Text> 的请求并复制完整 Cookie。
          </>
        }
      >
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
      </AuthField>

      {renderQuarkVerifyCard(currentVerifyResult, 'uc')}

      <AuthField label="根目录 FID（可选，默认 0 为网盘根目录）">
        <Input
          className="cs-mono"
          value={state.ucRootFolderId}
          onChange={(val) => onChange({ ucRootFolderId: val })}
          placeholder="0（留空表示整个网盘根目录）"
        />
      </AuthField>

      <Banner
        fullMode={false}
        type="warning"
        bordered
        closeIcon={null}
        description="UC 网盘为非官方 Cookie 协议，存在风控限流或过期风险，请勿作为唯一备份介质。"
      />
    </AuthSection>
  );
}

function Pan123AuthSection({
  active,
  mode,
  state,
  proxyUrl,
  onChange,
  onSuggestedName,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const isEdit = mode === 'edit';
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<Pan123VerifyResult | null>(null);
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onSuggestedNameRef = useRef(onSuggestedName);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onSuggestedNameRef.current = onSuggestedName;
  onVerifiedSummaryRef.current = onVerifiedSummary;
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
    if (verifyResult) setVerifyResult(null);
  };

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const rootFolderId = submitted.p123RootFolderId.trim();
    if (rootFolderId && !/^\d+$/.test(rootFolderId)) {
      notify.warning('123 云盘根目录 ID 必须为非负数字（默认 0）');
      return;
    }
    if (submitted.p123Protocol === 'open_api') {
      if (!(submitted.p123ClientId.trim() && submitted.p123ClientSecret.trim()) && !submitted.p123AccessToken.trim()) {
        notify.warning(
          isEdit
            ? '校验新凭证需填写完整的 Client ID + Client Secret，或填写新的 Access Token'
            : '请先填写 Client ID 与 Client Secret，或填写 Access Token 再执行校验',
        );
        return;
      }
    } else if (!(submitted.p123WebUser.trim() && submitted.p123WebPassword) && !submitted.p123AccessToken.trim()) {
      notify.warning(
        isEdit
          ? '校验新凭证需填写完整的账号密码，或填写新的 Web Access Token'
          : '请先填写手机号/邮箱与密码，或填写 Web Access Token 再执行校验',
      );
      return;
    }

    const payload: Pan123VerifyPayload = {
      protocol: submitted.p123Protocol,
      root_folder_id: rootFolderId || undefined,
      proxy_url: proxyUrl.trim() || undefined,
    };
    if (submitted.p123Protocol === 'open_api') {
      if (submitted.p123ClientId.trim()) payload.client_id = submitted.p123ClientId.trim();
      if (submitted.p123ClientSecret.trim()) payload.client_secret = submitted.p123ClientSecret.trim();
      if (submitted.p123AccessToken.trim()) payload.access_token = submitted.p123AccessToken.trim();
      if (submitted.p123TokenExpiresAt.trim()) payload.token_expires_at = submitted.p123TokenExpiresAt.trim();
      payload.use_direct_link = submitted.p123UseDirectLink;
      if (submitted.p123UseDirectLink) {
        if (submitted.p123DirectLinkKey.trim()) payload.direct_link_key = submitted.p123DirectLinkKey.trim();
        if (submitted.p123DirectLinkTtl > 0) payload.direct_link_ttl = Math.round(submitted.p123DirectLinkTtl);
      }
    } else {
      if (submitted.p123WebUser.trim()) payload.web_user = submitted.p123WebUser.trim();
      if (submitted.p123WebPassword) payload.web_password = submitted.p123WebPassword;
      if (submitted.p123AccessToken.trim()) payload.access_token = submitted.p123AccessToken.trim();
      if (submitted.p123TokenExpiresAt.trim()) payload.token_expires_at = submitted.p123TokenExpiresAt.trim();
    }

    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyPan123(payload);
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      if (res.valid) {
        const patch: Partial<DriverAuthState> = {};
        if (res.access_token?.trim()) {
          patch.p123AccessToken = res.access_token.trim();
          patch.p123TokenExpiresAt = res.token_expires_at?.trim() || '';
        }
        if (Object.keys(patch).length > 0) onChangeRef.current(patch);
        const label = res.nickname || (res.uid ? `UID ${res.uid}` : '123 云盘账号');
        onVerifiedSummaryRef.current?.(label);
        if (res.nickname?.trim()) onSuggestedNameRef.current?.(`123 云盘 - ${res.nickname.trim()}`);
        notify.success(
          res.access_token ? `校验通过：${label}（已自动保存 Access Token）` : `校验通过：${label}`,
        );
      } else {
        notify.error('123 云盘凭证校验未通过，请检查填写内容');
      }
    } catch (err) {
      if (isCurrent(gen)) notify.error(err instanceof Error ? err.message : '校验 123 云盘凭证失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  return (
    <AuthSection>
      <AuthField
        label={
          <>
            接入协议
            {!isEdit && (
              <Tag size="small" color="grey" type="light">
                默认限频 3.0 QPS
              </Tag>
            )}
          </>
        }
        extra={
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={verifying}
            onClick={() => void handleVerify()}
          >
            校验凭证并查看配额
          </Button>
        }
      >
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
      </AuthField>

      {state.p123Protocol === 'open_api' ? (
        <AuthSection>
          <div className="cs-grid-2">
            <AuthField label="Client ID">
              <Input
                value={state.p123ClientId}
                onChange={(val) => {
                  onChange({ p123ClientId: val });
                  clearVerify();
                }}
                placeholder={isEdit ? '留空保持不变' : '123 云盘开放平台 Client ID'}
              />
            </AuthField>
            <AuthField
              label={`Client Secret${isEdit ? '（留空不变）' : ''}`}
              extra={<SavedSecretTag show={isEdit && state.p123HasClientSecret} />}
            >
              <Input
                mode="password"
                value={state.p123ClientSecret}
                onChange={(val) => {
                  onChange({ p123ClientSecret: val });
                  clearVerify();
                }}
                placeholder={isEdit ? '留空保持原有 Secret' : '将加密保存并自动刷新 Token'}
              />
            </AuthField>
          </div>

          <AuthField
            label="Access Token（可选，填写 Client ID/Secret 时可留空）"
            extra={
              state.p123TokenExpiresAt ? (
                <Tag size="small" color="grey" type="light" className="cs-mono">
                  有效期至 {state.p123TokenExpiresAt}
                </Tag>
              ) : undefined
            }
            hint="推荐使用 Client ID + Client Secret 自动签发并续期官方 OpenAPI Token，稳定免维护。"
          >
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
          </AuthField>
        </AuthSection>
      ) : (
        <AuthSection>
          <div className="cs-grid-2">
            <AuthField label="手机号或邮箱 (web_user)">
              <Input
                value={state.p123WebUser}
                onChange={(val) => {
                  onChange({ p123WebUser: val });
                  clearVerify();
                }}
                placeholder={isEdit ? '留空保持不变' : '123 云盘账号手机号或邮箱'}
              />
            </AuthField>
            <AuthField
              label={`登录密码${isEdit ? '（留空不变）' : ''}`}
              extra={<SavedSecretTag show={isEdit && state.p123HasWebPassword} />}
            >
              <Input
                mode="password"
                value={state.p123WebPassword}
                onChange={(val) => {
                  onChange({ p123WebPassword: val });
                  clearVerify();
                }}
                placeholder={isEdit ? '留空保持原有密码' : '将加密保存'}
              />
            </AuthField>
          </div>

          <AuthField
            label="Web Access Token（可选，可替代账号密码）"
            extra={
              state.p123TokenExpiresAt ? (
                <Tag size="small" color="grey" type="light" className="cs-mono">
                  有效期至 {state.p123TokenExpiresAt}
                </Tag>
              ) : undefined
            }
            hint={<Text size="small" type="warning">若账号触发短信/微信安全验证，请先在官方网页登录并填写 Web Access Token。</Text>}
          >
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
                  : '可选：粘贴网页端登录后的 Authorization Token'
              }
            />
          </AuthField>
        </AuthSection>
      )}

      {verifyResult && verifyResult.valid && (
        <QuotaVerifyCard
          title={verifyResult.nickname || '123 云盘账号'}
          badge={
            verifyResult.uid > 0 ? (
              <Tag size="small" color="grey" type="light" className="cs-mono">
                UID: {verifyResult.uid}
              </Tag>
            ) : undefined
          }
          usedBytes={verifyResult.used_bytes}
          totalBytes={verifyResult.total_bytes}
          progressLabel="123 云盘容量使用率"
          footer={
            <div style={AUTH_FIELD_HEADER_STYLE}>
              <Text type="tertiary" size="small" className="cs-mono">
                剩余空间：{formatBytes(verifyResult.free_bytes)}
              </Text>
              {verifyResult.access_token && (
                <Text type="secondary" size="small">
                  已同步 Access Token{verifyResult.token_expires_at ? `（至 ${verifyResult.token_expires_at}）` : ''}
                </Text>
              )}
            </div>
          }
        />
      )}

      <Card
        style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
        bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 10 }}
      >
        <div className="cs-grid-2">
          <AuthField label="根目录 ID（可选，默认 0）">
            <Input
              className="cs-mono"
              value={state.p123RootFolderId}
              onChange={(val) => onChange({ p123RootFolderId: val })}
              placeholder="0（纯数字目录 ID，留空为根目录）"
            />
          </AuthField>
          <AuthField label="分片上传并发数（1~8）">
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
          </AuthField>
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
                <AuthField
                  label={`直链鉴权密钥${isEdit ? '（留空不变）' : ''}`}
                  extra={<SavedSecretTag show={isEdit && state.p123HasDirectLinkKey} />}
                >
                  <Input
                    mode="password"
                    value={state.p123DirectLinkKey}
                    onChange={(val) => onChange({ p123DirectLinkKey: val })}
                    placeholder={isEdit ? '留空保持原有密钥' : '可选，未开启鉴权可留空'}
                  />
                </AuthField>
                <AuthField label="直链有效期（分钟）">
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
                </AuthField>
              </div>
            )}
          </>
        )}
      </Card>
    </AuthSection>
  );
}

function HuaweiDriveAuthSection({
  active,
  mode,
  state,
  proxyUrl,
  onChange,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const isEdit = mode === 'edit';
  const [hwTab, setHwTab] = useState<'oauth' | 'token'>('oauth');
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onVerifiedSummaryRef.current = onVerifiedSummary;

  const oauth = useOAuthCodeFlow<ProviderOAuthStartResult, ProviderOAuthExchangeResult>({
    active: active && hwTab === 'oauth',
    autoOpen: true,
    validateStart: () => {
      if (!stateRef.current.huaweiClientId.trim() || !stateRef.current.huaweiClientSecret.trim()) {
        notify.warning('请先填写华为应用 Client ID 和 Client Secret');
        return false;
      }
      return true;
    },
    startRequest: () =>
      api.startHuaweiDriveOAuth({
        client_id: stateRef.current.huaweiClientId.trim(),
        client_secret: stateRef.current.huaweiClientSecret.trim(),
        proxy_url: proxyUrl.trim() || undefined,
      }),
    exchangeRequest: (session, callbackInput) =>
      api.exchangeHuaweiDriveOAuth({
        session_id: session.session_id,
        callback_input: callbackInput,
        proxy_url: proxyUrl.trim() || undefined,
      }),
    onStarted: () => notify.success('已生成华为云空间授权链接，正在打开登录页…'),
    onExchanged: (res) => {
      onChangeRef.current({ huaweiTokenJson: res.token_json });
      onVerifiedSummaryRef.current?.('华为云空间已授权');
      notify.success(
        res.expiry
          ? `华为云空间 Token 换取成功，已自动填入（有效期至 ${res.expiry}）`
          : '华为云空间 Token 换取成功并已自动填入',
      );
    },
    onStartError: (err) => notify.error(err instanceof Error ? err.message : '生成华为云空间授权链接失败'),
    onExchangeError: (err) => notify.error(err instanceof Error ? err.message : '换取华为云空间 Token 失败'),
  });

  return (
    <AuthSection>
      <div className="cs-grid-2">
        <AuthField label="Client ID" htmlFor="huawei-client-id" required>
          <Input
            id="huawei-client-id"
            value={state.huaweiClientId}
            placeholder="华为应用 OAuth Client ID"
            onChange={(value) => {
              onChange({ huaweiClientId: value, huaweiTokenJson: '' });
              oauth.reset();
            }}
          />
        </AuthField>
        <AuthField
          label={`Client Secret${isEdit ? '（重新授权时填写）' : ''}`}
          htmlFor="huawei-client-secret"
          required={!isEdit}
        >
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
              oauth.reset();
            }}
          />
        </AuthField>
      </div>
      <Tabs
        type="card"
        activeKey={hwTab}
        onChange={(key) => setHwTab(key as 'oauth' | 'token')}
      >
        <TabPane tab="华为网页授权（推荐）" itemKey="oauth">
          <OAuthCodeFlowPanel
            banner="在 AppGallery Connect 创建 Web 应用并启用云盘服务，把回调地址配置为 http://127.0.0.1:53682/，然后使用同一应用的 Client ID / Client Secret 完成授权。"
            session={oauth.session}
            starting={oauth.starting}
            exchanging={oauth.exchanging}
            callbackInput={oauth.callbackInput}
            onCallbackInputChange={oauth.setCallbackInput}
            callbackLabel="粘贴回调 URL（或授权码）并换取 Token"
            callbackPlaceholder="http://127.0.0.1:53682/?code=...&state=..."
            authorized={oauth.authorized}
            expiry={oauth.expiry}
            startLabel="生成华为授权链接"
            openLabel="打开华为授权页"
            copySuccessMessage="华为授权链接已复制"
            onStart={() => void oauth.start()}
            onExchange={() => void oauth.exchange()}
          />
        </TabPane>

        <TabPane tab="手动导入 Token" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <Banner
              type="warning"
              closeIcon={null}
              description="备用方式：仍可使用 rclone 授权后导出的 Token JSON。需包含 refresh_token，并与上方 Client ID / Client Secret 来自同一个华为应用。"
            />
            <AuthField label={`Token JSON${isEdit ? '（留空沿用）' : ''}`} htmlFor="huawei-token" required={!isEdit}>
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
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>
      <AuthField label="根目录 ID（可选）" htmlFor="huawei-root-folder">
        <Input
          id="huawei-root-folder"
          value={state.huaweiRootFolderId}
          placeholder="留空使用华为云盘根目录"
          onChange={(value) => onChange({ huaweiRootFolderId: value })}
        />
      </AuthField>
    </AuthSection>
  );
}

function OneDriveAuthSection({
  active,
  mode,
  state,
  proxyUrl,
  onChange,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const { isMobile } = useViewport();
  const isEdit = mode === 'edit';
  const [odDriveMeta, setOdDriveMeta] = useState<OneDriveDriveMeta | null>(null);
  const [odAuthorizedFromCallback, setOdAuthorizedFromCallback] = useState(false);
  const [odCallbackExpiry, setOdCallbackExpiry] = useState('');

  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  const devicePollIntervalRef = useRef(5000);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onVerifiedSummaryRef.current = onVerifiedSummary;

  const applyOneDriveAuthorization = useCallback((result: OneDriveAuthExchangeResult) => {
    const driveId = stateRef.current.odDriveId.trim();
    const driveType = stateRef.current.odDriveType.trim();
    const patch: Partial<DriverAuthState> = { odTokenJson: result.token_json };
    const matches = Boolean(result.drive_id) && (!driveId || driveId === result.drive_id);
    if (matches) {
      if (!driveId) patch.odDriveId = result.drive_id;
      if (!driveType && result.drive_type) patch.odDriveType = result.drive_type;
    }
    onChangeRef.current(patch);
    setOdDriveMeta(
      matches
        ? {
            drive_name: result.drive_name,
            owner_name: result.owner_name,
            used_bytes: result.used_bytes,
            total_bytes: result.total_bytes,
          }
        : null,
    );
    onVerifiedSummaryRef.current?.((matches && (result.owner_name || result.drive_name)) || 'OneDrive 已授权');
  }, []);

  const authCode = useOAuthCodeFlow<OneDriveAuthStartResult, OneDriveAuthExchangeResult>({
    active: active && state.odTab === 'auth_code',
    autoOpen: true,
    validateStart: () => {
      if (!stateRef.current.odClientId.trim()) {
        notify.warning('请先填写 Azure 应用 Client ID');
        return false;
      }
      return true;
    },
    startRequest: () =>
      api.startOneDriveAuth({
        region: stateRef.current.odRegion,
        tenant_id: stateRef.current.odTenantId.trim() || 'common',
        client_id: stateRef.current.odClientId.trim(),
        client_secret: stateRef.current.odClientSecret.trim() || undefined,
        drive_id: stateRef.current.odDriveId.trim() || undefined,
        redirect_uri: stateRef.current.odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI,
        proxy_url: proxyUrl.trim() || undefined,
      }),
    exchangeRequest: (session, callbackInput) =>
      api.exchangeOneDriveCode({
        session_id: session.session_id,
        callback_input: callbackInput,
        proxy_url: proxyUrl.trim() || undefined,
      }),
    onStarted: (res) => {
      setOdAuthorizedFromCallback(false);
      setOdCallbackExpiry('');
      setOdDriveMeta(null);
      onChangeRef.current({ odRedirectUri: res.redirect_uri });
      notify.success('已生成微软授权链接，正在打开登录页…');
    },
    onExchanged: (res) => {
      applyOneDriveAuthorization(res);
      notify.success('OneDrive Token 换取成功并已自动填充');
    },
    onStartError: (err) => notify.error(err instanceof Error ? err.message : '生成 OneDrive 授权链接失败'),
    onExchangeError: (err) => notify.error(err instanceof Error ? err.message : '换取 OneDrive Token 失败'),
  });

  const deviceCode = useQrAuthSession<OneDriveDeviceStartResult, OneDriveDevicePollResult>({
    active: active && state.odTab === 'device_code',
    pollIntervalMs: 5000,
    defaultExpiresInSec: 900,
    minExpiresInSec: 60,
    initialStatus: 'pending',
    initialMessage: '等待浏览器中完成登录并输入上方设备码…',
    expiredMessage: '设备码已超时过期，请点击「重新获取设备码」',
    startErrorMessage: '获取 OneDrive 设备码失败',
    startSession: () =>
      api.startOneDriveDevice({
        region: stateRef.current.odRegion,
        tenant_id: stateRef.current.odTenantId.trim() || 'common',
        client_id: stateRef.current.odClientId.trim(),
        drive_id: stateRef.current.odDriveId.trim() || undefined,
        proxy_url: proxyUrl.trim() || undefined,
      }),
    pollSession: (sid) => api.pollOneDriveDevice(sid),
    onStarted: (res) => {
      const nextIntervalMs = Math.max(2, res.interval || 5) * 1000;
      devicePollIntervalRef.current = nextIntervalMs;
      notify.info('已获取设备码，请在微软登录页输入设备码完成授权');
      return {
        pollIntervalMs: nextIntervalMs,
        initialStatus: 'pending',
        message: res.message || '等待浏览器中完成登录并输入上方设备码…',
      };
    },
    evaluatePoll: (res) => {
      if (res.status === 'authorized' && res.token_json) {
        return {
          kind: 'confirmed',
          message: res.message || 'OneDrive 授权完成，Token 已自动填入',
        };
      }
      if (res.status === 'slow_down') {
        const nextIntervalMs = Math.min(30_000, Math.max(2000, devicePollIntervalRef.current + 5000));
        devicePollIntervalRef.current = nextIntervalMs;
        return {
          kind: 'continue',
          status: 'slow_down',
          nextIntervalMs,
          message: res.message || '微软服务端要求放慢轮询频率，已自动调整间隔…',
        };
      }
      if (res.status === 'expired') {
        return { kind: 'expired', message: res.message || '设备码已过期，请重新获取' };
      }
      if (res.status === 'denied') {
        return { kind: 'denied', message: res.message || '用户已拒绝授权申请' };
      }
      return { kind: 'continue', status: 'pending', message: res.message };
    },
    onConfirmed: (res) => {
      if (res.token_json) {
        applyOneDriveAuthorization({ ...res, token_json: res.token_json });
        notify.success('OneDrive 设备码授权成功');
      }
    },
    onExpired: () => notify.warning('OneDrive 设备码已过期'),
    onDenied: () => notify.warning('OneDrive 授权被拒绝'),
    onStartError: (_err, msg) => notify.error(msg),
    onPollError: (err) => ({
      status: 'pending',
      stop: false,
      message: err instanceof Error ? `轮询暂遇异常：${err.message}` : '轮询暂遇异常，稍后重试…',
    }),
  });

  // OneDrive OAuth web callback postMessage listener
  useEffect(() => {
    if (!active) return;
    const onMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data as Record<string, unknown> | null;
      if (!data || typeof data !== 'object') return;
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
        setOdAuthorizedFromCallback(true);
        setOdCallbackExpiry(typeof data.expiry === 'string' ? data.expiry : '');
        notify.success('OneDrive 授权回调成功，Token 已自动填入');
      } else if (data.type === 'opensync:onedrive-error' && typeof data.error === 'string') {
        notify.error(`OneDrive 授权失败：${data.error}`);
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [active, applyOneDriveAuthorization]);

  const resetAllTransient = () => {
    authCode.reset();
    deviceCode.reset();
    setOdAuthorizedFromCallback(false);
    setOdCallbackExpiry('');
    setOdDriveMeta(null);
  };

  const handleCopy = async (value: string, label: string) => {
    const ok = await copyText(value);
    if (ok) notify.success(`已复制${label}`);
    else notify.warning('浏览器限制剪贴板写入，请手动选中复制');
  };

  const handleStartDevice = () => {
    if (!stateRef.current.odClientId.trim()) {
      notify.warning('请先填写已启用公共客户端流的 Azure Client ID');
      return;
    }
    resetAllTransient();
    void deviceCode.start();
  };

  const odAuthorized = authCode.authorized || deviceCode.status === 'confirmed' || odAuthorizedFromCallback;
  const odTokenExpiry = authCode.expiry || odCallbackExpiry;
  const odStepCurrent = odAuthorized ? 2 : authCode.session ? 2 : state.odClientId.trim() ? 1 : 0;

  return (
    <AuthSection>
      <AuthField label="OneDrive 服务区域">
        <RadioGroup
          type="button"
          value={state.odRegion}
          onChange={(e) => {
            onChange({ odRegion: e.target.value as 'global' | 'cn' });
            resetAllTransient();
          }}
        >
          <Radio value="global">国际版 (Global / Microsoft 365)</Radio>
          <Radio value="cn">中国版 (21Vianet 世纪互联)</Radio>
        </RadioGroup>
      </AuthField>

      <Tabs
        activeKey={state.odTab}
        onChange={(k) => {
          const nextTab = k as 'auth_code' | 'device_code' | 'rclone_token';
          if (nextTab === state.odTab) return;
          onChange({ odTab: nextTab, odTokenJson: '' });
          resetAllTransient();
        }}
        type="card"
      >
        <TabPane tab="OAuth 授权码（推荐）" itemKey="auth_code">
          <OAuthCodeFlowPanel
            headerSlot={
              <>
                <Steps type="basic" size="small" direction={isMobile ? 'vertical' : 'horizontal'} current={odStepCurrent}>
                  <Steps.Step title="填入 Azure 凭证" description="Client ID 与密钥" />
                  <Steps.Step title="打开微软授权页" description="登录并同意访问" />
                  <Steps.Step title="换取 Token" description="自动填充 Token" />
                </Steps>
                <div className="cs-grid-2">
                  <AuthField label="Azure Client ID" required>
                    <Input
                      value={state.odClientId}
                      onChange={(val) => {
                        onChange({ odClientId: val });
                        resetAllTransient();
                      }}
                      placeholder="应用程序(客户端) ID，如 xxxxxxxx-xxxx-..."
                    />
                  </AuthField>
                  <AuthField
                    label={`客户端密钥 (Client Secret)${isEdit ? '（留空不变）' : ''}`}
                    extra={<SavedSecretTag show={isEdit && state.odHasClientSecret} />}
                  >
                    <Input
                      mode="password"
                      value={state.odClientSecret}
                      onChange={(val) => {
                        onChange({ odClientSecret: val });
                        resetAllTransient();
                      }}
                      placeholder={
                        isEdit
                          ? '留空保留原有密钥；如需在线重新授权请填写'
                          : '填写「证书和密码」中的「值 (Value)」'
                      }
                    />
                  </AuthField>
                </div>
                <span style={AUTH_HINT_STYLE}>
                  Azure Web 应用须填写客户端密码的 <strong>值 (Value)</strong>（不是 Secret ID）；移动/桌面公共客户端可留空。
                </span>
                <div className="cs-grid-2">
                  <AuthField label="Tenant ID（可选）">
                    <Input
                      value={state.odTenantId}
                      onChange={(val) => {
                        onChange({ odTenantId: val });
                        resetAllTransient();
                      }}
                      placeholder="默认 common（单租户商业版填目录租户 ID）"
                    />
                  </AuthField>
                  <AuthField
                    label="回调地址 (Redirect URI)"
                    extra={
                      <Text
                        link
                        size="small"
                        onClick={() =>
                          void handleCopy(state.odRedirectUri.trim() || ONEDRIVE_REDIRECT_URI, '回调地址')
                        }
                      >
                        复制
                      </Text>
                    }
                  >
                    <Input
                      className="cs-mono"
                      value={state.odRedirectUri}
                      onChange={(val) => {
                        onChange({ odRedirectUri: val });
                        resetAllTransient();
                      }}
                      placeholder={ONEDRIVE_REDIRECT_URI}
                    />
                  </AuthField>
                </div>
              </>
            }
            session={authCode.session}
            starting={authCode.starting}
            startDisabled={!state.odClientId.trim()}
            exchanging={authCode.exchanging}
            callbackInput={authCode.callbackInput}
            onCallbackInputChange={authCode.setCallbackInput}
            alwaysShowCallback
            callbackLabel="粘贴回调 URL（或授权码）并换取 Token"
            callbackPlaceholder="http://localhost:53682/?code=M.C5...&state=..."
            authorized={authCode.authorized || odAuthorizedFromCallback}
            expiry={odTokenExpiry}
            startLabel="生成微软授权链接"
            restartLabel="重新生成链接"
            openLabel="打开微软授权页"
            copySuccessMessage="OneDrive 授权链接已复制"
            onStart={() => void authCode.start()}
            onExchange={() => void authCode.exchange()}
          />
        </TabPane>

        <TabPane tab="在线设备码（无需密钥）" itemKey="device_code">
          <AuthSection style={{ paddingTop: 10 }}>
            <Banner
              fullMode={false}
              type="warning"
              bordered
              closeIcon={null}
              description="设备码属于公共客户端流（不使用客户端密钥）：须先在 Azure 门户「身份验证 → 高级设置」开启「允许公共客户端流（Allow public client flows）」。"
            />
            <div className="cs-grid-2">
              <AuthField label="Azure Client ID" required>
                <Input
                  value={state.odClientId}
                  onChange={(val) => {
                    onChange({ odClientId: val });
                    if (deviceCode.session || deviceCode.starting || odAuthorized) resetAllTransient();
                  }}
                  placeholder="填写已开启公共客户端流的 Azure Client ID"
                />
              </AuthField>
              <AuthField label="Tenant ID（可选）">
                <Input
                  value={state.odTenantId}
                  onChange={(val) => {
                    onChange({ odTenantId: val });
                    if (deviceCode.session || deviceCode.starting || odAuthorized) resetAllTransient();
                  }}
                  placeholder="默认 common"
                />
              </AuthField>
            </div>

            <Card
              style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
              bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
            >
              <div style={AUTH_FIELD_HEADER_STYLE}>
                <Space spacing={6}>
                  <IconKey />
                  <Text strong>在线设备码授权（Device Code）</Text>
                </Space>
                <Space spacing={6}>
                  {deviceCode.status === 'confirmed' && (
                    <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                      已授权
                    </Tag>
                  )}
                  <Button
                    size="small"
                    type="primary"
                    theme="solid"
                    icon={<IconKey />}
                    loading={deviceCode.starting}
                    disabled={deviceCode.starting}
                    onClick={handleStartDevice}
                  >
                    {deviceCode.session ? '重新获取设备码' : '获取设备码'}
                  </Button>
                </Space>
              </div>

              {deviceCode.starting ? (
                <ListSkeleton rows={2} compact />
              ) : !deviceCode.session ? (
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
                        {deviceCode.session.user_code}
                      </span>
                    </div>
                    <Space spacing={6}>
                      <Button
                        size="small"
                        type="primary"
                        theme="light"
                        icon={<IconCopy />}
                        onClick={() => void handleCopy(deviceCode.session!.user_code, '设备码')}
                      >
                        复制设备码
                      </Button>
                      <Button
                        size="small"
                        type="tertiary"
                        theme="light"
                        icon={<IconExternalOpen />}
                        onClick={() => void openExternalUrl(deviceCode.session!.verification_uri)}
                      >
                        打开微软登录页
                      </Button>
                    </Space>
                  </div>

                  <div style={AUTH_FIELD_HEADER_STYLE}>
                    <Space spacing={6}>
                      {(deviceCode.status === 'pending' || deviceCode.status === 'slow_down') && (
                        <>
                          <Spin size="small" />
                          <Tag size="small" color="blue" type="light">
                            等待授权（每 {Math.round(deviceCode.pollIntervalMs / 1000)}s 轮询）
                          </Tag>
                        </>
                      )}
                      {deviceCode.status === 'confirmed' && (
                        <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                          授权成功，Token JSON 已自动填入
                        </Tag>
                      )}
                      {(deviceCode.status === 'expired' || deviceCode.status === 'denied') && (
                        <Tag size="small" color="red" type="light">
                          {deviceCode.status === 'denied' ? '授权已拒绝' : '设备码已过期'}
                        </Tag>
                      )}
                    </Space>
                    {(deviceCode.status === 'pending' || deviceCode.status === 'slow_down') && (
                      <Tag size="small" color="grey" type="light" className="cs-mono">
                        剩余 {formatCountdown(deviceCode.remainingSec)}
                      </Tag>
                    )}
                  </div>
                  {deviceCode.message && (
                    <Text type="tertiary" size="small">
                      {deviceCode.message}
                    </Text>
                  )}
                </div>
              )}
            </Card>
          </AuthSection>
        </TabPane>

        <TabPane tab="导入 rclone Token" itemKey="rclone_token">
          <AuthSection style={{ paddingTop: 10 }}>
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
              <AuthField label="自定义 Client ID（可选）">
                <Input
                  value={state.odClientId}
                  onChange={(val) => onChange({ odClientId: val })}
                  placeholder="仅在使用自有 Azure App 时填写"
                />
              </AuthField>
              <AuthField label="自定义 Client Secret（可选）">
                <Input
                  mode="password"
                  value={state.odClientSecret}
                  onChange={(val) => onChange({ odClientSecret: val })}
                  placeholder="仅在使用自有 Azure 客户端密钥时填写"
                />
              </AuthField>
            </div>
            <span style={AUTH_HINT_STYLE}>
              将终端输出的完整 Token JSON（支持直接粘贴带 ---&gt; 标记的整段输出）填入下方输入框。
            </span>
          </AuthSection>
        </TabPane>
      </Tabs>

      {(state.odDriveId || odDriveMeta) && (
        <QuotaVerifyCard
          title={
            odDriveMeta?.owner_name
              ? `已识别账号：${odDriveMeta.owner_name}`
              : odDriveMeta?.drive_name || '已识别 OneDrive 驱动器'
          }
          badge={
            state.odDriveType ? (
              <Tag size="small" color="grey" type="light">
                {state.odDriveType}
              </Tag>
            ) : undefined
          }
          usedBytes={odDriveMeta?.used_bytes ?? 0}
          totalBytes={odDriveMeta?.total_bytes ?? 0}
          progressLabel="OneDrive 容量使用率"
          detail={
            state.odDriveId ? (
              <Text type="tertiary" size="small" className="cs-mono">
                Drive ID: {state.odDriveId}
              </Text>
            ) : undefined
          }
        />
      )}

      <AuthField
        label={`Token JSON${isEdit ? '（留空保持原有 Token 不变）' : ' *（授权后自动填充，也可手动粘贴）'}`}
        extra={
          (odAuthorized || (isEdit && state.odHasToken)) ? (
            <Tag size="small" color="grey" type="light">
              {odAuthorized ? '已自动填充新 Token' : '已配置 Token'}
            </Tag>
          ) : undefined
        }
      >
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
      </AuthField>

      <div className="cs-grid-2">
        <AuthField label="Drive ID（可选，自动探测）">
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
        </AuthField>
        <AuthField label="Drive Type（可选）">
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
        </AuthField>
      </div>
    </AuthSection>
  );
}

function GDriveAuthSection({
  active,
  mode,
  state,
  existingConfig,
  proxyUrl,
  onChange,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const { isMobile } = useViewport();
  const isEdit = mode === 'edit';
  const storedTab = gdriveAuthTab(existingConfig);
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onVerifiedSummaryRef.current = onVerifiedSummary;

  const oauth = useOAuthCodeFlow<GDriveAuthStartResult, GDriveAuthExchangeResult>({
    active: active && state.gdTab === 'byoc',
    autoOpen: true,
    clearSessionOnExchange: true,
    validateStart: () => {
      if (!stateRef.current.gdClientId.trim() || !stateRef.current.gdClientSecret.trim()) {
        notify.warning('请先填写 Google Cloud Desktop App 的 Client ID 和 Client Secret');
        return false;
      }
      return true;
    },
    startRequest: () =>
      api.startGDriveAuth({
        client_id: stateRef.current.gdClientId.trim(),
        client_secret: stateRef.current.gdClientSecret.trim(),
        redirect_uri: GDRIVE_REDIRECT_URI,
      }),
    exchangeRequest: (session, callbackInput) =>
      api.exchangeGDriveCode({
        session_id: session.session_id,
        callback_input: callbackInput,
        proxy_url: proxyUrl.trim() || undefined,
      }),
    onStarted: (res) => {
      onChangeRef.current({ gdRedirectUri: res.redirect_uri, gdExchangedToken: '', gdCallbackInput: '' });
      notify.success('已生成 PKCE 授权链接，正在打开 Google 授权页…');
    },
    onExchanged: (res) => {
      onChangeRef.current({ gdExchangedToken: res.token_json });
      onVerifiedSummaryRef.current?.('Google Drive 已授权');
      notify.success('Google Drive Token 换取成功并已自动填充');
    },
    onStartError: (err) => notify.error(err instanceof Error ? err.message : '生成 Google 授权链接失败'),
    onExchangeError: (err) => notify.error(err instanceof Error ? err.message : '换取 Google Drive Token 失败'),
  });

  // Sync callback input into state.gdCallbackInput so parent validation detects unexchanged input
  useEffect(() => {
    if (oauth.callbackInput !== stateRef.current.gdCallbackInput) {
      onChangeRef.current({ gdCallbackInput: oauth.callbackInput });
    }
  }, [oauth.callbackInput]);

  // Google Drive OAuth web callback postMessage listener
  useEffect(() => {
    if (!active || state.gdTab !== 'byoc') return;
    const onMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data as Record<string, unknown> | null;
      if (!data || typeof data !== 'object') return;
      if (data.type === 'opensync:gdrive-token' && typeof data.token_json === 'string') {
        onChangeRef.current({ gdExchangedToken: data.token_json });
        onVerifiedSummaryRef.current?.('Google Drive 已授权');
        notify.success('Google Drive 授权回调成功，Token 已自动填入');
      } else if (data.type === 'opensync:gdrive-error' && typeof data.error === 'string') {
        notify.error(`Google Drive 授权失败：${data.error}`);
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [active, state.gdTab]);

  const gdStepCurrent = state.gdExchangedToken
    ? 2
    : oauth.session
      ? 2
      : state.gdClientId && state.gdClientSecret
        ? 1
        : 0;

  return (
    <AuthSection>
      <Tabs
        activeKey={state.gdTab}
        onChange={(k) => {
          const tab = k as 'byoc' | 'token';
          oauth.reset();
          onChange({
            gdTab: tab,
            gdClientId:
              isEdit &&
              tab === storedTab &&
              !isMaskedSecret(existingConfig?.client_id, { treatEmptyAsMasked: true })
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
          <OAuthCodeFlowPanel
            banner="在 GCP「OAuth 同意屏幕」务必点击「发布应用（In Production）」，否则测试模式 Token 将在 7 天后失效。"
            bannerType="warning"
            headerSlot={
              <Steps type="basic" size="small" direction={isMobile ? 'vertical' : 'horizontal'} current={gdStepCurrent}>
                <Steps.Step title="填入桌面端凭证" description="GCP Desktop App" />
                <Steps.Step title="生成 PKCE 授权" description="登录 Google 同意" />
                <Steps.Step title="换取 Token" description="粘贴回调 URL" />
              </Steps>
            }
            redirectUri={undefined}
            session={oauth.session}
            starting={oauth.starting}
            startDisabled={!state.gdClientId.trim() || !state.gdClientSecret.trim()}
            exchanging={oauth.exchanging}
            callbackInput={state.gdCallbackInput}
            onCallbackInputChange={(val) => {
              oauth.setCallbackInput(val);
              onChange({ gdCallbackInput: val });
            }}
            alwaysShowCallback
            callbackRedirectDisplay={oauth.session?.redirect_uri || GDRIVE_REDIRECT_URI}
            callbackLabel="粘贴回调 URL（或授权码）并换取 Token"
            callbackPlaceholder="http://127.0.0.1:53682/?code=4/0A...&state=..."
            callbackHint="（跳转后提示无法访问属正常现象，复制地址栏完整 URL 粘贴到下方即可）"
            authorized={Boolean(state.gdExchangedToken)}
            expiry={oauth.expiry}
            startLabel="生成 PKCE 授权链接"
            restartLabel="重新生成链接"
            openLabel="打开 Google 授权页"
            copySuccessMessage="PKCE 授权链接已复制"
            extraTags={
              isEdit && storedTab === 'byoc' && state.gdHasToken && !state.gdExchangedToken ? (
                <Tag size="small" color="grey" type="light">
                  当前已配置 Token（留空保持不变）
                </Tag>
              ) : undefined
            }
            onStart={() => {
              oauth.reset();
              onChange({ gdExchangedToken: '', gdCallbackInput: '' });
              void oauth.start();
            }}
            onExchange={() => void oauth.exchange()}
          />
          <AuthSection style={{ marginTop: 12 }}>
            <div className="cs-grid-2">
              <AuthField label="Client ID" required={!isEdit}>
                <Input
                  value={state.gdClientId}
                  onChange={(val) => {
                    onChange({ gdClientId: val, gdExchangedToken: '', gdCallbackInput: '' });
                    oauth.reset();
                  }}
                  placeholder="xxxx.apps.googleusercontent.com"
                />
              </AuthField>
              <AuthField
                label={`Client Secret${isEdit ? '（留空不变）' : ''}`}
                required={!isEdit}
                extra={<SavedSecretTag show={isEdit && storedTab === 'byoc' && state.gdHasClientSecret} />}
              >
                <Input
                  mode="password"
                  value={state.gdClientSecret}
                  onChange={(val) => {
                    onChange({ gdClientSecret: val, gdExchangedToken: '', gdCallbackInput: '' });
                    oauth.reset();
                  }}
                  placeholder={isEdit ? '留空保留原 Secret；重新授权请填写' : 'GOCSPX-...'}
                />
              </AuthField>
            </div>
          </AuthSection>
        </TabPane>

        <TabPane tab="导入 rclone Token" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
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
            <AuthField
              label={`粘贴 rclone 输出的 Token JSON${isEdit ? '（留空保持不变）' : ''}`}
              required={!isEdit}
              extra={<SavedSecretTag show={isEdit && storedTab === 'token' && state.gdHasToken}>已配置 Token</SavedSecretTag>}
            >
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
            </AuthField>
            <div className="cs-grid-2">
              <AuthField label="Client ID（可选）" htmlFor="gdrive-rclone-client-id">
                <Input
                  id="gdrive-rclone-client-id"
                  value={state.gdClientId}
                  onChange={(val) => onChange({ gdClientId: val })}
                  placeholder="使用自定义 rclone 客户端时填写"
                />
              </AuthField>
              <AuthField label="Client Secret（可选）" htmlFor="gdrive-rclone-client-secret">
                <Input
                  id="gdrive-rclone-client-secret"
                  mode="password"
                  value={state.gdClientSecret}
                  onChange={(val) => onChange({ gdClientSecret: val })}
                />
              </AuthField>
            </div>
          </AuthSection>
        </TabPane>
      </Tabs>
      <AuthField
        label="共享云端硬盘 ID（可选）"
        htmlFor="gdrive-team-drive-id"
        hint={isEdit ? '更换授权方式或云端硬盘时，请选择「更换账号或目录」以重建同步基线。' : undefined}
      >
        <Input
          id="gdrive-team-drive-id"
          value={state.gdTeamDriveId}
          onChange={(val) => onChange({ gdTeamDriveId: val })}
          placeholder="留空使用我的云端硬盘"
        />
      </AuthField>
    </AuthSection>
  );
}

function SftpAuthSection({
  active,
  mode,
  state,
  proxyUrl,
  onChange,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const isEdit = mode === 'edit';
  const [hostKeyLoading, setHostKeyLoading] = useState(false);
  const [hostKeyInfo, setHostKeyInfo] = useState<SFTPHostKeyResult | null>(null);
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onVerifiedSummaryRef.current = onVerifiedSummary;
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setHostKeyLoading(false);
      setHostKeyInfo(null);
    }
  }, [active]);

  const handleFetchHostKey = async () => {
    const submitted = stateRef.current;
    const host = submitted.sftpHost.trim();
    const port = submitted.sftpPort.trim() || '22';
    if (!host) {
      notify.warning('请先填写 SFTP 主机地址');
      return;
    }
    if (!isValidPortString(port)) {
      notify.warning('SFTP 端口必须为 1~65535 之间的整数');
      return;
    }
    const gen = ++genRef.current;
    setHostKeyLoading(true);
    try {
      const res = await api.fetchSFTPHostKey({ host, port, proxy_url: proxyUrl || undefined });
      if (!isCurrent(gen)) return;
      onChangeRef.current({ sftpHostKeys: res.known_host_line || res.host_key });
      setHostKeyInfo(res);
      onVerifiedSummaryRef.current?.(`${host}:${port}`);
      notify.success(`已捕获主机公钥（${res.key_type} · ${res.fingerprint_sha256}）`);
    } catch (err) {
      if (isCurrent(gen)) notify.error(err instanceof Error ? err.message : '获取 SFTP 主机公钥失败');
    } finally {
      if (isCurrent(gen)) setHostKeyLoading(false);
    }
  };

  const showPass = state.sftpAuthMode === 'password' || state.sftpAuthMode === 'both';
  const showKey = state.sftpAuthMode === 'key' || state.sftpAuthMode === 'both';

  return (
    <AuthSection>
      <div className="cs-grid-2">
        <AuthField label="主机地址 (Host)" required>
          <Input
            value={state.sftpHost}
            onChange={(val) => {
              onChange({ sftpHost: val });
              if (hostKeyInfo) setHostKeyInfo(null);
            }}
            placeholder="例如：192.168.1.50 或 sftp.example.com"
          />
        </AuthField>
        <AuthField label="端口 (Port)">
          <Input
            className="cs-mono"
            value={state.sftpPort}
            onChange={(val) => {
              onChange({ sftpPort: val });
              if (hostKeyInfo) setHostKeyInfo(null);
            }}
            placeholder="22"
          />
        </AuthField>
      </div>

      <div className="cs-grid-2">
        <AuthField label="用户名 (User)" required>
          <Input
            value={state.sftpUser}
            onChange={(val) => onChange({ sftpUser: val })}
            placeholder="SSH 登录账号，如 root / backup"
          />
        </AuthField>
        <AuthField label="认证方式">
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
        </AuthField>
      </div>

      {showPass && (
        <AuthField
          label={`SSH 密码${isEdit ? '（留空保持不变）' : ''}`}
          required={!isEdit && state.sftpAuthMode === 'password'}
          extra={<SavedSecretTag show={isEdit && state.sftpHasPass}>已配置密码</SavedSecretTag>}
        >
          <Input
            mode="password"
            value={state.sftpPass}
            onChange={(val) => onChange({ sftpPass: val })}
            placeholder={isEdit ? '留空则保留原已加密密码' : '将加密保存'}
          />
        </AuthField>
      )}

      {showKey && (
        <AuthSection>
          <AuthField
            label={`PEM 私钥 (key_pem)${isEdit ? '（留空保持不变）' : ''}`}
            required={!isEdit && state.sftpAuthMode === 'key'}
            extra={<SavedSecretTag show={isEdit && state.sftpHasKeyPem}>已配置私钥</SavedSecretTag>}
          >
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
          </AuthField>
          <AuthField
            label={`私钥口令 (key_file_pass，可选)${isEdit ? '（留空不变）' : ''}`}
            extra={<SavedSecretTag show={isEdit && state.sftpHasKeyFilePass}>已配置口令</SavedSecretTag>}
          >
            <Input
              mode="password"
              value={state.sftpKeyFilePass}
              onChange={(val) => onChange({ sftpKeyFilePass: val })}
              placeholder={isEdit ? '留空保持原有私钥口令' : '若私钥未设口令请留空'}
            />
          </AuthField>
        </AuthSection>
      )}

      <AuthField
        label={
          <>
            主机公钥固定 (host_keys · TOFU)
            {state.sftpHostKeys.trim() && (
              <Tag size="small" color="grey" type="light" prefixIcon={<IconShield size="small" />}>
                已固定
              </Tag>
            )}
          </>
        }
        extra={
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconKey />}
            loading={hostKeyLoading}
            disabled={!state.sftpHost.trim()}
            onClick={() => void handleFetchHostKey()}
          >
            获取主机公钥
          </Button>
        }
        hint={
          hostKeyInfo ? undefined : '推荐点击「获取主机公钥」通过 TOFU 捕获并核对服务端 SHA256 指纹，防范中间人攻击。'
        }
      >
        <TextArea
          rows={2}
          className="cs-mono"
          value={state.sftpHostKeys}
          onChange={(val) => {
            onChange({ sftpHostKeys: val });
            if (!val.trim() && hostKeyInfo) setHostKeyInfo(null);
          }}
          placeholder="点击右上角「获取主机公钥」自动捕获，或粘贴 ssh-ed25519 AAAA... / known_hosts 行"
        />
        {hostKeyInfo && (
          <Card
            style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
            bodyStyle={{ padding: '8px 10px', display: 'flex', flexDirection: 'column', gap: 4 }}
          >
            <Space spacing={6} wrap>
              <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
              <Tag size="small" color="grey" type="light" className="cs-mono">
                {hostKeyInfo.key_type}
              </Tag>
              <Text size="small" type="secondary" className="cs-mono">
                {hostKeyInfo.addr}
              </Text>
            </Space>
            <Text
              size="small"
              code
              copyable={{
                content: hostKeyInfo.fingerprint_sha256,
                onCopy: () => notify.success('已复制主机公钥指纹'),
              }}
              style={{ wordBreak: 'break-all' }}
            >
              SHA256 指纹：{hostKeyInfo.fingerprint_sha256}
            </Text>
          </Card>
        )}
      </AuthField>
    </AuthSection>
  );
}

function S3AuthSection({
  active,
  mode,
  state,
  proxyUrl,
  onChange,
  onVerifiedSummary,
}: DriverAuthPanelProps) {
  const isEdit = mode === 'edit';
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<S3VerifyResult | null>(null);
  const stateRef = useRef(state);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onVerifiedSummaryRef.current = onVerifiedSummary;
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
    onVerifiedSummaryRef.current?.('');
  };

  const handleVerify = async () => {
    const submitted = stateRef.current;
    const endpoint = submitted.s3Endpoint.trim();
    const bucket = submitted.s3Bucket.trim();
    const accessKeyId = submitted.s3AccessKeyId.trim();
    if (s3PresetFor(submitted.s3Provider).endpointRequired && !endpoint) {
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
    if (!submitted.s3SecretAccessKey) {
      notify.warning(
        isEdit
          ? '验证新存储桶连通性需填写 Secret Access Key（或保存后使用「测试连通性」）'
          : '请先填写 Secret Access Key',
      );
      return;
    }

    const payload: S3VerifyPayload = buildS3VerifyPayload(submitted, proxyUrl);
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const res = await api.verifyS3(payload);
      if (!isCurrent(gen)) return;
      setVerifyResult(res);
      if (res.valid) {
        onVerifiedSummaryRef.current?.(`${submitted.s3Provider} / ${res.bucket}`);
        notify.success(`存储桶连通正常：${res.bucket}${res.region ? ` (${res.region})` : ''}`);
      } else {
        notify.error('S3 存储桶连通性验证失败，请检查 Endpoint、Bucket 与密钥权限');
      }
    } catch (err) {
      if (isCurrent(gen)) notify.error(err instanceof Error ? err.message : '验证 S3 存储桶连通性失败');
    } finally {
      if (isCurrent(gen)) setVerifying(false);
    }
  };

  const s3Preset = s3PresetFor(state.s3Provider);
  const endpointRequired = s3Preset.endpointRequired;
  const s3UserAgentSuffix = state.s3UserAgentSuffix.trim();
  const s3ProviderOptions = S3_PROVIDER_PRESETS.map(({ value, label }) => ({ value, label }));
  if (!S3_PROVIDER_PRESETS.some((preset) => preset.value === state.s3Provider)) {
    s3ProviderOptions.push({ value: state.s3Provider, label: `${state.s3Provider}（保留原厂商）` });
  }

  return (
    <AuthSection>
      <AuthField
        label="厂商预设 (Provider)"
        extra={
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={verifying}
            onClick={() => void handleVerify()}
          >
            验证存储桶连通性
          </Button>
        }
        hint={
          <Text size="small" type={state.s3Provider === 'TencentCOS' ? 'warning' : 'tertiary'}>
            {s3Preset.note}
          </Text>
        }
      >
        <Select
          style={{ width: '100%' }}
          value={state.s3Provider}
          onChange={(val) => {
            const nextProvider = String(val ?? 'AWS');
            onChange(applyS3PresetPatch(nextProvider));
            clearVerify();
          }}
          optionList={s3ProviderOptions}
        />
      </AuthField>

      <div className="cs-grid-2">
        <AuthField label={`Endpoint URL${endpointRequired ? '' : '（可留空）'}`} required={endpointRequired}>
          <Input
            className="cs-mono"
            value={state.s3Endpoint}
            onChange={(val) => {
              onChange({ s3Endpoint: val });
              clearVerify();
            }}
            placeholder={s3Preset.endpointHint}
          />
        </AuthField>
        <AuthField label="Region（区域）">
          <Input
            className="cs-mono"
            value={state.s3Region}
            onChange={(val) => {
              onChange({ s3Region: val });
              clearVerify();
            }}
            placeholder={s3Preset.regionDefault}
          />
        </AuthField>
      </div>

      <div className="cs-grid-2">
        <AuthField label="存储桶名称 (Bucket)" required>
          <Input
            className="cs-mono"
            value={state.s3Bucket}
            onChange={(val) => {
              onChange({ s3Bucket: val });
              clearVerify();
            }}
            placeholder="例如：my-nas-backup"
          />
        </AuthField>
        <AuthField label="Access Key ID" required>
          <Input
            className="cs-mono"
            value={state.s3AccessKeyId}
            onChange={(val) => {
              onChange({ s3AccessKeyId: val });
              clearVerify();
            }}
            placeholder="AKIA... / 访问密钥 ID"
          />
        </AuthField>
      </div>

      <div className="cs-grid-2">
        <AuthField
          label={`Secret Access Key${isEdit ? '（留空不变）' : ''}`}
          required={!isEdit}
          extra={<SavedSecretTag show={isEdit && state.s3HasSecret}>已配置密钥</SavedSecretTag>}
        >
          <Input
            mode="password"
            className="cs-mono"
            value={state.s3SecretAccessKey}
            onChange={(val) => {
              onChange({ s3SecretAccessKey: val });
              clearVerify();
            }}
            placeholder={isEdit ? '留空保留原有 Secret Access Key' : '将加密保存'}
          />
        </AuthField>
        <AuthField
          label={`临时 Session Token（可选）${isEdit ? '（留空不变）' : ''}`}
          extra={<SavedSecretTag show={isEdit && state.s3HasSessionToken} />}
        >
          <Input
            mode="password"
            className="cs-mono"
            value={state.s3SessionToken}
            onChange={(val) => {
              onChange({ s3SessionToken: val });
              clearVerify();
            }}
            placeholder="仅 STS 临时凭证需要填写"
          />
        </AuthField>
      </div>

      {verifyResult && verifyResult.valid && (
        <VerifyResultCard
          result={{
            title: (
              <Space spacing={6}>
                <span>存储桶连通正常：{verifyResult.bucket}</span>
                {verifyResult.region && (
                  <Tag size="small" color="grey" type="light" className="cs-mono">
                    {verifyResult.region}
                  </Tag>
                )}
              </Space>
            ),
            badge: <Tag size="small" color="grey" type="light">已验证</Tag>,
            detail: verifyResult.endpoint ? `Endpoint: ${verifyResult.endpoint}` : undefined,
          }}
        />
      )}

      <Collapse>
        <Collapse.Panel header="S3 高级传输选项（寻址 / 列表 / ETag / HTTP/2 / 分片 / 存储）" itemKey="s3-adv">
          <AuthSection>
            <div className="cs-grid-2">
              <AuthField label="寻址风格 (force_path_style)">
                <Select
                  style={{ width: '100%' }}
                  value={state.s3ForcePathStyle}
                  onChange={(val) => {
                    onChange({ s3ForcePathStyle: String(val ?? '') });
                    clearVerify();
                  }}
                  optionList={[
                    { value: '', label: '自动（推荐）' },
                    { value: 'true', label: 'Path-Style（路径风格，如 MinIO）' },
                    { value: 'false', label: 'Virtual-Host（虚拟主机风格）' },
                  ]}
                />
              </AuthField>
              <AuthField label="分片上传大小 (chunk_size)">
                <Input
                  className="cs-mono"
                  value={state.s3ChunkSize}
                  onChange={(val) => onChange({ s3ChunkSize: val })}
                  placeholder="默认 8M（最小 5M）"
                />
              </AuthField>
            </div>
            <div className="cs-grid-2">
              <AuthField label="存储类型 (storage_class，可选)">
                <Input
                  className="cs-mono"
                  value={state.s3StorageClass}
                  onChange={(val) => onChange({ s3StorageClass: val })}
                  placeholder="如 STANDARD / STANDARD_IA / GLACIER"
                />
              </AuthField>
              <AuthField label="服务端加密 (SSE，可选)">
                <Input
                  className="cs-mono"
                  value={state.s3Sse}
                  onChange={(val) => onChange({ s3Sse: val })}
                  placeholder="如 AES256 / aws:kms"
                />
              </AuthField>
            </div>
            <div className="cs-grid-2">
              <AuthField label="对象列表版本 (list_version)">
                <Select
                  style={{ width: '100%' }}
                  value={state.s3ListVersion}
                  onChange={(val) => {
                    onChange({ s3ListVersion: String(val ?? 'auto') as S3ListVersionDefault });
                    clearVerify();
                  }}
                  optionList={[
                    { value: 'auto', label: '自动（按厂商预设）' },
                    { value: '1', label: 'V1（ListObjects）' },
                    { value: '2', label: 'V2（ListObjectsV2）' },
                  ]}
                />
              </AuthField>
              <AuthField label="ETag MD5 信任策略 (etag_md5)">
                <Select
                  style={{ width: '100%' }}
                  value={state.s3EtagMd5}
                  onChange={(val) => {
                    onChange({ s3EtagMd5: String(val ?? 'auto') as S3EtagMd5Default });
                    clearVerify();
                  }}
                  optionList={[
                    { value: 'auto', label: '自动（推荐）' },
                    { value: 'true', label: '信任（ETag 为 MD5）' },
                    { value: 'false', label: '不信任（忽略 ETag）' },
                  ]}
                />
              </AuthField>
            </div>
            <AuthField
              label="User-Agent 后缀（可选）"
              htmlFor="s3-user-agent-suffix"
              hint={
                <>
                  请在网关白名单中登记完整标识{' '}
                  <Text code size="small">opensync-s3/1.0{s3UserAgentSuffix && ` (${s3UserAgentSuffix})`}</Text>。
                </>
              }
            >
              <Input
                id="s3-user-agent-suffix"
                className="cs-mono"
                value={state.s3UserAgentSuffix}
                onChange={(value) => {
                  onChange({ s3UserAgentSuffix: value });
                  clearVerify();
                }}
                placeholder="仅限英文字母、数字、点、下划线和连字符"
              />
            </AuthField>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <Switch
                checked={state.s3DisableHttp2}
                onChange={(checked) => {
                  onChange({ s3DisableHttp2: checked });
                  clearVerify();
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
                  clearVerify();
                }}
                size="small"
              />
              <Text size="small">允许自签名 HTTPS 证书（方便局域网自建 MinIO / Ceph）</Text>
            </div>
          </AuthSection>
        </Collapse.Panel>
      </Collapse>
    </AuthSection>
  );
}

function DriverAuthPanelInner(props: DriverAuthPanelProps) {
  const {
    driver,
    mode,
    active,
    state,
    existingConfig,
    proxyUrl,
    onChange,
    onVerifiedSummary,
  } = props;
  const isEdit = mode === 'edit';
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  const onVerifiedSummaryRef = useRef(onVerifiedSummary);
  stateRef.current = state;
  onChangeRef.current = onChange;
  onVerifiedSummaryRef.current = onVerifiedSummary;
  const [pikpakVerifying, setPikpakVerifying] = useState(false);
  const { genRef, isCurrent } = useActiveVerifyGuard(active);

  useEffect(() => {
    if (!active) {
      setPikpakVerifying(false);
    }
  }, [active]);

  if (driver === 'wps') {
    return (
      <WPSAuthFields
        state={state.wps}
        onChange={(patch) => onChangeRef.current({ wps: { ...stateRef.current.wps, ...patch } })}
        isEdit={isEdit}
        maskedCookie={isEdit && Boolean(existingConfig?.cookie)}
        disabled={!active}
        onVerify={async (wpsState) => {
          const gen = genRef.current;
          const result = await api.verifyWPS({
            cookie: wpsState.cookie,
            mode: wpsState.mode,
            user_agent: wpsState.userAgent.trim() || undefined,
            proxy_url: proxyUrl.trim() || undefined,
          });
          if (!isCurrent(gen)) return result;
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
    const hasStoredToken = isEdit && Boolean(existingConfig?.access_token || existingConfig?.refresh_token);
    return (
      <XunleiAuthFields
        values={state.xunlei}
        onChange={(patch) => onChangeRef.current({ xunlei: { ...stateRef.current.xunlei, ...patch } })}
        isEdit={isEdit}
        hasStoredToken={hasStoredToken}
        disabled={!active}
        onVerify={async (payload) => {
          const gen = genRef.current;
          const submittedDeviceId = stateRef.current.xunlei.deviceId;
          const verifyPayload = { ...payload };
          for (const key of ['access_token', 'refresh_token', 'client_secret', 'captcha_token']) {
            if (verifyPayload[key] && isMaskedSecret(verifyPayload[key], { treatEmptyAsMasked: true })) {
              delete verifyPayload[key];
            }
          }
          if (!verifyPayload.access_token && !verifyPayload.refresh_token) {
            throw new Error(
              hasStoredToken
                ? '已保存的凭据已脱敏，验证时请填写新的 Refresh Token 或 Access Token'
                : '请填写迅雷云盘 Refresh Token 或 Access Token',
            );
          }
          const applyCredentials = (result: XunleiVerifyResult) => {
            if (!isCurrent(gen)) return;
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
          if (!isCurrent(gen)) return;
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
          const gen = genRef.current;
          const result = await api.verifyGuangYaPan({
            ...payload,
            proxy_url: proxyUrl.trim() || undefined,
          });
          if (!isCurrent(gen)) return;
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
              guangyapan: { ...latest, ...patch },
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
          const gen = ++genRef.current;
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
            if (!isCurrent(gen)) return;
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
                pikpak: { ...latest, ...patch },
              });
            }
            onVerifiedSummaryRef.current?.('PikPak 连接验证成功');
            notify.success('PikPak 连接验证成功');
          } catch (err) {
            if (isCurrent(gen)) {
              notify.error(err instanceof Error ? err.message : 'PikPak 连接验证失败');
            }
          } finally {
            if (isCurrent(gen)) {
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
        onChange={(patch) => onChangeRef.current({ intl: { ...stateRef.current.intl, ...patch } })}
        isEdit={isEdit}
        active={active}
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
        onChange={(patch) =>
          onChangeRef.current({ rcloneStorage: { ...stateRef.current.rcloneStorage, ...patch } })
        }
        isEdit={isEdit}
        existingConfig={existingConfig ?? {}}
        proxyUrl={proxyUrl}
        active={active}
      />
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

  if (driver === 'webdav') {
    const nutstore = state.wdVendor === 'nutstore';
    return (
      <AuthSection>
        <div className="cs-grid-2">
          <AuthField label="WebDAV 服务地址 (URL)" required={!nutstore}>
            <Input
              value={state.wdUrl}
              onChange={(val) => onChange({ wdUrl: val })}
              placeholder={nutstore ? NUTSTORE_DAV_URL : 'https://dav.example.com/remote.php/dav/files/user'}
            />
          </AuthField>
          <AuthField label="服务端类型 (Vendor)">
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
          </AuthField>
        </div>

        <div className="cs-grid-2">
          <AuthField label={nutstore ? '坚果云账号' : '用户名'} required={nutstore}>
            <Input
              value={state.wdUser}
              onChange={(val) => onChange({ wdUser: val })}
              placeholder={nutstore ? '坚果云账号邮箱' : 'WebDAV 登录账号'}
            />
          </AuthField>
          <AuthField
            label={`${nutstore ? '第三方应用密码' : '密码 / 应用专用密码'}${isEdit ? '（留空不变）' : ''}`}
            required={!isEdit && nutstore}
            extra={<SavedSecretTag show={isEdit && state.wdHasPass}>已配置密码</SavedSecretTag>}
          >
            <Input
              mode="password"
              value={state.wdPass}
              onChange={(val) => onChange({ wdPass: val })}
              placeholder={isEdit ? '留空保留原已加密密码' : '将加密保存'}
            />
          </AuthField>
        </div>

        {nutstore ? (
          <span style={AUTH_HINT_STYLE}>在坚果云网页版的账户信息 → 安全选项 → 第三方应用管理中生成应用密码。</span>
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
      </AuthSection>
    );
  }

  if (driver === 'quark') return <QuarkAuthSection {...props} />;
  if (driver === 'uc') return <UCAuthSection {...props} />;
  if (driver === 'pan123') return <Pan123AuthSection {...props} />;
  if (driver === 'huaweidrive') return <HuaweiDriveAuthSection {...props} />;
  if (driver === 'onedrive') return <OneDriveAuthSection {...props} />;
  if (driver === 'gdrive') return <GDriveAuthSection {...props} />;
  if (driver === 'sftp') return <SftpAuthSection {...props} />;
  if (driver === 's3') return <S3AuthSection {...props} />;

  if (driver === 'wopan') {
    return (
      <AuthSection>
        <AuthField
          label="Refresh Token"
          htmlFor="wopan-refresh-token"
          hint="登录 pan.wo.cn 后，在浏览器开发者工具的网络响应中查找 refresh_token。"
        >
          <Input
            id="wopan-refresh-token"
            mode="password"
            value={state.wopanRefreshToken}
            onChange={(wopanRefreshToken) => onChange({ wopanRefreshToken })}
            placeholder={state.wopanHasRefreshToken ? '已保存，留空保留' : '粘贴沃盘网页的 Refresh Token'}
          />
        </AuthField>
        <AuthField label="Access Token（可选）" htmlFor="wopan-access-token">
          <Input
            id="wopan-access-token"
            mode="password"
            value={state.wopanAccessToken}
            onChange={(wopanAccessToken) => onChange({ wopanAccessToken })}
            placeholder={state.wopanHasAccessToken ? '已保存，留空保留' : '仅使用此令牌时需要在到期后更新'}
          />
        </AuthField>
        <Collapse>
          <Collapse.Panel header="高级配置" itemKey="wopan-advanced">
            <div className="cs-grid-2">
              <AuthField label="根目录 ID" htmlFor="wopan-root-id">
                <Input
                  id="wopan-root-id"
                  value={state.wopanRootFolderId}
                  placeholder="默认 0"
                  onChange={(wopanRootFolderId) => onChange({ wopanRootFolderId })}
                />
              </AuthField>
              <AuthField label="家庭空间 ID" htmlFor="wopan-family-id">
                <Input
                  id="wopan-family-id"
                  value={state.wopanFamilyId}
                  placeholder="留空使用个人空间"
                  onChange={(wopanFamilyId) => onChange({ wopanFamilyId })}
                />
              </AuthField>
            </div>
            <AuthField label="User-Agent" htmlFor="wopan-user-agent">
              <Input
                id="wopan-user-agent"
                value={state.wopanUserAgent}
                placeholder="默认使用浏览器 User-Agent"
                onChange={(wopanUserAgent) => onChange({ wopanUserAgent })}
              />
            </AuthField>
          </Collapse.Panel>
        </Collapse>
      </AuthSection>
    );
  }

  if (driver === 'ctfile') {
    return (
      <AuthSection>
        <AuthField
          label="开放接口 Session"
          htmlFor="ctfile-session"
          hint="在城通网盘后台「开放接口登录密钥管理」中生成。"
        >
          <Input
            id="ctfile-session"
            mode="password"
            autoComplete="off"
            value={state.ctfileSession}
            onChange={(ctfileSession) => onChange({ ctfileSession })}
            placeholder={state.ctfileHasSession ? '留空保留已保存的 Session' : '粘贴开放接口 Session'}
          />
        </AuthField>
        <AuthField label="存储空间">
          <RadioGroup
            type="button"
            value={state.ctfileCloudType}
            onChange={(e) => onChange({ ctfileCloudType: e.target.value as 'public' | 'private' })}
          >
            <Radio value="public">公共空间</Radio>
            <Radio value="private">私有空间</Radio>
          </RadioGroup>
        </AuthField>
        <AuthField label="根目录 ID（可选）" htmlFor="ctfile-root">
          <Input
            id="ctfile-root"
            value={state.ctfileRootFolderId}
            onChange={(ctfileRootFolderId) => onChange({ ctfileRootFolderId })}
            placeholder="如 d123456，留空使用空间根目录"
          />
        </AuthField>
      </AuthSection>
    );
  }

  // SMB
  return (
    <AuthSection>
      <div className="cs-grid-2">
        <AuthField label="服务器地址 / IP (Host)" required>
          <Input
            value={state.smbHost}
            onChange={(val) => onChange({ smbHost: val })}
            placeholder="例如：192.168.1.100 或 nas.local"
          />
        </AuthField>
        <AuthField label="端口 (Port)">
          <Input
            className="cs-mono"
            value={state.smbPort}
            onChange={(val) => onChange({ smbPort: val })}
            placeholder="445"
          />
        </AuthField>
      </div>

      <div className="cs-grid-2">
        <AuthField label="用户名 (User)">
          <Input
            value={state.smbUser}
            onChange={(val) => onChange({ smbUser: val })}
            placeholder="SMB 登录账号（匿名共享可留空）"
          />
        </AuthField>
        <AuthField
          label={`密码${isEdit ? '（留空保持不变）' : ''}`}
          extra={<SavedSecretTag show={isEdit && state.smbHasPass}>已配置密码</SavedSecretTag>}
        >
          <Input
            mode="password"
            value={state.smbPass}
            onChange={(val) => onChange({ smbPass: val })}
            placeholder={isEdit ? '留空保留原已加密密码' : '将加密保存'}
          />
        </AuthField>
      </div>

      <div className="cs-grid-2">
        <AuthField label="工作组 / 域 (Domain)">
          <Input
            value={state.smbDomain}
            onChange={(val) => onChange({ smbDomain: val })}
            placeholder="WORKGROUP"
          />
        </AuthField>
        <AuthField label="SPN（可选，集群 / Kerberos）">
          <Input
            className="cs-mono"
            value={state.smbSpn}
            onChange={(val) => onChange({ smbSpn: val })}
            placeholder="可选，如 cifs/nas.corp.local"
          />
        </AuthField>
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

      <span style={AUTH_HINT_STYLE}>
        提示：配置同步任务时，远端路径的第一级目录对应 SMB 共享名称，例如{' '}
        <Text code size="small">/ShareName/Backup</Text>。
      </span>
    </AuthSection>
  );
}

export function DriverAuthPanel(props: DriverAuthPanelProps) {
  return (
    <Suspense
      fallback={
        <div style={{ padding: 24, display: 'flex', justifyContent: 'center' }}>
          <Spin />
        </div>
      }
    >
      <DriverAuthPanelInner key={props.driver} {...props} />
    </Suspense>
  );
}
