import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Button,
  Checkbox,
  CheckboxGroup,
  Collapse,
  Input,
  InputNumber,
  Modal,
  Radio,
  RadioGroup,
  Select,
  Slider,
  Space,
  Spin,
  Switch,
  TabPane,
  Tabs,
  Tag,
  TagInput,
  TextArea,
  Toast,
  Tree,
  Typography,
} from '@douyinfe/semi-ui';
import type { TreeNodeData, Value as TreeValue } from '@douyinfe/semi-ui/lib/es/tree';
import { IconLock, IconRefresh } from '@douyinfe/semi-icons';
import { api, type RemoteItem, type SyncTaskItem } from '../../lib/api';
import {
  FILE_TYPE_GROUPS,
  SYNOLOGY_MODE_LABELS,
  composeIgnoreRules,
  decomposeIgnoreRules,
  formatSpeedLimitHint,
} from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DELETE_POLICY_LABELS,
  type SyncModeKey,
} from '../../lib/format';
import FolderPickerModal from '../FolderPickerModal';

const { Text } = Typography;

export interface TaskEditModalProps {
  visible: boolean;
  remote: RemoteItem | null;
  task: SyncTaskItem | null;
  enableBetaBidiSync: boolean;
  onCancel: () => void;
  onSaved: (task: SyncTaskItem) => void;
}

interface SubdirNode {
  relPath: string;
  fullPath: string;
  name: string;
  depth: number;
  loaded: boolean;
  children?: SubdirNode[];
}

const SIMPLE_EXT_PATTERN = /^\*\.[A-Za-z0-9_+-]+$/;

function normalizeExtensionTag(raw: string): string {
  const clean = raw.trim();
  if (!clean) return '';
  if (clean.startsWith('*.')) return clean;
  if (clean.startsWith('.')) return `*${clean}`;
  if (/^[A-Za-z0-9_+-]+$/.test(clean)) return `*.${clean}`;
  return clean;
}

function normalizeRelFolder(basePath: string, entryPath: string, fallbackName: string): string {
  const cleanBase = basePath.replace(/\/+$/, '');
  const cleanEntry = entryPath.replace(/\/+$/, '');
  if (cleanBase && cleanEntry.startsWith(`${cleanBase}/`)) {
    return cleanEntry.slice(cleanBase.length + 1);
  }
  return fallbackName.replace(/^\/+|\/+$/g, '');
}

function collectLoadedRelPaths(nodes: SubdirNode[], acc: Set<string>): void {
  for (const node of nodes) {
    acc.add(node.relPath);
    if (node.children) {
      collectLoadedRelPaths(node.children, acc);
    }
  }
}

function computeCheckedKeys(
  nodes: SubdirNode[],
  excludedSet: Set<string>,
  parentExcluded = false,
): string[] {
  const checked: string[] = [];
  for (const node of nodes) {
    const isExcluded = parentExcluded || excludedSet.has(node.relPath);
    if (isExcluded) continue;
    if (!node.children || node.children.length === 0) {
      checked.push(node.relPath);
    } else {
      const childChecked = computeCheckedKeys(node.children, excludedSet, false);
      checked.push(...childChecked);
    }
  }
  return checked;
}

function hasAnyCheckedDescendant(node: SubdirNode, checkedSet: Set<string>): boolean {
  if (checkedSet.has(node.relPath)) return true;
  if (!node.children || node.children.length === 0) return false;
  return node.children.some((child) => hasAnyCheckedDescendant(child, checkedSet));
}

function extractExcludedFromTree(
  nodes: SubdirNode[],
  checkedSet: Set<string>,
  out: string[],
): void {
  for (const node of nodes) {
    if (!node.children || node.children.length === 0) {
      if (!checkedSet.has(node.relPath)) {
        out.push(node.relPath);
      }
      continue;
    }
    if (checkedSet.has(node.relPath)) {
      continue;
    }
    if (!hasAnyCheckedDescendant(node, checkedSet)) {
      out.push(node.relPath);
      continue;
    }
    extractExcludedFromTree(node.children, checkedSet, out);
  }
}

function toSemiTreeData(nodes: SubdirNode[]): TreeNodeData[] {
  return nodes.map((node) => ({
    key: node.relPath,
    value: node.relPath,
    label: <span className="cs-mono">{node.name}</span>,
    isLeaf: node.depth >= 1 || (node.loaded && (!node.children || node.children.length === 0)),
    children: node.children ? toSemiTreeData(node.children) : undefined,
  }));
}

function updateNodeChildren(
  nodes: SubdirNode[],
  targetRelPath: string,
  children: SubdirNode[],
): SubdirNode[] {
  return nodes.map((node) => {
    if (node.relPath === targetRelPath) {
      return { ...node, loaded: true, children };
    }
    if (node.children) {
      return {
        ...node,
        children: updateNodeChildren(node.children, targetRelPath, children),
      };
    }
    return node;
  });
}

function findSubdirNode(nodes: SubdirNode[], targetRelPath: string): SubdirNode | null {
  for (const node of nodes) {
    if (node.relPath === targetRelPath) return node;
    if (node.children) {
      const found = findSubdirNode(node.children, targetRelPath);
      if (found) return found;
    }
  }
  return null;
}

function parseMassDeletePct(raw?: number): number {
  if (raw === undefined || raw === null || raw <= 0) return 50;
  return raw <= 1 ? Math.round(raw * 100) : Math.min(100, Math.round(raw));
}

export default function TaskEditModal({
  visible,
  remote,
  task,
  enableBetaBidiSync,
  onCancel,
  onSaved,
}: TaskEditModalProps) {
  const isEditing = Boolean(task);
  const [activeTab, setActiveTab] = useState<string>('folder');
  const [saving, setSaving] = useState<boolean>(false);
  const [pickerMode, setPickerMode] = useState<'local' | 'remote' | null>(null);

  // Tab 1: Folder & selective sync
  const [name, setName] = useState<string>('');
  const [localPath, setLocalPath] = useState<string>('');
  const [remotePath, setRemotePath] = useState<string>('/');
  const [excludedFolders, setExcludedFolders] = useState<string[]>([]);
  const [subdirTree, setSubdirTree] = useState<SubdirNode[]>([]);
  const [treeLoading, setTreeLoading] = useState<boolean>(false);
  const [treeError, setTreeError] = useState<string>('');

  // Tab 2: File filters
  const [maxFileSizeMb, setMaxFileSizeMb] = useState<number>(0);
  const [excludedTypes, setExcludedTypes] = useState<string[]>(['temp']);
  const [customExts, setCustomExts] = useState<string[]>([]);
  const [advancedPatternsText, setAdvancedPatternsText] = useState<string>('');

  // Tab 3: Task settings
  const [mode, setMode] = useState<SyncModeKey>('upload_only');
  const [deletePolicy, setDeletePolicy] = useState<string>('trash_local');
  const [conflictPolicy, setConflictPolicy] = useState<string>('keep_both_rename_local');
  const [watchEnabled, setWatchEnabled] = useState<boolean>(true);
  const [scanIntervalSec, setScanIntervalSec] = useState<number>(1800);
  const [deltaIntervalSec, setDeltaIntervalSec] = useState<number>(120);
  const [concurrency, setConcurrency] = useState<number>(3);
  const [bwUpKbps, setBwUpKbps] = useState<number>(0);
  const [bwDownKbps, setBwDownKbps] = useState<number>(0);
  const [massDeletePct, setMassDeletePct] = useState<number>(50);
  const [enabled, setEnabled] = useState<boolean>(true);

  useEffect(() => {
    if (!visible) return;
    setActiveTab('folder');
    setPickerMode(null);

    if (task) {
      setName(task.name);
      setLocalPath(task.local_path);
      setRemotePath(task.remote_path || '/');
      const parts = decomposeIgnoreRules(task.ignore_rules);
      setExcludedFolders(parts.excludedFolders);
      setExcludedTypes(parts.excludedTypes);
      const exts: string[] = [];
      const adv: string[] = [];
      for (const r of parts.customIgnores) {
        if (SIMPLE_EXT_PATTERN.test(r)) exts.push(r);
        else adv.push(r);
      }
      setCustomExts(exts);
      setAdvancedPatternsText(adv.join('\n'));
      setMaxFileSizeMb(Math.max(0, task.max_file_size_mb ?? 0));
      setMode(task.mode);
      setDeletePolicy(task.delete_policy || 'trash_local');
      setConflictPolicy(task.conflict_policy || 'keep_both_rename_local');
      setWatchEnabled(Boolean(task.watch_enabled));
      setScanIntervalSec(task.scan_interval_sec > 0 ? task.scan_interval_sec : 1800);
      setDeltaIntervalSec(task.delta_interval_sec > 0 ? task.delta_interval_sec : 120);
      setConcurrency(task.concurrency > 0 ? task.concurrency : 3);
      setBwUpKbps(Math.max(0, task.bandwidth_up_kbps ?? 0));
      setBwDownKbps(Math.max(0, task.bandwidth_down_kbps ?? 0));
      setMassDeletePct(parseMassDeletePct(task.mass_delete_threshold));
      setEnabled(task.enabled ?? true);
    } else {
      setName('');
      setLocalPath('');
      setRemotePath('/fn-cloudsync');
      setExcludedFolders([]);
      setExcludedTypes(['temp']);
      setCustomExts([]);
      setAdvancedPatternsText('');
      setMaxFileSizeMb(0);
      setMode(enableBetaBidiSync ? 'bidirectional' : 'upload_only');
      setDeletePolicy('trash_local');
      setConflictPolicy('keep_both_rename_local');
      setWatchEnabled(true);
      setScanIntervalSec(1800);
      setDeltaIntervalSec(120);
      setConcurrency(3);
      setBwUpKbps(0);
      setBwDownKbps(0);
      setMassDeletePct(50);
      setEnabled(true);
    }
  }, [visible, task, enableBetaBidiSync]);

  const loadRootSubdirs = useCallback(async (targetPath: string) => {
    const clean = targetPath.trim();
    if (!clean) {
      setSubdirTree([]);
      setTreeError('');
      return;
    }
    setTreeLoading(true);
    setTreeError('');
    try {
      const res = await api.listFolders(clean);
      const entries = res.entries ?? [];
      const nodes: SubdirNode[] = entries.map((entry) => ({
        relPath: normalizeRelFolder(clean, entry.path, entry.name),
        fullPath: entry.path,
        name: entry.name,
        depth: 0,
        loaded: false,
      }));
      setSubdirTree(nodes);
    } catch (err) {
      setSubdirTree([]);
      setTreeError(err instanceof Error ? err.message : '读取子目录失败');
    } finally {
      setTreeLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!visible) return;
    const clean = localPath.trim();
    if (!clean) {
      setSubdirTree([]);
      setTreeError('');
      return;
    }
    const timer = window.setTimeout(() => {
      void loadRootSubdirs(clean);
    }, 250);
    return () => window.clearTimeout(timer);
  }, [visible, localPath, loadRootSubdirs]);

  const handleLoadTreeNode = async (treeNode?: TreeNodeData): Promise<void> => {
    if (!treeNode || !treeNode.key) return;
    const relKey = String(treeNode.key);
    const target = findSubdirNode(subdirTree, relKey);
    if (!target || target.loaded || target.depth >= 1) return;
    try {
      const res = await api.listFolders(target.fullPath);
      const children: SubdirNode[] = (res.entries ?? []).map((entry) => ({
        relPath: normalizeRelFolder(localPath.trim(), entry.path, `${target.relPath}/${entry.name}`),
        fullPath: entry.path,
        name: entry.name,
        depth: target.depth + 1,
        loaded: true,
      }));
      setSubdirTree((prev) => updateNodeChildren(prev, relKey, children));
    } catch {
      setSubdirTree((prev) => updateNodeChildren(prev, relKey, []));
    }
  };

  const loadedRelPathSet = useMemo(() => {
    const set = new Set<string>();
    collectLoadedRelPaths(subdirTree, set);
    return set;
  }, [subdirTree]);

  const checkedTreeKeys = useMemo(() => {
    const excludedSet = new Set(excludedFolders);
    return computeCheckedKeys(subdirTree, excludedSet);
  }, [subdirTree, excludedFolders]);

  const semiTreeData = useMemo(() => toSemiTreeData(subdirTree), [subdirTree]);

  const orphanedExcludedFolders = useMemo(
    () => excludedFolders.filter((f) => !loadedRelPathSet.has(f)),
    [excludedFolders, loadedRelPathSet],
  );

  const handleTreeChange = (val?: TreeValue) => {
    const rawList = Array.isArray(val) ? val : val !== undefined ? [val] : [];
    const checkedSet = new Set(
      rawList.map((item) =>
        typeof item === 'object' && item !== null && 'key' in item
          ? String(item.key)
          : String(item),
      ),
    );
    const nextTreeExcluded: string[] = [];
    extractExcludedFromTree(subdirTree, checkedSet, nextTreeExcluded);
    const preserved = excludedFolders.filter((f) => !loadedRelPathSet.has(f));
    setExcludedFolders(Array.from(new Set([...preserved, ...nextTreeExcluded])));
  };

  const compiledIgnoreRules = useMemo(() => {
    const advLines = advancedPatternsText
      .split('\n')
      .map((line) => line.trim())
      .filter(Boolean);
    const normExts = customExts.map(normalizeExtensionTag).filter(Boolean);
    return composeIgnoreRules({
      excludedFolders,
      excludedTypes,
      customIgnores: [...normExts, ...advLines],
    });
  }, [excludedFolders, excludedTypes, customExts, advancedPatternsText]);

  const bidiOptionDisabled = !enableBetaBidiSync && task?.mode !== 'bidirectional';

  const handleSave = async () => {
    if (!remote) return;
    const trimmedName = name.trim();
    const trimmedLocal = localPath.trim();
    const trimmedRemote = remotePath.trim();

    if (!trimmedName) {
      Toast.warning('请填写任务名称');
      setActiveTab('folder');
      return;
    }
    if (!trimmedLocal) {
      Toast.warning('请选择或填写本地同步目录');
      setActiveTab('folder');
      return;
    }
    if (!trimmedRemote) {
      Toast.warning('请选择或填写远端同步路径');
      setActiveTab('folder');
      return;
    }
    if (mode === 'bidirectional' && bidiOptionDisabled) {
      Toast.warning('全局设置已关闭新建双向同步任务，请先开启或选择单向同步');
      setActiveTab('settings');
      return;
    }

    const normalizedRemotePath = trimmedRemote.startsWith('/')
      ? trimmedRemote
      : `/${trimmedRemote}`;

    const payload: Partial<SyncTaskItem> = {
      name: trimmedName,
      local_path: trimmedLocal,
      remote_path: normalizedRemotePath,
      mode,
      delete_policy: deletePolicy,
      conflict_policy: conflictPolicy,
      ignore_rules: compiledIgnoreRules,
      watch_enabled: watchEnabled,
      scan_interval_sec: Math.max(60, Math.round(scanIntervalSec)),
      delta_interval_sec: Math.max(30, Math.round(deltaIntervalSec)),
      concurrency: Math.max(1, Math.min(16, Math.round(concurrency))),
      bandwidth_up_kbps: Math.max(0, Math.round(bwUpKbps)),
      bandwidth_down_kbps: Math.max(0, Math.round(bwDownKbps)),
      max_file_size_mb: Math.max(0, Math.round(maxFileSizeMb)),
      mass_delete_threshold:
        massDeletePct > 0 ? Number((Math.min(100, massDeletePct) / 100).toFixed(2)) : 0,
    };

    setSaving(true);
    try {
      const saved = task
        ? await api.updateTask(task.id, { ...payload, enabled })
        : await api.createTask({ ...payload, remote_id: remote.id });
      Toast.success(task ? `已保存任务「${saved.name}」` : `已创建同步任务「${saved.name}」`);
      onSaved(saved);
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '保存同步任务失败');
    } finally {
      setSaving(false);
    }
  };

  return (
    <>
      <Modal
        visible={visible}
        title={
          isEditing
            ? `任务设置 — ${task?.name ?? ''}`
            : `新建同步任务${remote ? ` — ${remote.name}` : ''}`
        }
        width={720}
        maskClosable={false}
        onCancel={onCancel}
        onOk={() => void handleSave()}
        confirmLoading={saving}
        okText={isEditing ? '保存更改' : '创建任务'}
        cancelText="取消"
        bodyStyle={{ paddingTop: 4 }}
      >
        <Tabs type="line" activeKey={activeTab} onChange={setActiveTab}>
          {/* Tab 1: Folder & Selective Sync */}
          <TabPane tab="文件夹" itemKey="folder">
            <div
              style={{
                display: 'flex',
                flexDirection: 'column',
                gap: 14,
                paddingTop: 12,
                minHeight: 350,
              }}
            >
              <div>
                <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                  任务名称 *
                </Text>
                <Input
                  value={name}
                  onChange={setName}
                  maxLength={64}
                  placeholder="例如：家庭相册备份"
                />
              </div>

              <div className="cs-two-col">
                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    本地路径（NAS 授权目录）*
                  </Text>
                  <div style={{ display: 'flex', gap: 6 }}>
                    <Input
                      value={localPath}
                      onChange={setLocalPath}
                      placeholder="/vol1/1000/Photos"
                    />
                    <Button
                      theme="light"
                      type="tertiary"
                      onClick={() => setPickerMode('local')}
                    >
                      浏览
                    </Button>
                  </div>
                </div>

                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    远端路径（{remote?.name ?? '云盘'}）*
                  </Text>
                  <div style={{ display: 'flex', gap: 6 }}>
                    <Input
                      value={remotePath}
                      onChange={setRemotePath}
                      placeholder="/fn-cloudsync"
                    />
                    <Button
                      theme="light"
                      type="tertiary"
                      disabled={!remote}
                      onClick={() => setPickerMode('remote')}
                    >
                      浏览
                    </Button>
                  </div>
                </div>
              </div>

              {/* Selective Sync Subdirectory Tree */}
              <div>
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    marginBottom: 6,
                    gap: 8,
                  }}
                >
                  <Text size="small" strong>
                    选择性同步（勾选需要同步的子目录）
                  </Text>
                  <Space spacing={6}>
                    <Tag size="small" color="grey" type="light">
                      已排除 {excludedFolders.length} 个子目录
                    </Tag>
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconRefresh />}
                      disabled={!localPath.trim()}
                      loading={treeLoading}
                      onClick={() => void loadRootSubdirs(localPath)}
                    />
                  </Space>
                </div>

                <div
                  style={{
                    border: '1px solid var(--semi-color-border)',
                    borderRadius: 6,
                    padding: '8px 10px',
                    minHeight: 120,
                    maxHeight: 200,
                    overflowY: 'auto',
                    backgroundColor: 'var(--semi-color-bg-1)',
                  }}
                >
                  {!localPath.trim() ? (
                    <Text size="small" type="tertiary">
                      请先选择本地目录，系统将自动读取其子目录以配置选择性同步。
                    </Text>
                  ) : treeLoading ? (
                    <div style={{ padding: '20px 0', textAlign: 'center' }}>
                      <Spin size="small" tip="正在读取子目录..." />
                    </div>
                  ) : treeError ? (
                    <Text size="small" type="danger">
                      {treeError}
                    </Text>
                  ) : semiTreeData.length === 0 ? (
                    <Text size="small" type="tertiary">
                      当前本地目录下无子文件夹，将同步该目录内的全部文件。
                    </Text>
                  ) : (
                    <Tree
                      treeData={semiTreeData}
                      multiple
                      directory
                      leafOnly
                      checkRelation="related"
                      value={checkedTreeKeys}
                      loadData={handleLoadTreeNode}
                      onChange={handleTreeChange}
                    />
                  )}
                </div>

                <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 4 }}>
                  取消勾选的子目录会自动以 <span className="cs-mono">/目录名/</span> 写入忽略规则，同步时跳过该目录及其中文件。
                </Text>

                {orphanedExcludedFolders.length > 0 && (
                  <div style={{ marginTop: 6, display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                    <Text size="small" type="tertiary">
                      已保存的其他排除目录：
                    </Text>
                    {orphanedExcludedFolders.map((folder) => (
                      <Tag
                        key={folder}
                        size="small"
                        color="grey"
                        type="light"
                        closable
                        onClose={() =>
                          setExcludedFolders((prev) => prev.filter((item) => item !== folder))
                        }
                      >
                        <span className="cs-mono">/{folder}/</span>
                      </Tag>
                    ))}
                  </div>
                )}
              </div>

              {remote?.crypt_enabled && (
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    gap: 8,
                    padding: '9px 12px',
                    borderRadius: 6,
                    border: '1px solid var(--semi-color-border)',
                    backgroundColor: 'var(--semi-color-fill-0)',
                  }}
                >
                  <IconLock size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                  <Text size="small" type="secondary">
                    此连接已启用 rclone crypt 端到端加密，本任务将自动继承加密配置（文件名模式：
                    <span className="cs-mono">
                      {remote.crypt_config?.filename_encryption || 'standard'}
                    </span>
                    ）。
                  </Text>
                </div>
              )}
            </div>
          </TabPane>

          {/* Tab 2: File Filter */}
          <TabPane tab="文件过滤" itemKey="filter">
            <div
              style={{
                display: 'flex',
                flexDirection: 'column',
                gap: 14,
                paddingTop: 12,
                minHeight: 350,
              }}
            >
              <div>
                <Text size="small" style={{ display: 'block', marginBottom: 6 }}>
                  单文件最大限制（MB）
                </Text>
                <Space spacing={10}>
                  <InputNumber
                    min={0}
                    step={64}
                    value={maxFileSizeMb}
                    onChange={(v) => setMaxFileSizeMb(Math.max(0, Number(v) || 0))}
                    style={{ width: 160 }}
                  />
                  <Text size="small" type="tertiary">
                    MB（0 表示不限制，超过此大小的文件将被跳过）
                  </Text>
                </Space>
              </div>

              <div>
                <Text size="small" style={{ display: 'block', marginBottom: 6 }}>
                  按文件类型排除
                </Text>
                <CheckboxGroup
                  value={excludedTypes}
                  onChange={(vals) => setExcludedTypes(vals as string[])}
                  style={{ display: 'grid', gridTemplateColumns: 'repeat(2, minmax(0, 1fr))', gap: 8 }}
                >
                  {FILE_TYPE_GROUPS.map((group) => (
                    <Checkbox
                      key={group.id}
                      value={group.id}
                      extra={<span className="cs-mono">{group.hint}</span>}
                    >
                      {group.label}
                    </Checkbox>
                  ))}
                </CheckboxGroup>
              </div>

              <div>
                <Text size="small" style={{ display: 'block', marginBottom: 6 }}>
                  自定义排除扩展名（输入后按回车添加）
                </Text>
                <TagInput
                  value={customExts}
                  onChange={(vals) =>
                    setCustomExts(
                      Array.from(new Set(vals.map(normalizeExtensionTag).filter(Boolean))),
                    )
                  }
                  placeholder="例如 .iso、.dmg、*.log"
                  addOnBlur
                  showClear
                />
              </div>

              <Collapse>
                <Collapse.Panel
                  header={`高级自定义规则（.gitignore 语法 · 当前共生效 ${compiledIgnoreRules.length} 条规则）`}
                  itemKey="advanced"
                >
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                    <TextArea
                      rows={4}
                      value={advancedPatternsText}
                      onChange={setAdvancedPatternsText}
                      placeholder={'每行一条 gitignore 风格规则，例如：\ncache/\n*.part\n!important.tmp'}
                    />
                    <div>
                      <Text size="small" type="tertiary" style={{ display: 'block', marginBottom: 4 }}>
                        合并后的完整忽略规则预览：
                      </Text>
                      <pre className="cs-code">
                        {compiledIgnoreRules.length > 0 ? compiledIgnoreRules.join('\n') : '(无忽略规则)'}
                      </pre>
                    </div>
                  </div>
                </Collapse.Panel>
              </Collapse>
            </div>
          </TabPane>

          {/* Tab 3: Task Settings */}
          <TabPane tab="任务设置" itemKey="settings">
            <div
              style={{
                display: 'flex',
                flexDirection: 'column',
                gap: 14,
                paddingTop: 12,
                minHeight: 350,
              }}
            >
              <div>
                <Text size="small" style={{ display: 'block', marginBottom: 6 }}>
                  同步方向
                </Text>
                <RadioGroup
                  type="pureCard"
                  value={mode}
                  onChange={(e) => setMode(e.target.value as SyncModeKey)}
                  style={{
                    display: 'grid',
                    gridTemplateColumns: 'repeat(3, minmax(0, 1fr))',
                    gap: 8,
                    width: '100%',
                  }}
                >
                  {(['download_only', 'upload_only', 'bidirectional'] as SyncModeKey[]).map((key) => {
                    const isBidi = key === 'bidirectional';
                    const disabled = isBidi && bidiOptionDisabled;
                    return (
                      <Radio
                        key={key}
                        value={key}
                        disabled={disabled}
                        extra={SYNOLOGY_MODE_LABELS[key].desc}
                        style={{ width: '100%' }}
                      >
                        <Space spacing={4}>
                          <span>{SYNOLOGY_MODE_LABELS[key].label}</span>
                          {disabled && (
                            <Tag size="small" color="grey" type="light">
                              已关闭
                            </Tag>
                          )}
                        </Space>
                      </Radio>
                    );
                  })}
                </RadioGroup>
              </div>

              <div className="cs-two-col">
                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    删除策略
                  </Text>
                  <Select
                    value={deletePolicy}
                    onChange={(v) => setDeletePolicy(String(v ?? 'trash_local'))}
                    style={{ width: '100%' }}
                    optionList={Object.entries(DELETE_POLICY_LABELS).map(([k, label]) => ({
                      value: k,
                      label,
                    }))}
                  />
                </div>

                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    冲突处理
                  </Text>
                  <Select
                    value={conflictPolicy}
                    onChange={(v) => setConflictPolicy(String(v ?? 'keep_both_rename_local'))}
                    style={{ width: '100%' }}
                    optionList={Object.entries(CONFLICT_POLICY_LABELS).map(([k, label]) => ({
                      value: k,
                      label,
                    }))}
                  />
                </div>
              </div>

              <div
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  padding: '10px 12px',
                  borderRadius: 6,
                  border: '1px solid var(--semi-color-border)',
                  backgroundColor: 'var(--semi-color-fill-0)',
                  gap: 12,
                  flexWrap: 'wrap',
                }}
              >
                <Space spacing={10}>
                  <Switch size="small" checked={watchEnabled} onChange={setWatchEnabled} />
                  <div>
                    <Text size="small" strong style={{ display: 'block' }}>
                      实时文件监控（fsnotify）
                    </Text>
                    <Text size="small" type="tertiary">
                      本地文件变动时自动触发增量同步（含 3s 防抖）
                    </Text>
                  </div>
                </Space>

                {isEditing && (
                  <Space spacing={8}>
                    <Text size="small" type="tertiary">
                      启用调度
                    </Text>
                    <Switch size="small" checked={enabled} onChange={setEnabled} />
                  </Space>
                )}
              </div>

              <div className="cs-two-col">
                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    定期全扫间隔（秒）
                  </Text>
                  <InputNumber
                    min={60}
                    max={86400}
                    step={60}
                    value={scanIntervalSec}
                    onChange={(v) => setScanIntervalSec(Math.max(60, Number(v) || 1800))}
                    style={{ width: '100%' }}
                  />
                </div>

                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    增量轮询间隔（秒）
                  </Text>
                  <InputNumber
                    min={30}
                    max={86400}
                    step={30}
                    value={deltaIntervalSec}
                    onChange={(v) => setDeltaIntervalSec(Math.max(30, Number(v) || 120))}
                    style={{ width: '100%' }}
                  />
                </div>

                <div>
                  <Text size="small" style={{ display: 'block', marginBottom: 4 }}>
                    并发传输数（1 ~ 16）
                  </Text>
                  <InputNumber
                    min={1}
                    max={16}
                    value={concurrency}
                    onChange={(v) => setConcurrency(Math.max(1, Math.min(16, Number(v) || 3)))}
                    style={{ width: '100%' }}
                  />
                </div>

                <div>
                  <div style={{ display: 'flex', justifyContent: 'space-between', marginBottom: 4 }}>
                    <Text size="small">任务上传 / 下载限速（KB/s）</Text>
                    <Text size="small" type="tertiary" className="cs-mono">
                      ↑ {formatSpeedLimitHint(bwUpKbps)} · ↓ {formatSpeedLimitHint(bwDownKbps)}
                    </Text>
                  </div>
                  <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 6 }}>
                    <InputNumber
                      min={0}
                      step={256}
                      value={bwUpKbps}
                      onChange={(v) => setBwUpKbps(Math.max(0, Number(v) || 0))}
                      placeholder="上传 KB/s"
                    />
                    <InputNumber
                      min={0}
                      step={256}
                      value={bwDownKbps}
                      onChange={(v) => setBwDownKbps(Math.max(0, Number(v) || 0))}
                      placeholder="下载 KB/s"
                    />
                  </div>
                </div>
              </div>

              <div>
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    marginBottom: 4,
                  }}
                >
                  <Text size="small">防误删熔断阈值（%）</Text>
                  <Text size="small" type="tertiary">
                    {massDeletePct === 0
                      ? '0（将使用默认 50% 保护阈值）'
                      : `计划删除超过 ${massDeletePct}% 文件时触发熔断拦截`}
                  </Text>
                </div>
                <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                  <div style={{ flex: 1 }}>
                    <Slider
                      min={0}
                      max={100}
                      step={5}
                      value={massDeletePct}
                      onChange={(v) => setMassDeletePct(Number(v) || 0)}
                    />
                  </div>
                  <InputNumber
                    size="small"
                    min={0}
                    max={100}
                    step={5}
                    value={massDeletePct}
                    onChange={(v) => setMassDeletePct(Math.max(0, Math.min(100, Number(v) || 0)))}
                    style={{ width: 92 }}
                    suffix="%"
                  />
                </div>
              </div>
            </div>
          </TabPane>
        </Tabs>
      </Modal>

      <FolderPickerModal
        visible={pickerMode !== null}
        mode={pickerMode === 'remote' ? 'remote' : 'local'}
        remoteId={remote?.id}
        remoteName={remote?.name}
        initialPath={pickerMode === 'remote' ? remotePath : localPath}
        title={pickerMode === 'remote' ? '选择云端远端目录' : '选择本地 NAS 授权目录'}
        onCancel={() => setPickerMode(null)}
        onSelect={(picked) => {
          if (pickerMode === 'remote') {
            setRemotePath(picked);
          } else {
            setLocalPath(picked);
          }
          setPickerMode(null);
        }}
      />
    </>
  );
}
