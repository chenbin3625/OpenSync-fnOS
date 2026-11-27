import { useEffect, useMemo, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Breadcrumb,
  Button,
  Empty,
  Input,
  Modal,
  Space,
  Spin,
  Tag,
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
import { api, type FolderEntry } from '../lib/api';
import { formatBytes } from '../lib/format';
import {
  hasPickSharedFileSupport,
  invokePickSharedFile,
  isInFnOSIframe,
  openFnOSAppSettings,
} from '../lib/fnosSdk';
import { notify } from '../lib/notify';

const { Text } = Typography;

const MONO_FONT =
  "ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, 'Liberation Mono', monospace";

export interface FolderPickerModalProps {
  visible: boolean;
  mode: 'local' | 'remote';
  remoteId?: string;
  remoteName?: string;
  initialPath?: string;
  title?: string;
  onCancel: () => void;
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

function isAuthExpiredMessage(err: unknown): boolean {
  const msg = (err instanceof Error ? err.message : String(err ?? '')).toLowerCase();
  return (
    msg.includes('auth_expired') ||
    msg.includes('expired') ||
    msg.includes('401') ||
    msg.includes('unauthorized') ||
    msg.includes('过期') ||
    msg.includes('凭据') ||
    msg.includes('重新授权') ||
    msg.includes('cookie')
  );
}

export default function FolderPickerModal({
  visible,
  mode,
  remoteId,
  remoteName,
  initialPath,
  title,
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

  useEffect(() => {
    if (!visible) return;
    if (mode === 'remote') {
      setSelectedPath(normalizeRemotePath(initialPath || '/'));
      setBrowsePath('');
    } else {
      setSelectedPath((initialPath || '').trim());
      setBrowsePath('');
    }
    setNewSubName('');
    setCreatingSub(false);
  }, [visible, mode, initialPath, remoteId]);

  const { data: localRootsResp, refetch: refetchLocalRoots } = useQuery({
    queryKey: ['folders', ''],
    queryFn: () => api.listFolders(''),
    enabled: visible && mode === 'local',
    staleTime: 30_000,
  });
  const localRoots = localRootsResp?.entries ?? [];

  const {
    data: localFolderResp,
    isLoading: localLoading,
    isFetching: localFetching,
    error: localError,
    refetch: refetchLocal,
  } = useQuery({
    queryKey: ['folders', browsePath],
    queryFn: () => api.listFolders(browsePath),
    enabled: visible && mode === 'local',
  });

  const {
    data: remoteBrowseResp,
    isLoading: remoteLoading,
    isFetching: remoteFetching,
    error: remoteError,
    refetch: refetchRemote,
  } = useQuery({
    queryKey: ['remote-browse', remoteId ?? '', browsePath],
    queryFn: () => api.browseRemote(remoteId!, browsePath),
    enabled: visible && mode === 'remote' && Boolean(remoteId),
    retry: false,
  });

  const localEntries = localFolderResp?.entries ?? [];
  const remoteEntries = useMemo(() => {
    const raw = remoteBrowseResp?.entries ?? [];
    return [...raw].sort((a, b) => {
      if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
  }, [remoteBrowseResp]);

  const isAtRoot = mode === 'local' ? browsePath === '' : browsePath.replace(/^\/+|\/+$/g, '') === '';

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

  const handlePickWithSdk = async () => {
    try {
      const picked = await invokePickSharedFile();
      if (picked) {
        setSelectedPath(picked);
        setBrowsePath('');
        await refetchLocalRoots();
        await refetchLocal();
        queryClient.invalidateQueries({ queryKey: ['folders'] });
        queryClient.invalidateQueries({ queryKey: ['system-info'] });
        notify.success(`已授权并选择目录：${picked}`);
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '调用飞牛系统目录选择器失败');
    }
  };

  const handleOpenFnOSAppSettings = async () => {
    const ok = await openFnOSAppSettings();
    if (!ok) {
      notify.warning('未能唤起飞牛应用设置，请从桌面「应用中心 → 云盘同步 → 应用设置」手动授权目录');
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
    setSelectedPath(combined);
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
  const isRemoteAuthErr = mode === 'remote' && Boolean(remoteError) && isAuthExpiredMessage(remoteError);

  return (
    <Modal
      visible={visible}
      title={resolvedTitle}
      width="min(580px, 94vw)"
      centered
      zIndex={1060}
      onCancel={onCancel}
      onOk={handleConfirm}
      okText="选择此目录"
      cancelText="取消"
      bodyStyle={{ paddingTop: 10 }}
    >
      <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        {/* Manual Path Input */}
        <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
            <Text size="small" strong>
              {mode === 'local' ? '已选本地路径' : '目标远端路径（支持手动输入新目录）'}
            </Text>
            {mode === 'local' && sdkSupported && (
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
            style={{ fontFamily: MONO_FONT }}
            showClear
          />

          {mode === 'local' && selectedLocalFriendly && (
            <Text size="small" type="tertiary">
              显示路径：<Text size="small" strong>{selectedLocalFriendly}</Text>
            </Text>
          )}

          {mode === 'remote' && creatingSub && (
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                gap: 8,
                padding: '8px 10px',
                borderRadius: 6,
                border: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-fill-0)',
              }}
            >
              <Text size="small" type="secondary" style={{ whiteSpace: 'nowrap' }}>
                在 <span style={{ fontFamily: MONO_FONT }}>{normalizeRemotePath(browsePath)}</span> 下：
              </Text>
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
            </div>
          )}
        </div>

        {/* Directory Browser Box */}
        <div
          style={{
            border: '1px solid var(--semi-color-border)',
            borderRadius: 6,
            backgroundColor: 'var(--semi-color-bg-1)',
            overflow: 'hidden',
          }}
        >
          {/* Toolbar + Breadcrumbs */}
          <div
            style={{
              padding: '7px 10px',
              borderBottom: '1px solid var(--semi-color-border)',
              backgroundColor: 'var(--semi-color-fill-0)',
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
                    if (parent) setSelectedPath(parent);
                  } else {
                    const parent = getParentRemoteRel(browsePath);
                    setBrowsePath(parent);
                    setSelectedPath(normalizeRemotePath(parent));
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
                      setSelectedPath('/');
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
                      setSelectedPath(mode === 'remote' ? normalizeRemotePath(crumb.path) : crumb.path);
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
                    void refetchLocalRoots();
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
                    setSelectedPath(mode === 'remote' ? normalizeRemotePath(browsePath) : browsePath)
                  }
                >
                  选定当前
                </Button>
              )}
            </Space>
          </div>

          {/* Listing Content */}
          <div style={{ maxHeight: 280, minHeight: 160, overflowY: 'auto' }}>
            {mode === 'remote' && !remoteId ? (
              <div style={{ padding: 24 }}>
                <Empty
                  title="尚未建立云端连接"
                  description="请先完成账号认证，再浏览云端目录；也可直接在上方输入目标路径。"
                />
              </div>
            ) : loading ? (
              <div style={{ padding: 36, textAlign: 'center' }}>
                <Spin
                  size="small"
                  tip={mode === 'local' ? '正在读取本地目录...' : '正在读取云端目录...'}
                />
              </div>
            ) : error ? (
              <div style={{ padding: 14, display: 'flex', flexDirection: 'column', gap: 10 }}>
                <Banner
                  fullMode={false}
                  type="danger"
                  bordered
                  closeIcon={null}
                  title={isRemoteAuthErr ? '云端凭据无效或已过期' : '目录读取失败'}
                  description={
                    error instanceof Error
                      ? error.message
                      : '请检查网络、代理设置或云端连接凭据后重试。'
                  }
                />
                <Space>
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
              </div>
            ) : mode === 'local' ? (
              localEntries.length === 0 ? (
                <div style={{ padding: 16, display: 'flex', flexDirection: 'column', gap: 10 }}>
                  {isAtRoot ? (
                    <>
                      <Banner
                        fullMode={false}
                        type="warning"
                        bordered
                        closeIcon={null}
                        title="暂无已授权的本地共享目录"
                        description="请通过飞牛系统选择器授权共享目录，或前往「应用中心 → 云盘同步 → 应用设置」配置可访问文件夹。"
                      />
                      <Space style={{ justifyContent: 'center' }}>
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
                    </>
                  ) : (
                    <Empty
                      title="当前目录下无子文件夹"
                      description="可以直接点击右上角「选定当前」或确认选择当前路径。"
                    />
                  )}
                </div>
              ) : (
                localEntries.map((entry) => {
                  const isSelected = selectedPath === entry.path;
                  const friendly = getDistinctDisplayPath(entry);
                  const primaryLabel = friendly || (entry.is_root ? entry.path : entry.name);
                  return (
                    <div
                      key={entry.path}
                      onClick={() => setSelectedPath(entry.path)}
                      onDoubleClick={() => {
                        setBrowsePath(entry.path);
                        setSelectedPath(entry.path);
                      }}
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        gap: 8,
                        padding: '8px 12px',
                        borderBottom: '1px solid var(--semi-color-border)',
                        cursor: 'pointer',
                        backgroundColor: isSelected
                          ? 'var(--semi-color-primary-light-default)'
                          : 'transparent',
                        transition: 'background-color 0.12s ease',
                      }}
                    >
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: 1 }}>
                        <IconFolder
                          style={{
                            color: isSelected
                              ? 'var(--semi-color-primary)'
                              : 'var(--semi-color-text-2)',
                            flexShrink: 0,
                          }}
                        />
                        <div style={{ display: 'flex', flexDirection: 'column', minWidth: 0, flex: 1 }}>
                          <span
                            title={primaryLabel}
                            style={{
                              fontSize: 13,
                              fontWeight: isSelected ? 600 : 500,
                              color: isSelected
                                ? 'var(--semi-color-primary)'
                                : 'var(--semi-color-text-0)',
                              fontFamily: friendly ? undefined : MONO_FONT,
                              overflow: 'hidden',
                              textOverflow: 'ellipsis',
                              whiteSpace: 'nowrap',
                            }}
                          >
                            {primaryLabel}
                          </span>
                          {friendly && (
                            <span
                              title={entry.path}
                              style={{
                                fontFamily: MONO_FONT,
                                fontSize: 11,
                                color: 'var(--semi-color-text-2)',
                                overflow: 'hidden',
                                textOverflow: 'ellipsis',
                                whiteSpace: 'nowrap',
                              }}
                            >
                              {entry.path}
                            </span>
                          )}
                        </div>
                        {!entry.readable && (
                          <Tag size="small" color="red" type="light">
                            不可读
                          </Tag>
                        )}
                      </div>
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<IconChevronRight />}
                        onClick={(e) => {
                          e.stopPropagation();
                          setBrowsePath(entry.path);
                          setSelectedPath(entry.path);
                        }}
                      >
                        进入
                      </Button>
                    </div>
                  );
                })
              )
            ) : remoteEntries.length === 0 ? (
              <div style={{ padding: 24 }}>
                <Empty
                  title="当前云端目录为空"
                  description="可以选择当前目录，或在上方手动输入新子目录路径（首次同步时自动创建）。"
                />
              </div>
            ) : (
              remoteEntries.map((entry) => {
                const normalized = normalizeRemotePath(entry.rel_path || entry.name);
                const isSelected =
                  entry.is_dir && normalizeRemotePath(selectedPath) === normalized;
                if (entry.is_dir) {
                  return (
                    <div
                      key={entry.rel_path || entry.name}
                      onClick={() => setSelectedPath(normalized)}
                      onDoubleClick={() => {
                        const rel = (entry.rel_path || entry.name).replace(/^\/+/, '');
                        setBrowsePath(rel);
                        setSelectedPath(normalized);
                      }}
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        gap: 8,
                        padding: '8px 12px',
                        borderBottom: '1px solid var(--semi-color-border)',
                        cursor: 'pointer',
                        backgroundColor: isSelected
                          ? 'var(--semi-color-primary-light-default)'
                          : 'transparent',
                        transition: 'background-color 0.12s ease',
                      }}
                    >
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: 1 }}>
                        <IconFolder
                          style={{
                            color: isSelected
                              ? 'var(--semi-color-primary)'
                              : 'var(--semi-color-text-2)',
                            flexShrink: 0,
                          }}
                        />
                        <span
                          title={entry.name}
                          style={{
                            fontFamily: MONO_FONT,
                            fontSize: 13,
                            fontWeight: isSelected ? 600 : 400,
                            color: isSelected
                              ? 'var(--semi-color-primary)'
                              : 'var(--semi-color-text-0)',
                            overflow: 'hidden',
                            textOverflow: 'ellipsis',
                            whiteSpace: 'nowrap',
                          }}
                        >
                          {entry.name}
                        </span>
                      </div>
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<IconChevronRight />}
                        onClick={(e) => {
                          e.stopPropagation();
                          const rel = (entry.rel_path || entry.name).replace(/^\/+/, '');
                          setBrowsePath(rel);
                          setSelectedPath(normalized);
                        }}
                      >
                        进入
                      </Button>
                    </div>
                  );
                }

                return (
                  <div
                    key={entry.rel_path || entry.name}
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'space-between',
                      gap: 8,
                      padding: '7px 12px',
                      borderBottom: '1px solid var(--semi-color-border)',
                      opacity: 0.62,
                    }}
                  >
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: 1 }}>
                      <IconFile style={{ color: 'var(--semi-color-text-3)', flexShrink: 0 }} />
                      <span
                        title={entry.name}
                        style={{
                          fontFamily: MONO_FONT,
                          fontSize: 12,
                          color: 'var(--semi-color-text-2)',
                          overflow: 'hidden',
                          textOverflow: 'ellipsis',
                          whiteSpace: 'nowrap',
                        }}
                      >
                        {entry.name}
                      </span>
                    </div>
                    <Text size="small" type="tertiary" style={{ fontFamily: MONO_FONT, flexShrink: 0 }}>
                      {formatBytes(entry.size)}
                    </Text>
                  </div>
                );
              })
            )}
          </div>
        </div>

        <Text size="small" type="tertiary">
          {mode === 'local'
            ? '单击选中目录，双击或点击「进入」浏览子目录；如需新增共享根目录，请使用飞牛系统选择器或应用设置授权。'
            : '单击选中云端目录，双击进入子目录；也可在上方直接输入如 /Backups/NAS，不存在的目录将在首次同步时自动创建。'}
        </Text>
      </div>
    </Modal>
  );
}
