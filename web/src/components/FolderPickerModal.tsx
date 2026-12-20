import { useEffect, useMemo, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Breadcrumb,
  Button,
  Card,
  Input,
  InputGroup,
  List,
  Popover,
  SideSheet,
  Space,
  Spin,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconChevronLeft,
  IconChevronRight,
  IconCloud,
  IconFile,
  IconFolder,
  IconFolderOpen,
  IconHome,
  IconPlus,
  IconRefresh,
  IconSetting,
} from '@douyinfe/semi-icons';
import { api, type FolderEntry, type RemoteBrowseEntry, type SyncTaskItem } from '../lib/api';
import { isTrimAclPermissionError } from '../lib/aclDiagnosis';
import {
  findLocalPathConflict,
  formatLocalPathConflictMessage,
  type LocalPathConflict,
} from '../lib/cloudsync';
import { formatBytes } from '../lib/format';
import { describeRemoteError } from '../lib/remoteError';
import {
  hasPickSharedFileSupport,
  invokePickSharedFile,
  isInFnOSIframe,
  openFnOSAppSettings,
} from '../lib/fnosSdk';
import { notify } from '../lib/notify';
import { EmptyState, ListSkeleton } from './SemiFeedback';
import TrimAclHint from './TrimAclHint';

const { Text } = Typography;

const EMPTY_FOLDER_ENTRIES: FolderEntry[] = [];
const EMPTY_REMOTE_ENTRIES: RemoteBrowseEntry[] = [];

export interface FolderPickerModalProps {
  visible: boolean;
  mode: 'local' | 'remote';
  inline?: boolean;
  remoteId?: string;
  remoteName?: string;
  initialPath?: string;
  title?: string;
  existingTasks?: SyncTaskItem[];
  excludeTaskId?: string;
  onCancel?: () => void;
  onSelect: (path: string) => void;
}

function getParentLocalDir(p: string, roots: FolderEntry[]): string {
  const cleaned = p.replace(/\/+$/, '');
  if (!cleaned) return '';
  for (const root of roots) {
    if (root.path.replace(/\/+$/, '') === cleaned) {
      return '';
    }
  }
  const idx = cleaned.lastIndexOf('/');
  if (idx <= 0) return '';
  return cleaned.slice(0, idx);
}

function getParentRemoteRel(p: string): string {
  const cleaned = p.replace(/^\/+|\/+$/g, '');
  if (!cleaned) return '';
  const idx = cleaned.lastIndexOf('/');
  if (idx < 0) return '';
  return cleaned.slice(0, idx);
}

function normalizeRemotePath(raw: string): string {
  const cleaned = raw.trim().replace(/\\/g, '/').replace(/^\/+|\/+$/g, '');
  return cleaned ? `/${cleaned}` : '/';
}

function getDistinctDisplayPath(entry: Pick<FolderEntry, 'path' | 'display_path'>): string {
  const dp = entry.display_path?.trim() ?? '';
  return dp && dp !== entry.path ? dp : '';
}

function findMatchingLocalRoot(targetPath: string, roots: FolderEntry[]): FolderEntry | null {
  const target = targetPath.trim().replace(/\/+$/, '');
  if (!target) return null;
  let best: FolderEntry | null = null;
  let bestLen = -1;
  for (const root of roots) {
    const rootPath = root.path.replace(/\/+$/, '');
    if (target === rootPath || target.startsWith(`${rootPath}/`)) {
      if (rootPath.length > bestLen) {
        bestLen = rootPath.length;
        best = root;
      }
    }
  }
  return best;
}

function resolveFriendlyLocalPath(
  realPath: string,
  roots: FolderEntry[],
  currentEntries: FolderEntry[],
): string | null {
  const target = realPath.trim().replace(/\/+$/, '');
  if (!target) return null;

  for (const entry of currentEntries) {
    if (entry.path.replace(/\/+$/, '') === target) {
      const dp = getDistinctDisplayPath(entry);
      if (dp) return dp;
    }
  }

  const bestRoot = findMatchingLocalRoot(target, roots);
  if (!bestRoot) return null;
  const rootDisplay = getDistinctDisplayPath(bestRoot).replace(/\/+$/, '');
  if (!rootDisplay) return null;
  const rootPath = bestRoot.path.replace(/\/+$/, '');
  if (target === rootPath) return rootDisplay;
  return `${rootDisplay}${target.slice(rootPath.length)}`;
}

export default function FolderPickerModal({
  visible,
  mode,
  inline = false,
  remoteId,
  remoteName,
  initialPath,
  title,
  existingTasks,
  excludeTaskId,
  onCancel,
  onSelect,
}: FolderPickerModalProps) {
  const queryClient = useQueryClient();
  const [selectedPath, setSelectedPath] = useState('');
  const [browsePath, setBrowsePath] = useState('');
  const [newSubName, setNewSubName] = useState('');
  const [creatingSub, setCreatingSub] = useState(false);

  const sdkSupported = hasPickSharedFileSupport();
  const inIframe = isInFnOSIframe();

  // Always reset browse state when switching connection or picker mode (including inline mode).
  useEffect(() => {
    setBrowsePath('');
    setNewSubName('');
    setCreatingSub(false);
  }, [remoteId, mode]);

  // Sync selectedPath from initialPath when modal opens (do not stomp inline user navigation on keystroke).
  useEffect(() => {
    if (!visible || inline) return;
    setSelectedPath(
      mode === 'remote'
        ? normalizeRemotePath(initialPath || '/')
        : (initialPath || '').trim(),
    );
    setBrowsePath('');
    setNewSubName('');
    setCreatingSub(false);
  }, [visible, mode, initialPath, remoteId, inline]);

  useEffect(() => {
    if (!visible || !inline) return;
    setSelectedPath(
      mode === 'remote'
        ? normalizeRemotePath(initialPath || '/')
        : (initialPath || '').trim(),
    );
  }, [visible, inline, mode, remoteId, initialPath]);

  const {
    data: localFolderResp,
    isLoading: localLoading,
    isFetching: localFetching,
    error: localError,
    refetch: refetchLocal,
  } = useQuery({
    queryKey: ['folders', browsePath],
    queryFn: ({ signal }) => api.listFolders(browsePath, signal),
    enabled: visible && mode === 'local',
    staleTime: browsePath === '' ? 30_000 : 0,
  });

  const { data: localRootsResp, refetch: refetchLocalRoots } = useQuery({
    queryKey: ['folders', ''],
    queryFn: ({ signal }) => api.listFolders('', signal),
    enabled: visible && mode === 'local' && browsePath !== '',
    staleTime: 30_000,
  });

  const localRoots =
    browsePath === ''
      ? (localFolderResp?.entries ?? EMPTY_FOLDER_ENTRIES)
      : (localRootsResp?.entries ?? EMPTY_FOLDER_ENTRIES);

  const {
    data: remoteBrowseResp,
    isLoading: remoteLoading,
    isFetching: remoteFetching,
    error: remoteError,
    refetch: refetchRemote,
  } = useQuery({
    queryKey: ['remote-browse', remoteId ?? '', browsePath],
    queryFn: ({ signal }) => api.browseRemote(remoteId!, browsePath, signal),
    enabled: visible && mode === 'remote' && Boolean(remoteId),
    staleTime: 30_000,
    retry: false,
  });

  const localEntries = localFolderResp?.entries ?? EMPTY_FOLDER_ENTRIES;
  const remoteEntries = useMemo(() => {
    const raw = remoteBrowseResp?.entries ?? EMPTY_REMOTE_ENTRIES;
    return [...raw].sort((a, b) => {
      if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
  }, [remoteBrowseResp]);

  const localEntryConflicts = useMemo(() => {
    const map = new Map<string, LocalPathConflict>();
    if (mode !== 'local') return map;
    for (const entry of localEntries) {
      const conflict = findLocalPathConflict(
        entry.path,
        existingTasks,
        remoteId,
        excludeTaskId,
      );
      if (conflict) map.set(entry.path, conflict);
    }
    return map;
  }, [mode, localEntries, existingTasks, remoteId, excludeTaskId]);

  const isAtRoot =
    mode === 'local' ? browsePath === '' : browsePath.replace(/^\/+|\/+$/g, '') === '';

  const localBreadcrumbs = useMemo(() => {
    if (mode !== 'local' || !browsePath) return [];
    const matchedRoot = findMatchingLocalRoot(browsePath, localRoots);
    if (!matchedRoot) {
      return [{ label: browsePath, path: browsePath }];
    }
    const rootClean = matchedRoot.path.replace(/\/+$/, '');
    const rootLabel = getDistinctDisplayPath(matchedRoot) || rootClean;
    const crumbs: Array<{ label: string; path: string }> = [{ label: rootLabel, path: rootClean }];
    const suffix = browsePath.replace(/\/+$/, '').slice(rootClean.length).replace(/^\/+/, '');
    if (suffix) {
      let acc = rootClean;
      for (const seg of suffix.split('/').filter(Boolean)) {
        acc = `${acc}/${seg}`;
        crumbs.push({ label: seg, path: acc });
      }
    }
    return crumbs;
  }, [mode, browsePath, localRoots]);

  const remoteBreadcrumbs = useMemo(() => {
    if (mode !== 'remote') return [];
    const cleaned = browsePath.replace(/^\/+|\/+$/g, '');
    if (!cleaned) return [];
    const segs = cleaned.split('/').filter(Boolean);
    const crumbs: Array<{ label: string; path: string }> = [];
    let acc = '';
    for (const seg of segs) {
      acc = acc ? `${acc}/${seg}` : seg;
      crumbs.push({ label: seg, path: acc });
    }
    return crumbs;
  }, [mode, browsePath]);

  const selectedLocalFriendly = useMemo(() => {
    if (mode !== 'local' || !selectedPath) return null;
    return resolveFriendlyLocalPath(selectedPath, localRoots, localEntries);
  }, [mode, selectedPath, localRoots, localEntries]);

  const selectedLocalConflict = useMemo(() => {
    if (mode !== 'local' || !selectedPath.trim()) return null;
    return findLocalPathConflict(selectedPath, existingTasks, remoteId, excludeTaskId);
  }, [mode, selectedPath, existingTasks, remoteId, excludeTaskId]);

  const commitSelection = (nextPath: string) => {
    setSelectedPath(nextPath);
    if (inline) onSelect(nextPath);
  };

  const handlePickWithSdk = async () => {
    try {
      const picked = await invokePickSharedFile();
      if (picked) {
        commitSelection(picked);
        setBrowsePath('');
        await Promise.all([
          queryClient.invalidateQueries({ queryKey: ['folders'] }),
          queryClient.invalidateQueries({ queryKey: ['system-info'] }),
        ]);
        notify.success(`已授权并选择目录：${picked}`);
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '调用飞牛系统目录选择器失败');
    }
  };

  const handleOpenFnOSAppSettings = async () => {
    const ok = await openFnOSAppSettings();
    if (!ok) {
      notify.warning('未能唤起飞牛应用设置，请从桌面「应用中心 → OpenSync → 应用设置」手动授权目录');
    }
  };

  const handleApplyNewSubfolder = () => {
    const seg = newSubName.trim().replace(/^\/+|\/+$/g, '');
    if (!seg) {
      notify.warning('请输入新目录名称');
      return;
    }
    if (seg.includes('..') || seg.includes('\\')) {
      notify.warning('目录名称包含非法字符');
      return;
    }
    const base = browsePath.replace(/^\/+|\/+$/g, '');
    const combined = base ? `/${base}/${seg}` : `/${seg}`;
    commitSelection(combined);
    setNewSubName('');
    setCreatingSub(false);
    notify.info(`已设置目标路径 ${combined}（首次同步时将自动创建）`);
  };

  const handleConfirm = () => {
    if (mode === 'local') {
      const trimmed = selectedPath.trim();
      if (!trimmed) {
        notify.warning('请先选择一个本地授权目录');
        return;
      }
      const conflict = findLocalPathConflict(trimmed, existingTasks, remoteId, excludeTaskId);
      if (conflict) {
        notify.warning(formatLocalPathConflictMessage(conflict, trimmed));
        return;
      }
      onSelect(trimmed);
      return;
    }
    const normalized = normalizeRemotePath(selectedPath || '/');
    onSelect(normalized);
  };

  const resolvedTitle =
    title ||
    (mode === 'local'
      ? '选择本地 NAS 共享目录'
      : `选择云端目录${remoteName ? ` — ${remoteName}` : ''}`);

  const loading = mode === 'local' ? localLoading : remoteLoading;
  const fetching = mode === 'local' ? localFetching : remoteFetching;
  const error = mode === 'local' ? localError : remoteError;
  const localErrorMessage =
    mode === 'local' && localError
      ? localError instanceof Error
        ? localError.message
        : String(localError)
      : '';
  const isLocalPermissionErr =
    mode === 'local' && Boolean(localErrorMessage) && isTrimAclPermissionError(localErrorMessage);
  const isRemoteAuthErr =
    mode === 'remote' &&
    Boolean(remoteError) &&
    describeRemoteError(
      remoteError instanceof Error ? remoteError.message : String(remoteError),
    ).category === 'auth';
  const showEmptyLocalNoRoots =
    mode === 'local' && !loading && !error && localEntries.length === 0 && isAtRoot;

  const browserHeader = (
    <div
      style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between',
        gap: 8,
        flexWrap: 'wrap',
      }}
    >
      <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
        <Button
          size="small"
          theme="borderless"
          type="tertiary"
          disabled={isAtRoot}
          icon={<IconChevronLeft />}
          onClick={() => {
            if (mode === 'local') {
              const parent = getParentLocalDir(browsePath, localRoots);
              setBrowsePath(parent);
              if (parent) commitSelection(parent);
            } else {
              const parent = getParentRemoteRel(browsePath);
              setBrowsePath(parent);
              commitSelection(normalizeRemotePath(parent));
            }
          }}
        >
          上级
        </Button>

        <Breadcrumb compact={false} style={{ minWidth: 0, overflow: 'hidden' }}>
          <Breadcrumb.Item
            icon={<IconHome size="small" />}
            onClick={() => {
              setBrowsePath('');
              if (mode === 'remote') {
                commitSelection('/');
              }
            }}
          >
            {mode === 'local' ? '已授权根目录' : '根目录'}
          </Breadcrumb.Item>
          {(mode === 'local' ? localBreadcrumbs : remoteBreadcrumbs).map((crumb) => (
            <Breadcrumb.Item
              key={crumb.path}
              onClick={() => {
                setBrowsePath(crumb.path);
                commitSelection(
                  mode === 'remote' ? normalizeRemotePath(crumb.path) : crumb.path,
                );
              }}
            >
              {crumb.label}
            </Breadcrumb.Item>
          ))}
        </Breadcrumb>
      </div>

      <Space spacing={4} style={{ flexShrink: 0 }}>
        <Button
          size="small"
          theme="borderless"
          type="tertiary"
          icon={<IconRefresh />}
          loading={fetching}
          onClick={() => {
            if (mode === 'local') {
              if (browsePath !== '') {
                void refetchLocalRoots();
              }
              void refetchLocal();
            } else {
              void refetchRemote();
            }
          }}
          aria-label="刷新目录"
        />
        {(mode === 'remote' || Boolean(browsePath)) && (
          <Button
            size="small"
            theme="light"
            type="primary"
            onClick={() =>
              commitSelection(
                mode === 'remote' ? normalizeRemotePath(browsePath) : browsePath,
              )
            }
          >
            选定当前
          </Button>
        )}
      </Space>
    </div>
  );

  const body = (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        {/* Manual Path Input */}
        {!inline && (
          <div className="cs-field">
            <div className="cs-field-header">
              <label className="cs-field-label">
                {mode === 'local' ? '已选本地路径' : '目标远端路径（支持手动输入新目录）'}
              </label>
              {mode === 'local' && sdkSupported && !showEmptyLocalNoRoots && (
                <Button
                  size="small"
                  theme="light"
                  type="primary"
                  icon={<IconFolderOpen />}
                  onClick={() => void handlePickWithSdk()}
                >
                  通过飞牛系统选择目录
                </Button>
              )}
              {mode === 'remote' && (
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={<IconPlus />}
                  onClick={() => setCreatingSub((prev) => !prev)}
                >
                  指定新子目录
                </Button>
              )}
            </div>

            <Input
              value={selectedPath}
              onChange={setSelectedPath}
              prefix={mode === 'local' ? <IconFolder /> : <IconCloud />}
              placeholder={
                mode === 'local'
                  ? '从下方目录列表中点选，或输入已授权根目录下的子路径'
                  : '例如：/Backups/NAS（不存在的目录将在首次同步时自动创建）'
              }
              className="cs-mono"
              showClear
            />

            {mode === 'local' && selectedLocalFriendly && (
              <Text size="small" type="tertiary">
                显示路径：<Text size="small" strong>{selectedLocalFriendly}</Text>
              </Text>
            )}

            {mode === 'local' && selectedLocalConflict && (
              <Banner
                fullMode={false}
                type="warning"
                bordered
                closeIcon={null}
                description={formatLocalPathConflictMessage(selectedLocalConflict, selectedPath)}
              />
            )}

            {mode === 'remote' && creatingSub && (
              <Card
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                bodyStyle={{ padding: '8px 10px', display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}
              >
                <Text size="small" type="secondary" style={{ whiteSpace: 'nowrap' }}>
                  在 <Text code size="small">{normalizeRemotePath(browsePath)}</Text> 下：
                </Text>
                <InputGroup style={{ display: 'flex', flex: '1 1 180px', minWidth: 0 }}>
                  <Input
                    size="small"
                    value={newSubName}
                    onChange={setNewSubName}
                    onEnterPress={handleApplyNewSubfolder}
                    placeholder="输入新文件夹名称，如 NAS_Backup"
                    style={{ flex: 1 }}
                  />
                  <Button size="small" theme="solid" type="primary" onClick={handleApplyNewSubfolder}>
                    应用
                  </Button>
                </InputGroup>
              </Card>
            )}
          </div>
        )}

        {/* Directory Browser Box (Semi Card + List) */}
        <Card
          header={browserHeader}
          headerLine
          headerStyle={{ padding: '7px 10px', backgroundColor: 'var(--semi-color-fill-0)' }}
          bodyStyle={{ padding: 0 }}
        >
          <div
            style={{
              maxHeight: inline ? 240 : 'min(52vh, 520px)',
              minHeight: inline ? 140 : 168,
              overflowY: 'auto',
            }}
          >
            {mode === 'remote' && !remoteId ? (
              <EmptyState
                variant="noAccess"
                compact
                title="尚未建立云端连接"
                description="请先完成账号认证再浏览云端目录，也可直接在上方输入目标路径"
              />
            ) : loading ? (
              <ListSkeleton rows={5} withAvatar compact />
            ) : error ? (
              <EmptyState
                variant="failure"
                compact
                title={isRemoteAuthErr ? '云端凭据无效或已过期' : '目录读取失败'}
                description={
                  error instanceof Error
                    ? error.message
                    : '请检查网络、代理设置或云端连接凭据后重试'
                }
              >
                <Space spacing={8}>
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    icon={<IconRefresh />}
                    onClick={() => {
                      if (mode === 'local') void refetchLocal();
                      else void refetchRemote();
                    }}
                  >
                    重试
                  </Button>
                  {!isAtRoot && (
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      onClick={() => setBrowsePath('')}
                    >
                      返回根目录
                    </Button>
                  )}
                </Space>
              </EmptyState>
            ) : mode === 'local' ? (
              localEntries.length === 0 ? (
                isAtRoot ? (
                  <EmptyState
                    variant="noAccess"
                    compact
                    title="暂无已授权的本地共享目录"
                    description="请通过飞牛系统选择器授权共享目录，或前往「应用中心 → OpenSync → 应用设置」配置可访问文件夹"
                  >
                    {(sdkSupported || inIframe) && (
                      <Space spacing={8}>
                        {sdkSupported && (
                          <Button
                            size="small"
                            theme="solid"
                            type="primary"
                            icon={<IconFolderOpen />}
                            onClick={() => void handlePickWithSdk()}
                          >
                            通过飞牛系统选择目录
                          </Button>
                        )}
                        {inIframe && (
                          <Button
                            size="small"
                            theme="light"
                            type="tertiary"
                            icon={<IconSetting />}
                            onClick={() => void handleOpenFnOSAppSettings()}
                          >
                            打开飞牛应用设置
                          </Button>
                        )}
                      </Space>
                    )}
                  </EmptyState>
                ) : (
                  <EmptyState
                    variant="noContent"
                    compact
                    title="当前目录下无子文件夹"
                  />
                )
              ) : (
                <Spin spinning={fetching} size="small">
                  <List
                    size="small"
                    split
                    dataSource={localEntries}
                    renderItem={(entry) => {
                      const isSelected = selectedPath === entry.path;
                      const friendly = getDistinctDisplayPath(entry);
                      const primaryLabel = friendly || (entry.is_root ? entry.path : entry.name);
                      const entryConflict = localEntryConflicts.get(entry.path) ?? null;
                      const blocksSubtree =
                        entryConflict?.kind === 'duplicate' ||
                        entryConflict?.kind === 'subdir_of_synced_parent';
                      const conflictTagLabel =
                        entryConflict?.kind === 'duplicate'
                          ? '当前网盘已同步'
                          : entryConflict?.kind === 'subdir_of_synced_parent'
                            ? '父目录已同步'
                            : entryConflict?.kind === 'parent_of_synced_subdir'
                              ? '含已同步子目录'
                              : null;
                      return (
                        <List.Item
                          key={entry.path}
                          className="cs-folder-item"
                          onClick={(e) => {
                            if (e.detail >= 2) {
                              if (blocksSubtree) {
                                notify.warning(
                                  formatLocalPathConflictMessage(entryConflict!, entry.path),
                                );
                                return;
                              }
                              setBrowsePath(entry.path);
                              commitSelection(entry.path);
                            } else {
                              commitSelection(entry.path);
                            }
                          }}
                          style={{
                            padding: '8px 12px',
                            cursor: blocksSubtree ? 'not-allowed' : 'pointer',
                            opacity: blocksSubtree ? 0.62 : 1,
                            backgroundColor: isSelected
                              ? 'var(--semi-color-primary-light-default)'
                              : undefined,
                          }}
                          header={
                            <IconFolder
                              style={{
                                color: isSelected
                                  ? 'var(--semi-color-primary)'
                                  : 'var(--semi-color-text-2)',
                              }}
                            />
                          }
                          main={
                            <div style={{ display: 'flex', flexDirection: 'column', minWidth: 0, width: '100%' }}>
                              <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0 }}>
                                <Text
                                  strong={isSelected}
                                  className={friendly ? undefined : 'cs-mono'}
                                  ellipsis={{ showTooltip: true }}
                                  style={{
                                    minWidth: 0,
                                    flex: 1,
                                    color: isSelected ? 'var(--semi-color-primary)' : undefined,
                                  }}
                                >
                                  {primaryLabel}
                                </Text>
                                {conflictTagLabel && (
                                  <Tooltip
                                    content={formatLocalPathConflictMessage(
                                      entryConflict!,
                                      entry.path,
                                    )}
                                  >
                                    <Tag
                                      size="small"
                                      color={blocksSubtree ? 'amber' : 'grey'}
                                      type="light"
                                      style={{ flexShrink: 0 }}
                                    >
                                      {conflictTagLabel}
                                    </Tag>
                                  </Tooltip>
                                )}
                                {!entry.readable && (
                                  <Popover
                                    trigger="click"
                                    position="bottomRight"
                                    stopPropagation
                                    content={
                                      <div style={{ maxWidth: 'min(440px, calc(100vw - 32px))', padding: 8 }}>
                                        <TrimAclHint
                                          force
                                          localPath={entry.path}
                                          compact
                                        />
                                      </div>
                                    }
                                  >
                                    <Tag
                                      size="small"
                                      color="red"
                                      type="light"
                                      style={{ flexShrink: 0, cursor: 'pointer' }}
                                    >
                                      不可读 · 排查
                                    </Tag>
                                  </Popover>
                                )}
                              </div>
                              {friendly && (
                                <Text
                                  size="small"
                                  type="tertiary"
                                  className="cs-mono"
                                  ellipsis={{ showTooltip: true }}
                                  style={{ maxWidth: '100%' }}
                                >
                                  {entry.path}
                                </Text>
                              )}
                            </div>
                          }
                          extra={
                            <Button
                              size="small"
                              theme="borderless"
                              type="tertiary"
                              disabled={blocksSubtree}
                              icon={<IconChevronRight />}
                              iconPosition="right"
                              onClick={(e) => {
                                e.stopPropagation();
                                if (blocksSubtree) return;
                                setBrowsePath(entry.path);
                                commitSelection(entry.path);
                              }}
                            >
                              进入
                            </Button>
                          }
                        />
                      );
                    }}
                  />
                </Spin>
              )
            ) : remoteEntries.length === 0 ? (
              <EmptyState
                variant="noContent"
                compact
                title="当前云端目录为空"
              />
            ) : (
              <Spin spinning={fetching} size="small">
                <List
                  size="small"
                  split
                  dataSource={remoteEntries}
                  renderItem={(entry) => {
                    const normalized = normalizeRemotePath(entry.rel_path || entry.name);
                    const isSelected =
                      entry.is_dir && normalizeRemotePath(selectedPath) === normalized;
                    if (entry.is_dir) {
                      return (
                        <List.Item
                          key={entry.rel_path || entry.name}
                          className="cs-folder-item"
                          onClick={(e) => {
                            if (e.detail >= 2) {
                              const rel = (entry.rel_path || entry.name).replace(/^\/+/, '');
                              setBrowsePath(rel);
                              commitSelection(normalized);
                            } else {
                              commitSelection(normalized);
                            }
                          }}
                          style={{
                            padding: '8px 12px',
                            cursor: 'pointer',
                            backgroundColor: isSelected
                              ? 'var(--semi-color-primary-light-default)'
                              : undefined,
                          }}
                          header={
                            <IconFolder
                              style={{
                                color: isSelected
                                  ? 'var(--semi-color-primary)'
                                  : 'var(--semi-color-text-2)',
                              }}
                            />
                          }
                          main={
                            <Text
                              strong={isSelected}
                              className="cs-mono"
                              ellipsis={{ showTooltip: true }}
                              style={{
                                display: 'block',
                                maxWidth: '100%',
                                color: isSelected ? 'var(--semi-color-primary)' : undefined,
                              }}
                            >
                              {entry.name}
                            </Text>
                          }
                          extra={
                            <Button
                              size="small"
                              theme="borderless"
                              type="tertiary"
                              icon={<IconChevronRight />}
                              iconPosition="right"
                              onClick={(e) => {
                                e.stopPropagation();
                                const rel = (entry.rel_path || entry.name).replace(/^\/+/, '');
                                setBrowsePath(rel);
                                commitSelection(normalized);
                              }}
                            >
                              进入
                            </Button>
                          }
                        />
                      );
                    }

                    return (
                      <List.Item
                        key={entry.rel_path || entry.name}
                        className="cs-folder-item"
                        style={{ padding: '7px 12px', opacity: 0.62 }}
                        header={<IconFile style={{ color: 'var(--semi-color-text-3)' }} />}
                        main={
                          <Text
                            type="secondary"
                            className="cs-mono"
                            ellipsis={{ showTooltip: true }}
                            style={{ display: 'block', maxWidth: '100%' }}
                          >
                            {entry.name}
                          </Text>
                        }
                        extra={
                          <Text size="small" type="tertiary" className="cs-mono">
                            {formatBytes(entry.size)}
                          </Text>
                        }
                      />
                    );
                  }}
                />
              </Spin>
            )}
          </div>
        </Card>

        {isLocalPermissionErr && (
          <TrimAclHint
            error={localErrorMessage}
            localPath={browsePath || selectedPath}
            compact
          />
        )}

        <Text size="small" type="tertiary">
          单击选中目录，双击进入子目录。
        </Text>
      </div>
  );

  if (inline) {
    return <div className="cs-folder-picker-inline">{body}</div>;
  }

  return (
    <SideSheet
      visible={visible}
      title={resolvedTitle}
      placement="right"
      width="min(760px, 100vw)"
      className="cs-app-drawer"
      zIndex={1006}
      onCancel={onCancel}
      bodyStyle={{ paddingTop: 10 }}
      footer={
        <div className="cs-modal-footer">
          <Text size="small" type="tertiary">
            {mode === 'local'
              ? '仅可选择已授权的本地共享目录'
              : '支持输入不存在的新目录，首次同步时自动创建'}
          </Text>
          <Space spacing={8}>
            <Button theme="borderless" type="tertiary" onClick={onCancel}>
              取消
            </Button>
            <Button
              theme="solid"
              type="primary"
              disabled={mode === 'local' && Boolean(selectedLocalConflict)}
              onClick={handleConfirm}
            >
              选择此目录
            </Button>
          </Space>
        </div>
      }
    >
      {body}
    </SideSheet>
  );
}
