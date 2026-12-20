import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react';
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
  Tag,
  TagInput,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCloud,
  IconFolder,
  IconLink,
  IconLock,
  IconSetting,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type RemoteItem,
  type SyncTaskItem,
} from '../../lib/api';
import {
  FILE_TYPE_GROUPS,
  PERSONAL_VAULT_FOLDERS,
  SYNOLOGY_MODE_LABELS,
  composeIgnoreRules,
  findLocalPathConflict,
  formatLocalPathConflictMessage,
  formatSpeedLimitHint,
} from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DEFAULT_NEW_TASK_MODE,
  DELETE_POLICY_LABELS,
  DRIVER_META,
  MAX_CONNECTION_QPS,
  MIRROR_LOCAL_DELETE_OPTIONS,
  defaultConnectionPollingIntervalSec,
  getQpsHintForDriver,
  isMirrorMode,
  type DriverKey,
  type SyncModeKey,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { usePersonalVaultFilter } from '../../lib/usePersonalVaultFilter';
import { useViewport } from '../../lib/useViewport';
import FileCategoryCheckboxes from '../FileCategoryCheckboxes';
import MirrorModeNotice from '../MirrorModeNotice';
import { CapabilityRecommendations } from '../ProviderCapabilities';
import ProviderIcon from '../ProviderIcon';
import {
  BACKUP_POLICY,
  TaskFilterTester,
  TaskPolicyExamples,
  TaskPrecheckResult,
  TaskStartOptions,
  useTaskPrecheck,
} from '../TaskCreationOptions';
import CapabilityComparison from './CapabilityComparison';
import ProviderPickerWall from './ProviderPickerWall';
import {
  DriverAuthPanel,
  createDefaultDriverAuthState,
  validateAndBuildDriverConfig,
  type DriverAuthState,
} from './providers/DriverAuthHost';
import {
  AUTH_FIELD_HEADER_STYLE,
  AUTH_FIELD_STYLE,
  AUTH_HINT_STYLE,
  AUTH_LABEL_STYLE,
  AUTH_SECTION_STYLE,
} from './shared/AuthFormPrimitives';

const DecryptDocSheet = lazy(() => import('../modals/DecryptDocSheet'));
const FolderPickerModal = lazy(() => import('../FolderPickerModal'));

const { Text } = Typography;

const WIZARD_STEP_TITLES = ['选择云提供商', '账号认证', '任务设置', '确认摘要'] as const;
const DEFAULT_EXCLUDED_TYPES = ['temp', 'code'] as const;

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

function getDefaultProxyForDriver(drv: DriverKey): string {
  return isDirectByDefaultDriver(drv) ? 'direct' : '';
}

function normalizeRemotePathInput(raw: string): string {
  const cleaned = raw.trim().replace(/\\/g, '/').replace(/^\/+|\/+$/g, '');
  return cleaned ? `/${cleaned}` : '/';
}

function isDefaultExcludedTypes(types: string[]): boolean {
  return (
    types.length === DEFAULT_EXCLUDED_TYPES.length &&
    DEFAULT_EXCLUDED_TYPES.every((item) => types.includes(item))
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

  // Step 2 encryption (rclone crypt), compression & NFC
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
  const [excludedTypes, setExcludedTypes] = useState<string[]>([...DEFAULT_EXCLUDED_TYPES]);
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

  // Defer local root enumeration until Step 2 so Step 0/1 avoid unnecessary NAS scans.
  const { data: localRootsResp } = useQuery({
    queryKey: ['folders', ''],
    queryFn: () => api.listFolders(''),
    enabled: visible && step >= 2,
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
    setDecryptDocOpen(false);
    setCompressionEnabled(false);
    setCompressionMode('gzip');
    setCompressionLevel(0);
    setNormalizeNFC(false);

    setAdvOpen(false);
    setMaxFileSizeMB(0);
    setExcludedTypes([...DEFAULT_EXCLUDED_TYPES]);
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
    visible && step >= 2 && !cryptEnabled ? draftRemote : null,
    remotePath,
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
    ...filterOptions,
    remote_id: draftRemote?.id ?? '',
    local_path: localPath.trim(),
    remote_path: normalizeRemotePathInput(remotePath),
    mode: syncMode,
  }, visible && step === 3 && Boolean(draftRemote));
  const precheckReady = Boolean(
    precheck.data &&
      !precheck.error &&
      !precheck.isFetching &&
      !precheck.data.remote_path_issues?.some((issue) => issue.severity === 'blocked'),
  );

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
        conflict_policy:
          syncMode === 'mirror_download'
            ? 'remote_wins'
            : syncMode === 'mirror_upload'
              ? 'local_wins'
              : conflictPolicy,
        delete_policy:
          syncMode === 'mirror_download'
            ? mirrorDeletePolicy
            : syncMode === 'mirror_upload'
              ? 'propagate'
              : deletePolicy,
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
    if (!isDefaultExcludedTypes(excludedTypes) || excludedCategories.length > 0) n += 1;
    if (customExtensions.length > 0 || rawIgnoreText.trim()) n += 1;
    if (deleteGuardDisabled) n += 1;
    if (!deleteGuardDisabled && massDeleteThresholdPct !== 50) n += 1;
    if (pollingIntervalSec !== defaultPollingIntervalSec) n += 1;
    if (bwUpKbps > 0 || bwDownKbps > 0) n += 1;
    return n;
  }, [
    maxFileSizeMB,
    excludedTypes,
    excludedCategories,
    customExtensions,
    rawIgnoreText,
    deleteGuardDisabled,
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
                {driverSelected && <CapabilityComparison driver={driver} />}
                <ProviderPickerWall
                  compact
                  selectedDriver={driverSelected ? driver : null}
                  onSelectDriver={handleSelectDriver}
                />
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

                <div style={AUTH_FIELD_STYLE}>
                  <label style={AUTH_LABEL_STYLE}>连接名称 *</label>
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
                    <div style={AUTH_SECTION_STYLE}>
                      <div style={AUTH_FIELD_STYLE}>
                        <label style={AUTH_LABEL_STYLE}>代理模式</label>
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
                            className="cs-mono"
                            style={{ marginTop: 6 }}
                          />
                        )}
                      </div>

                      <div style={AUTH_FIELD_STYLE}>
                        <label style={AUTH_LABEL_STYLE}>API 请求限频（QPS）</label>
                        <InputNumber
                          style={{ width: '100%', maxWidth: 220 }}
                          min={0}
                          max={MAX_CONNECTION_QPS}
                          step={nutstore ? 0.1 : 0.5}
                          value={rateLimitQps}
                          onChange={(val) => setRateLimitQps(Number(val) || 0)}
                        />
                        <span style={AUTH_HINT_STYLE}>{getQpsHintForDriver(driver, authState.wdVendor)}</span>
                      </div>
                    </div>
                  </Collapse.Panel>
                </Collapse>
              </>
            )}

            {/* Step 2: Task Settings */}
            {step === 2 && (
              <>
                <div style={AUTH_FIELD_STYLE}>
                  <label style={AUTH_LABEL_STYLE}>连接名称 *</label>
                  <Input value={connName} onChange={setConnName} maxLength={48} />
                </div>

                <Row gutter={[12, 12]}>
                  <Col xs={24} sm={12}>
                    <div style={AUTH_FIELD_STYLE}>
                      <label style={AUTH_LABEL_STYLE}>
                        {syncMode === 'mirror_download' ? '目标目录' : '源目录'}（NAS 已授权目录）*
                      </label>
                      <InputGroup style={{ display: 'flex', width: '100%' }}>
                        <Input
                          value={localPath}
                          onChange={(val) => {
                            localPathEditedRef.current = true;
                            setLocalPath(val);
                          }}
                          prefix={<IconFolder />}
                          placeholder="/"
                          className="cs-mono"
                          style={{ flex: 1 }}
                        />
                        <Button theme="light" type="tertiary" onClick={() => setPickerMode('local')}>
                          浏览
                        </Button>
                      </InputGroup>
                    </div>
                  </Col>
                  <Col xs={24} sm={12}>
                    <div style={AUTH_FIELD_STYLE}>
                      <label style={AUTH_LABEL_STYLE}>
                        {syncMode === 'mirror_upload'
                          ? '目标目录'
                          : syncMode === 'mirror_download'
                            ? '源目录'
                            : '远程路径'}（云端目录）*
                      </label>
                      <InputGroup style={{ display: 'flex', width: '100%' }}>
                        <Input
                          value={remotePath}
                          onChange={setRemotePath}
                          prefix={<IconCloud />}
                          placeholder="/"
                          className="cs-mono"
                          style={{ flex: 1 }}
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

                {vaultFilter.unknown && (
                  <Text type="tertiary">未能识别 OneDrive 类型，可在文件过滤中手动排除个人保管库。</Text>
                )}
                {vaultFilter.available && (
                  <Checkbox
                    checked={excludePersonalVault}
                    onChange={(e) => setExcludePersonalVault(Boolean(e.target.checked))}
                  >
                    跳过个人保管库（按根目录名称匹配：{PERSONAL_VAULT_FOLDERS.join('、')}）
                  </Checkbox>
                )}

                {!mirrorMode && (
                  <CapabilityRecommendations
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
                  />
                )}
                <CapabilityComparison
                  driver={driver}
                  current={draftRemote}
                  crypt={cryptEnabled}
                  compression={compressionEnabled}
                />

                {/* Sync Direction */}
                <div style={AUTH_FIELD_STYLE}>
                  <label style={AUTH_LABEL_STYLE}>同步方向 *</label>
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

                <div>
                  <Button
                    size="small"
                    onClick={() => {
                      setSyncMode(BACKUP_POLICY.mode);
                      setDeletePolicy(BACKUP_POLICY.delete_policy);
                      setConflictPolicy(BACKUP_POLICY.conflict_policy);
                    }}
                  >
                    使用安全备份预设
                  </Button>
                </div>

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
                  <div style={AUTH_FIELD_STYLE}>
                    <label style={AUTH_LABEL_STYLE}>多余文件处理方式</label>
                    <Select
                      value={mirrorDeletePolicy}
                      onChange={(value) => setMirrorDeletePolicy(String(value ?? 'trash_local'))}
                      optionList={MIRROR_LOCAL_DELETE_OPTIONS}
                      style={{ width: '100%' }}
                    />
                  </div>
                )}
                {!mirrorMode && (
                  <div className="cs-grid-2">
                    <div style={AUTH_FIELD_STYLE}>
                      <label style={AUTH_LABEL_STYLE}>删除策略</label>
                      <Select
                        value={deletePolicy}
                        onChange={(v) => setDeletePolicy(String(v ?? 'propagate'))}
                        style={{ width: '100%' }}
                        optionList={[
                          ...(syncMode === 'upload_only'
                            ? []
                            : [{ value: 'trash_local', label: '移入本地回收站 (.opensync_trash)' }]),
                          { value: 'ignore_delete', label: '忽略删除操作（保留副本）' },
                          { value: 'propagate', label: '同步传播删除' },
                        ]}
                      />
                    </div>
                    <div style={AUTH_FIELD_STYLE}>
                      <label style={AUTH_LABEL_STYLE}>冲突处理策略</label>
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
                  </div>
                )}
                {syncMode === 'upload_only' && deletePolicy === 'propagate' && (
                  <Banner
                    type="warning"
                    fullMode={false}
                    closeIcon={null}
                    description="删除 NAS 文件会同步删除云端副本。"
                  />
                )}

                {/* Client-side Data Encryption (rclone crypt) */}
                <Card
                  style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                  bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
                >
                  <div style={AUTH_FIELD_HEADER_STYLE}>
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
                        <div style={AUTH_FIELD_STYLE}>
                          <label style={AUTH_LABEL_STYLE}>加密密码 (password) *</label>
                          <Input
                            mode="password"
                            value={cryptPassword}
                            onChange={setCryptPassword}
                            placeholder="强口令，用于加密文件数据"
                          />
                        </div>
                        <div style={AUTH_FIELD_STYLE}>
                          <label style={AUTH_LABEL_STYLE}>盐值密码 (password2，推荐)</label>
                          <Input
                            mode="password"
                            value={cryptPassword2}
                            onChange={setCryptPassword2}
                            placeholder="可选盐值，增强加密安全性"
                          />
                        </div>
                      </div>

                      <div className="cs-grid-2">
                        <div style={AUTH_FIELD_STYLE}>
                          <label style={AUTH_LABEL_STYLE}>文件名加密模式</label>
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
                        <div style={AUTH_FIELD_STYLE}>
                          <label style={AUTH_LABEL_STYLE}>目录名加密 (directory_name_encryption)</label>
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
                  <div style={AUTH_FIELD_HEADER_STYLE}>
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
                      <div style={AUTH_FIELD_STYLE}>
                        <label style={AUTH_LABEL_STYLE}>压缩算法</label>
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
                      <div style={AUTH_FIELD_STYLE}>
                        <label style={AUTH_LABEL_STYLE}>压缩级别（0=默认）</label>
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
                  <div style={AUTH_FIELD_HEADER_STYLE}>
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
                        key:
                          syncMode === 'mirror_upload'
                            ? '目标目录（云盘）'
                            : syncMode === 'mirror_download'
                              ? '源目录（云盘）'
                              : '远程路径',
                        value: (
                          <span className="cs-mono">
                            {normalizeRemotePathInput(remotePath)}
                          </span>
                        ),
                      },
                      { key: '同步方向', value: SYNOLOGY_MODE_LABELS[syncMode].label },
                      {
                        key: '删除策略',
                        value:
                          syncMode === 'mirror_upload'
                            ? '清理云端多余项'
                            : syncMode === 'mirror_download'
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
                        key: '文件名规范化',
                        value: normalizeNFC ? '已启用 (NFD → NFC)' : '未启用',
                      },
                      {
                        key: '文件过滤',
                        value: `排除 ${excludedTypes.length + excludedCategories.length} 类文件 · 共 ${composedIgnoreRules.length} 条忽略规则 · 最大文件 ${maxFileSizeMB > 0 ? `${maxFileSizeMB} MB` : '无限制'}`,
                      },
                      {
                        key: '保护与限速',
                        value: `删除保护${deleteGuardDisabled ? '已关闭' : `已开启（熔断阈值 ${massDeleteThresholdPct}%）`} · 处理周期 ${pollingIntervalSec}s · 上传 ${formatSpeedLimitHint(bwUpKbps)} / 下载 ${formatSpeedLimitHint(bwDownKbps)}`,
                      },
                    ]}
                  />
                </Card>

                <TaskPolicyExamples
                  mode={syncMode}
                  deletion={syncMode === 'mirror_download' ? mirrorDeletePolicy : deletePolicy}
                  conflict={conflictPolicy}
                />
                <TaskPrecheckResult query={precheck} />
                <TaskStartOptions value={startMode} onChange={setStartMode} />
              </>
            )}
          </div>
        </Spin>
      </SideSheet>

      {decryptDocOpen && (
        <Suspense fallback={null}>
          <DecryptDocSheet
            visible={decryptDocOpen}
            zIndex={1004}
            onClose={() => setDecryptDocOpen(false)}
          />
        </Suspense>
      )}

      {/* Advanced Settings Nested Drawer (conditionally mounted to avoid eager queries) */}
      {advOpen && (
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
            <div style={AUTH_FIELD_STYLE}>
              <label style={AUTH_LABEL_STYLE}>按文件类别排除</label>
              <FileCategoryCheckboxes
                value={excludedCategories}
                onChange={setExcludedCategories}
                enabled={visible && advOpen}
              />
            </div>

            {/* File Type Filter Groups */}
            <div style={AUTH_FIELD_STYLE}>
              <label style={AUTH_LABEL_STYLE}>排除系统与缓存文件</label>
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
            <div style={AUTH_FIELD_STYLE}>
              <label style={AUTH_LABEL_STYLE}>自定义扩展名或文件名排除（回车添加）</label>
              <TagInput
                value={customExtensions}
                onChange={setCustomExtensions}
                placeholder="例如：*.log、*.bak、cache/"
                addOnBlur
                showClear
              />
            </div>

            {/* Raw Ignore Patterns */}
            <div style={AUTH_FIELD_STYLE}>
              <label style={AUTH_LABEL_STYLE}>自定义忽略规则（gitignore 语法，每行一条）</label>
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
            <div style={AUTH_FIELD_STYLE}>
              <div style={AUTH_FIELD_HEADER_STYLE}>
                <label style={AUTH_LABEL_STYLE}>删除保护总开关</label>
                <Switch
                  size="small"
                  checked={!deleteGuardDisabled}
                  onChange={(checked) => setDeleteGuardDisabled(!checked)}
                />
              </div>
              <span style={AUTH_HINT_STYLE}>
                {deleteGuardDisabled
                  ? '已关闭：批量删除熔断、整目录删除保护、首次镜像删除/覆盖确认等全部停用，删除与覆盖会直接执行。'
                  : '开启：统一启用批量删除熔断、整目录删除保护、首次镜像删除/覆盖确认等全部保护。'}
              </span>
            </div>

            <div className="cs-grid-2">
              <div style={AUTH_FIELD_STYLE}>
                <div style={AUTH_FIELD_HEADER_STYLE}>
                  <label style={AUTH_LABEL_STYLE}>大量删除熔断阈值</label>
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
                <span style={AUTH_HINT_STYLE}>单次计划删除比例超过阈值时自动暂停等待人工确认</span>
              </div>

              <div style={AUTH_FIELD_STYLE}>
                <label style={AUTH_LABEL_STYLE}>连接处理周期（秒）</label>
                <InputNumber
                  style={{ width: '100%' }}
                  min={10}
                  max={86400}
                  step={10}
                  value={pollingIntervalSec}
                  onChange={(v) => setCustomPollingIntervalSec(Number(v) ? Math.max(10, Number(v)) : undefined)}
                />
                <span style={AUTH_HINT_STYLE}>
                  所有同步任务默认按该周期检测云端变化；任务级覆盖可在任务「高级设置」中调整。
                </span>
              </div>
            </div>

            {/* Connection Bandwidth Limits */}
            <div className="cs-grid-2">
              <div style={AUTH_FIELD_STYLE}>
                <div style={AUTH_FIELD_HEADER_STYLE}>
                  <label style={AUTH_LABEL_STYLE}>连接上传限速（KB/s）</label>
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

              <div style={AUTH_FIELD_STYLE}>
                <div style={AUTH_FIELD_HEADER_STYLE}>
                  <label style={AUTH_LABEL_STYLE}>连接下载限速（KB/s）</label>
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
      )}

      {/* Local / Remote Folder Picker Sub-Modal */}
      {pickerMode !== null && (
        <Suspense fallback={null}>
          <FolderPickerModal
            visible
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
        </Suspense>
      )}
    </>
  );
}
