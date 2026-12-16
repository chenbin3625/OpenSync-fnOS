import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Checkbox,
  CheckboxGroup,
  Col,
  Collapse,
  Input,
  InputGroup,
  InputNumber,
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
  Tree,
  Typography,
} from '@douyinfe/semi-ui';
import type { TreeNodeData, Value as TreeValue } from '@douyinfe/semi-ui/lib/es/tree';
import { IconLock, IconRefresh } from '@douyinfe/semi-icons';
import { api, type RemoteItem, type SyncTaskItem } from '../../lib/api';
import {
  FILE_TYPE_GROUPS,
  SYNOLOGY_MODE_LABELS,
  PERSONAL_VAULT_FOLDERS,
  composeIgnoreRules,
  taskRuleFields,
  findLocalPathConflict,
  formatLocalPathConflictMessage,
  formatSpeedLimitHint,
} from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DEFAULT_NEW_TASK_MODE,
  DELETE_POLICY_LABELS,
  MIRROR_LOCAL_DELETE_OPTIONS,
  type SyncModeKey,
  defaultTaskConcurrency,
  isMirrorMode,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { readTaskTemplates, saveTaskTemplates, type TaskPolicyTemplate } from '../../lib/taskTemplates';
import { usePersonalVaultFilter } from '../../lib/usePersonalVaultFilter';
import { useViewport } from '../../lib/useViewport';
import FileCategoryCheckboxes from '../FileCategoryCheckboxes';
import FolderPickerModal from '../FolderPickerModal';
import MirrorModeNotice from '../MirrorModeNotice';
import { CapabilityRecommendations } from '../ProviderCapabilities';
import { BACKUP_POLICY, TaskFilterTester, TaskPolicyExamples, TaskPrecheckResult, TaskStartOptions, useTaskPrecheck, type TaskStartMode } from '../TaskCreationOptions';
import { EmptyState, ListSkeleton } from '../SemiFeedback';

const { Text } = Typography;

type FileSizeUnit = 'B' | 'KB' | 'MB' | 'GB';

const FILE_SIZE_UNIT_FACTORS: Record<FileSizeUnit, number> = {
  B: 1,
  KB: 1024,
  MB: 1024 * 1024,
  GB: 1024 * 1024 * 1024,
};

const FILE_SIZE_UNIT_OPTIONS = (Object.keys(FILE_SIZE_UNIT_FACTORS) as FileSizeUnit[]).map(
  (unit) => ({ value: unit, label: unit }),
);

function fileSizeFromBytes(
  bytes: number,
  defaultUnit: FileSizeUnit,
): { value: number; unit: FileSizeUnit } {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return { value: 0, unit: defaultUnit };
  }
  const units: FileSizeUnit[] = ['GB', 'MB', 'KB', 'B'];
  for (const unit of units) {
    const factor = FILE_SIZE_UNIT_FACTORS[unit];
    if (bytes >= factor && bytes % factor === 0) {
      return { value: bytes / factor, unit };
    }
  }
  return { value: bytes, unit: 'B' };
}

function convertFileSizeUnit(value: number, from: FileSizeUnit, to: FileSizeUnit): number {
  return Number(((value * FILE_SIZE_UNIT_FACTORS[from]) / FILE_SIZE_UNIT_FACTORS[to]).toFixed(3));
}

const CREATE_STEPS = [
  { key: 'folder', title: '选择文件夹', hint: '选择本地源目录、远端路径与子目录范围' },
  { key: 'settings', title: '任务设置', hint: '配置同步方向、冲突策略与保护参数' },
  { key: 'filter', title: '文件过滤', hint: '按需配置文件大小范围、类型排除或自定义规则' },
  { key: 'precheck', title: '路径预检', hint: '检查文件名是否符合当前云盘的命名规则' },
] as const;

export interface TaskEditModalProps {
  visible: boolean;
  remote: RemoteItem | null;
  task: SyncTaskItem | null;
  allTasks: SyncTaskItem[];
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
  allTasks,
  onCancel,
  onSaved,
}: TaskEditModalProps) {
  const [copying, setCopying] = useState(false);
  const isEditing = Boolean(task) && !copying;
  const targetRemoteId = task?.remote_id ?? remote?.id;
  const driverConcurrency = defaultTaskConcurrency(remote?.driver, remote?.config?.vendor);
  const hasCustomTaskOrder = allTasks.some((item) => item.remote_id === targetRemoteId && item.sort_order);
  const { isMobile } = useViewport();
  const [activeTab, setActiveTab] = useState<string>('folder');
  const [createStep, setCreateStep] = useState<number>(0);
  const [saving, setSaving] = useState<boolean>(false);
  const [pickerMode, setPickerMode] = useState<'local' | 'remote' | null>(null);
  const [startMode, setStartMode] = useState<TaskStartMode>('scheduled');
  const [showEditPrecheck, setShowEditPrecheck] = useState(false);
  const [templates, setTemplates] = useState<TaskPolicyTemplate[]>([]);
  const [templateName, setTemplateName] = useState('');
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const wizardBodyRef = useRef<HTMLDivElement | null>(null);

  // Tab 1: Folder & selective sync
  const [localPath, setLocalPath] = useState<string>('');
  const [remotePath, setRemotePath] = useState<string>('/');
  const [excludePersonalVault, setExcludePersonalVault] = useState(true);
  const [excludedFolders, setExcludedFolders] = useState<string[]>([]);
  const [subdirTree, setSubdirTree] = useState<SubdirNode[]>([]);
  const [treeLoading, setTreeLoading] = useState<boolean>(false);
  const [treeError, setTreeError] = useState<string>('');
  const [expandedTreeKeys, setExpandedTreeKeys] = useState<string[]>([]);
  const treeRequestSeq = useRef(0);

  // Tab 2: File filters
  const [minFileSize, setMinFileSize] = useState<number>(0);
  const [minFileSizeUnit, setMinFileSizeUnit] = useState<FileSizeUnit>('B');
  const [maxFileSize, setMaxFileSize] = useState<number>(0);
  const [maxFileSizeUnit, setMaxFileSizeUnit] = useState<FileSizeUnit>('MB');
  const [excludedTypes, setExcludedTypes] = useState<string[]>(['temp', 'code']);
  const [excludedCategories, setExcludedCategories] = useState<string[]>([]);
  const [customExts, setCustomExts] = useState<string[]>([]);
  const [advancedPatternsText, setAdvancedPatternsText] = useState<string>('');

  // Tab 3: Task settings
  const [mode, setMode] = useState<SyncModeKey>(DEFAULT_NEW_TASK_MODE);
  const [mirrorAck, setMirrorAck] = useState('');
  const [mirrorDeletePolicy, setMirrorDeletePolicy] = useState('trash_local');
  const [priority, setPriority] = useState<'high' | 'medium' | 'low'>('medium');
  const [deletePolicy, setDeletePolicy] = useState<string>(BACKUP_POLICY.delete_policy);
  const [conflictPolicy, setConflictPolicy] = useState<string>(BACKUP_POLICY.conflict_policy);
  const [watchEnabled, setWatchEnabled] = useState<boolean>(true);
  const [scanIntervalSec, setScanIntervalSec] = useState<number>(0);
  const [deltaIntervalSec, setDeltaIntervalSec] = useState<number>(0);
  const [fullScanIntervalSec, setFullScanIntervalSec] = useState<number>(0);
  const [concurrency, setConcurrency] = useState<number>(driverConcurrency);
  const [compressionEnabled, setCompressionEnabled] = useState<boolean>(false);
  const [compressionMode, setCompressionMode] = useState<'gzip' | 'zstd'>('gzip');
  const [compressionLevel, setCompressionLevel] = useState<number>(0);
  const [normalizeNFC, setNormalizeNFC] = useState<boolean>(false);
  const [bwUpKbps, setBwUpKbps] = useState<number>(0);
  const [bwDownKbps, setBwDownKbps] = useState<number>(0);
  const [massDeletePct, setMassDeletePct] = useState<number>(50);
  const [massDeleteMinCount, setMassDeleteMinCount] = useState<number>(50);
  const [dirDeleteMinCount, setDirDeleteMinCount] = useState<number>(10);
  const [deleteGuardDisabled, setDeleteGuardDisabled] = useState<boolean>(false);
  const [enabled, setEnabled] = useState<boolean>(true);
  const mirrorMode = isMirrorMode(mode);
  const mirrorScope = JSON.stringify([mode, localPath.trim(), remotePath.trim()]);
  const requiresMirrorAck = mirrorMode && (
    !isEditing || task?.mode !== mode || task.local_path !== localPath.trim() || task.remote_path !== remotePath.trim()
  );

  useEffect(() => {
    if (!visible) {
      setCopying(false);
      return;
    }
    setMirrorAck('');
    setMirrorDeletePolicy(task?.mode === 'mirror_download' && task.delete_policy === 'propagate' ? 'propagate' : 'trash_local');
    setActiveTab('folder');
    setCreateStep(0);
    setStartMode('scheduled');
    setShowEditPrecheck(false);
    setTemplates(readTaskTemplates());
    setTemplateName('');
    setSelectedTemplate('');
    setExcludePersonalVault(true);
    setPickerMode(null);
    setExpandedTreeKeys([]);

    if (task) {
      setLocalPath(task.local_path);
      setRemotePath(task.remote_path || '/');
      const parts = taskRuleFields(task.ignore_rules);
      setExcludedFolders(parts.excludedFolders);
      setExcludedTypes(parts.excludedTypes);
      setExcludedCategories(task.excluded_categories ?? []);
      setCustomExts(parts.customExts);
      setAdvancedPatternsText(parts.advancedPatternsText);
      const loadedMinSize = fileSizeFromBytes(task.min_file_size_bytes ?? 0, 'B');
      setMinFileSize(loadedMinSize.value);
      setMinFileSizeUnit(loadedMinSize.unit);
      const loadedMaxSize = fileSizeFromBytes(task.max_file_size_bytes ?? 0, 'MB');
      setMaxFileSize(loadedMaxSize.value);
      setMaxFileSizeUnit(loadedMaxSize.unit);
      setMode(task.mode);
      setPriority(task.priority === 'high' || task.priority === 'low' ? task.priority : 'medium');
      setDeletePolicy(task.delete_policy || 'trash_local');
      setConflictPolicy(task.conflict_policy || 'keep_both_rename_local');
      setWatchEnabled(Boolean(task.watch_enabled));
      setScanIntervalSec(Math.max(0, task.scan_interval_sec ?? 0));
      setDeltaIntervalSec(Math.max(0, task.delta_interval_sec ?? 0));
      setFullScanIntervalSec(Math.max(0, task.full_scan_interval_sec ?? 0));
      setConcurrency(task.concurrency > 0 ? task.concurrency : driverConcurrency);
      setCompressionEnabled(Boolean(task.compression_enabled));
      setCompressionMode(task.compression_mode === 'zstd' ? 'zstd' : 'gzip');
      setCompressionLevel(Number(task.compression_level) || 0);
      setNormalizeNFC(Boolean(task.normalize_nfc));
      setBwUpKbps(Math.max(0, task.bandwidth_up_kbps ?? 0));
      setBwDownKbps(Math.max(0, task.bandwidth_down_kbps ?? 0));
      setMassDeletePct(parseMassDeletePct(task.mass_delete_threshold));
      setMassDeleteMinCount(task.mass_delete_min_count && task.mass_delete_min_count > 0 ? task.mass_delete_min_count : 50);
      setDirDeleteMinCount(task.dir_delete_min_count && task.dir_delete_min_count > 0 ? task.dir_delete_min_count : 10);
      setDeleteGuardDisabled(Boolean(task.delete_guard_disabled));
      setEnabled(task.enabled ?? true);
    } else {
      setLocalPath('');
      setRemotePath('/');
      setExcludedFolders([]);
      setSubdirTree([]);
      setTreeError('');
      setTreeLoading(false);
      setExcludedTypes(['temp', 'code']);
      setExcludedCategories([]);
      setCustomExts([]);
      setAdvancedPatternsText('');
      setMinFileSize(0);
      setMinFileSizeUnit('B');
      setMaxFileSize(0);
      setMaxFileSizeUnit('MB');
      setMode(DEFAULT_NEW_TASK_MODE);
      setPriority('medium');
      setDeletePolicy(BACKUP_POLICY.delete_policy);
      setConflictPolicy(BACKUP_POLICY.conflict_policy);
      setWatchEnabled(true);
      setScanIntervalSec(0);
      setDeltaIntervalSec(0);
      setFullScanIntervalSec(0);
      setConcurrency(driverConcurrency);
      setCompressionEnabled(false);
      setCompressionMode('gzip');
      setCompressionLevel(0);
      setNormalizeNFC(false);
      setBwUpKbps(0);
      setBwDownKbps(0);
      setMassDeletePct(50);
      setMassDeleteMinCount(50);
      setDirDeleteMinCount(10);
      setDeleteGuardDisabled(false);
      setEnabled(true);
    }
  }, [visible, task, driverConcurrency]);

  const autoExpandRootSubdirs = useCallback(
    async (nodes: SubdirNode[], basePath: string, requestSeq: number) => {
      const roots = nodes.filter((node) => node.depth === 0);
      if (roots.length === 0) return;
      const results = await Promise.all(
        roots.map(async (node) => {
          try {
            const res = await api.listFolders(node.fullPath);
            const children: SubdirNode[] = (res.entries ?? []).map((entry) => ({
              relPath: normalizeRelFolder(basePath, entry.path, `${node.relPath}/${entry.name}`),
              fullPath: entry.path,
              name: entry.name,
              depth: node.depth + 1,
              loaded: true,
            }));
            return { relPath: node.relPath, children };
          } catch {
            return { relPath: node.relPath, children: null };
          }
        }),
      );
      if (requestSeq !== treeRequestSeq.current) return;
      const loaded = results.filter(
        (item): item is { relPath: string; children: SubdirNode[] } => item.children !== null,
      );
      if (loaded.length === 0) return;
      setSubdirTree((prev) =>
        loaded.reduce(
          (tree, item) => updateNodeChildren(tree, item.relPath, item.children),
          prev,
        ),
      );
      setExpandedTreeKeys(
        loaded.filter((item) => item.children.length > 0).map((item) => item.relPath),
      );
    },
    [],
  );

  const loadRootSubdirs = useCallback(async (targetPath: string) => {
    const requestSeq = ++treeRequestSeq.current;
    const clean = targetPath.trim();
    if (!clean) {
      setSubdirTree([]);
      setTreeError('');
      setTreeLoading(false);
      return;
    }
    setTreeLoading(true);
    setTreeError('');
    try {
      const res = await api.listFolders(clean);
      if (requestSeq !== treeRequestSeq.current) return;
      const entries = res.entries ?? [];
      const nodes: SubdirNode[] = entries.map((entry) => ({
        relPath: normalizeRelFolder(clean, entry.path, entry.name),
        fullPath: entry.path,
        name: entry.name,
        depth: 0,
        loaded: false,
      }));
      setSubdirTree(nodes);
      if (!isEditing) {
        void autoExpandRootSubdirs(nodes, clean, requestSeq);
      }
    } catch (err) {
      if (requestSeq !== treeRequestSeq.current) return;
      setSubdirTree([]);
      setTreeError(err instanceof Error ? err.message : '读取子目录失败');
    } finally {
      if (requestSeq === treeRequestSeq.current) setTreeLoading(false);
    }
  }, [autoExpandRootSubdirs, isEditing]);

  useEffect(() => {
    if (!visible) return;
    treeRequestSeq.current += 1;
    const clean = localPath.trim();
    if (!clean) {
      setSubdirTree([]);
      setTreeError('');
      setTreeLoading(false);
      return;
    }
    setSubdirTree([]);
    setTreeError('');
    setTreeLoading(true);
    setExpandedTreeKeys([]);
    const timer = window.setTimeout(() => {
      void loadRootSubdirs(clean);
    }, 250);
    return () => window.clearTimeout(timer);
  }, [visible, localPath, loadRootSubdirs]);

  const handleLoadTreeNode = async (treeNode?: TreeNodeData): Promise<void> => {
    if (!treeNode || !treeNode.key) return;
    const relKey = String(treeNode.key);
    const requestSeq = treeRequestSeq.current;
    const rootAtRequest = localPath.trim();
    const target = findSubdirNode(subdirTree, relKey);
    if (!target || target.loaded || target.depth >= 1) return;
    try {
      const res = await api.listFolders(target.fullPath);
      if (requestSeq !== treeRequestSeq.current || rootAtRequest !== localPath.trim()) return;
      const children: SubdirNode[] = (res.entries ?? []).map((entry) => ({
        relPath: normalizeRelFolder(localPath.trim(), entry.path, `${target.relPath}/${entry.name}`),
        fullPath: entry.path,
        name: entry.name,
        depth: target.depth + 1,
        loaded: true,
      }));
      setSubdirTree((prev) => updateNodeChildren(prev, relKey, children));
    } catch {
      if (requestSeq !== treeRequestSeq.current || rootAtRequest !== localPath.trim()) return;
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

  const vaultFilter = usePersonalVaultFilter(
    visible && !isEditing ? remote : null, remotePath,
  );
  const skipVault = vaultFilter.available && excludePersonalVault;

  const compiledIgnoreRules = useMemo(() => {
    if (task?.ignore_rules && !skipVault) {
      const original = taskRuleFields(task.ignore_rules);
      if (original.advancedPatternsText === advancedPatternsText &&
          JSON.stringify([excludedFolders, excludedTypes, customExts]) ===
          JSON.stringify([original.excludedFolders, original.excludedTypes, original.customExts])) {
        return task.ignore_rules;
      }
    }
    const advLines = advancedPatternsText
      .split('\n')
      .map((line) => line.trim())
      .filter(Boolean);
    const normExts = customExts.map(normalizeExtensionTag).filter(Boolean);
    return composeIgnoreRules({
      excludedFolders: skipVault ? [...excludedFolders, ...PERSONAL_VAULT_FOLDERS] : excludedFolders,
      excludedTypes,
      customIgnores: [...normExts, ...advLines],
    });
  }, [task?.ignore_rules, excludedFolders, excludedTypes, customExts, advancedPatternsText, skipVault]);

  const localPathConflict = useMemo(
    () => findLocalPathConflict(localPath, allTasks, targetRemoteId, isEditing ? task?.id : undefined),
    [localPath, allTasks, targetRemoteId, isEditing, task?.id],
  );

  const filterOptions = {
    ignore_rules: compiledIgnoreRules,
    excluded_categories: excludedCategories,
    min_file_size_bytes: Math.max(0, Math.round(minFileSize * FILE_SIZE_UNIT_FACTORS[minFileSizeUnit])),
    max_file_size_bytes: Math.max(0, Math.round(maxFileSize * FILE_SIZE_UNIT_FACTORS[maxFileSizeUnit])),
    normalize_nfc: normalizeNFC,
  };
  const trimmedRemote = remotePath.trim();
  const normalizedRemotePath = trimmedRemote.startsWith('/') ? trimmedRemote : `/${trimmedRemote}`;
  const precheck = useTaskPrecheck({
    ...filterOptions, remote_id: targetRemoteId ?? '', local_path: localPath.trim(),
    remote_path: normalizedRemotePath, mode, task_id: isEditing ? task?.id : undefined,
  }, visible && (isEditing ? showEditPrecheck : createStep === 3));
  const precheckReady = Boolean(precheck.data && !precheck.error && !precheck.isFetching &&
    !precheck.data.remote_path_issues?.some((issue) => issue.severity === 'blocked'));

  const updateTemplates = (next: TaskPolicyTemplate[]) => {
    try {
      saveTaskTemplates(next);
      setTemplates(next);
    } catch {
      notify.error('浏览器无法保存任务策略模板');
    }
  };

  const templateControls = (
    <div className="cs-field">
      <Text strong>策略模板</Text>
      <Space wrap>
        {!isEditing && <Select placeholder="选择本机模板" value={selectedTemplate || undefined}
          optionList={templates.map(({ name }) => ({ value: name, label: name }))}
          onChange={(value) => setSelectedTemplate(String(value ?? ''))} />}
        {!isEditing && <Button disabled={!selectedTemplate} onClick={() => {
          const policy = templates.find(({ name }) => name === selectedTemplate)?.policy;
          if (!policy) return;
          setMode(policy.mode as SyncModeKey);
          setDeletePolicy(policy.deletePolicy);
          setConflictPolicy(policy.conflictPolicy);
          setMirrorDeletePolicy(policy.mirrorDeletePolicy);
          setMirrorAck('');
          setWatchEnabled(policy.watchEnabled);
          setNormalizeNFC(policy.normalizeNFC);
          setExcludedTypes(policy.excludedTypes);
          setExcludedCategories(policy.excludedCategories);
          setCustomExts(policy.customExts);
          setAdvancedPatternsText(policy.advancedPatternsText);
          const min = fileSizeFromBytes(policy.minBytes, 'B');
          const max = fileSizeFromBytes(policy.maxBytes, 'MB');
          setMinFileSize(min.value);
          setMinFileSizeUnit(min.unit);
          setMaxFileSize(max.value);
          setMaxFileSizeUnit(max.unit);
          setStartMode('paused');
        }}>应用模板</Button>}
        {!isEditing && <Button disabled={!selectedTemplate} onClick={() => {
          updateTemplates(templates.filter(({ name }) => name !== selectedTemplate));
          setSelectedTemplate('');
        }}>删除模板</Button>}
      </Space>
      <Space wrap>
        <Input value={templateName} maxLength={80} placeholder="模板名称" aria-label="模板名称" onChange={setTemplateName} />
        <Button disabled={!templateName.trim()} onClick={() => {
          const name = templateName.trim();
          updateTemplates([...templates.filter((template) => template.name !== name), { name, policy: {
            mode, deletePolicy, conflictPolicy, mirrorDeletePolicy, watchEnabled, normalizeNFC,
            excludedTypes, excludedCategories, customExts, advancedPatternsText,
            minBytes: filterOptions.min_file_size_bytes, maxBytes: filterOptions.max_file_size_bytes,
          } }]);
        }}>{templates.some(({ name }) => name === templateName.trim()) ? '更新同名模板' : '保存为模板'}</Button>
      </Space>
      <Text size="small" type="tertiary">模板存于当前浏览器，套用后重新选择任务目录并运行预检。</Text>
    </div>
  );

  useEffect(() => {
    if (!visible || isEditing) return;
    if (wizardBodyRef.current) {
      wizardBodyRef.current.scrollTop = 0;
    }
  }, [visible, isEditing, createStep]);

  const validateFolderStep = (): boolean => {
    const trimmedLocal = localPath.trim();
    const trimmedRemote = remotePath.trim();
    if (!trimmedLocal) {
      notify.warning('请选择或填写本地源目录');
      return false;
    }
    if (localPathConflict) {
      notify.warning(formatLocalPathConflictMessage(localPathConflict, trimmedLocal));
      return false;
    }
    if (!trimmedRemote) {
      notify.warning('请选择或填写远端同步路径');
      return false;
    }
    if (remote?.driver === 'smb' && !trimmedRemote.replace(/^\/+|\/+$/g, '')) {
      notify.warning('SMB 远端路径必须包含共享名称，例如 /ShareName/Backup');
      return false;
    }
    return true;
  };

  const handleNextStep = () => {
    if (createStep === 0) {
      if (!validateFolderStep()) return;
      setCreateStep(1);
      return;
    }
    if (createStep === 1) {
      if (requiresMirrorAck && mirrorAck !== mirrorScope) {
        notify.warning('请确认已了解目标目录的镜像清理和覆盖规则');
        return;
      }
      setCreateStep(2);
      return;
    }
    if (createStep === 2) {
      if (filterOptions.max_file_size_bytes > 0 && filterOptions.min_file_size_bytes > filterOptions.max_file_size_bytes) {
        notify.error('最小文件大小不能大于最大文件大小');
        return;
      }
      setCreateStep(3);
    }
  };

  const handleSave = async () => {
    if (!remote) return;
    if (!isEditing && !precheckReady) return;
    if (!validateFolderStep()) {
      if (isEditing) setActiveTab('folder');
      else setCreateStep(0);
      return;
    }
    if (requiresMirrorAck && mirrorAck !== mirrorScope) {
      notify.warning('请确认已了解目标目录的镜像清理和覆盖规则');
      if (isEditing) setActiveTab('settings');
      else setCreateStep(1);
      return;
    }

    const trimmedLocal = localPath.trim();
    const trimmedRemote = remotePath.trim();
    const normalizedRemotePath = trimmedRemote.startsWith('/')
      ? trimmedRemote
      : `/${trimmedRemote}`;

    const minFileSizeBytes = Math.max(
      0,
      Math.round(minFileSize * FILE_SIZE_UNIT_FACTORS[minFileSizeUnit]),
    );
    const maxFileSizeBytes = Math.max(
      0,
      Math.round(maxFileSize * FILE_SIZE_UNIT_FACTORS[maxFileSizeUnit]),
    );
    if (maxFileSizeBytes > 0 && minFileSizeBytes > maxFileSizeBytes) {
      notify.error('最小文件大小不能大于最大文件大小');
      if (isEditing) setActiveTab('filter');
      else setCreateStep(2);
      return;
    }

    const payload: Partial<SyncTaskItem> = {
      local_path: trimmedLocal,
      remote_path: normalizedRemotePath,
      mode,
      priority,
      delete_policy: mode === 'mirror_download' ? mirrorDeletePolicy : mode === 'mirror_upload' ? 'propagate' : deletePolicy,
      conflict_policy: mode === 'mirror_download' ? 'remote_wins' : mode === 'mirror_upload' ? 'local_wins' : conflictPolicy,
      ignore_rules: compiledIgnoreRules,
      excluded_categories: excludedCategories,
      watch_enabled: watchEnabled,
      scan_interval_sec: Math.max(0, Math.round(scanIntervalSec)),
      delta_interval_sec: Math.max(0, Math.round(deltaIntervalSec)),
      full_scan_interval_sec: Math.max(0, Math.round(fullScanIntervalSec)),
      concurrency: Math.max(1, Math.min(16, Math.round(concurrency))),
      compression_enabled: compressionEnabled,
      compression_mode: compressionEnabled ? compressionMode : '',
      compression_level: compressionEnabled ? Math.round(compressionLevel) : 0,
      normalize_nfc: normalizeNFC,
      bandwidth_up_kbps: Math.max(0, Math.round(bwUpKbps)),
      bandwidth_down_kbps: Math.max(0, Math.round(bwDownKbps)),
      min_file_size_bytes: minFileSizeBytes,
      max_file_size_bytes: maxFileSizeBytes,
      mass_delete_threshold:
        massDeletePct > 0 ? Number((Math.min(100, massDeletePct) / 100).toFixed(2)) : 0,
      mass_delete_min_count: Math.max(1, Math.round(massDeleteMinCount) || 50),
      dir_delete_min_count: Math.max(1, Math.round(dirDeleteMinCount) || 10),
      delete_guard_disabled: deleteGuardDisabled,
    };

    setSaving(true);
    try {
      const saved = task && isEditing
        ? await api.updateTask(task.id, { ...payload, enabled })
        : await api.createTask({ ...payload, remote_id: remote.id, start_mode: startMode });
      if (saved.start_warning) notify.warning(saved.start_warning);
      notify.success(
        isEditing ? `已保存任务「${saved.local_path}」` : `已创建同步任务「${saved.local_path}」`,
      );
      onSaved(saved);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '保存同步任务失败');
    } finally {
      setSaving(false);
    }
  };

  const hasSelectedLocalPath = Boolean(localPath.trim());

  const handleLocalPathChange = (nextPath: string) => {
    if (!isEditing && !copying && nextPath.trim() !== localPath.trim()) {
      setExcludedFolders([]);
    }
    setLocalPath(nextPath);
  };

  const folderSection = (
    <>
      <Row gutter={[12, 12]}>
        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">{mode === 'mirror_download' ? '目标目录' : '源目录'}（本地 NAS 授权目录）*</label>
            {isEditing ? (
              <InputGroup style={{ display: 'flex', width: '100%' }}>
                <Input
                  value={localPath}
                  onChange={handleLocalPathChange}
                  placeholder="请选择本地目录"
                  className="cs-mono"
                  style={{ flex: 1 }}
                />
                <Button
                  theme="light"
                  type="tertiary"
                  onClick={() => setPickerMode('local')}
                >
                  浏览
                </Button>
              </InputGroup>
            ) : (
              <>
                <Input
                  value={localPath}
                  onChange={handleLocalPathChange}
                  placeholder="请选择本地目录"
                  className="cs-mono"
                />
                <FolderPickerModal
                  inline
                  visible
                  mode="local"
                  remoteId={targetRemoteId}
                  remoteName={remote?.name}
                  initialPath={localPath}
                  existingTasks={allTasks}
                  excludeTaskId={isEditing ? task?.id : undefined}
                  onCancel={() => undefined}
                  onSelect={handleLocalPathChange}
                />
              </>
            )}
          </div>
        </Col>

        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">{mode === 'mirror_upload' ? '目标目录' : mode === 'mirror_download' ? '源目录' : '远端路径'}（{remote?.name ?? '云盘'}）*</label>
            {isEditing ? (
              <InputGroup style={{ display: 'flex', width: '100%' }}>
                <Input
                  value={remotePath}
                  onChange={setRemotePath}
                  placeholder="/"
                  className="cs-mono"
                  style={{ flex: 1 }}
                />
                <Button
                  theme="light"
                  type="tertiary"
                  disabled={!remote}
                  onClick={() => setPickerMode('remote')}
                >
                  浏览
                </Button>
              </InputGroup>
            ) : (
              <>
                <Input
                  value={remotePath}
                  onChange={setRemotePath}
                  placeholder="/"
                  className="cs-mono"
                />
                <FolderPickerModal
                  inline
                  visible
                  mode="remote"
                  remoteId={targetRemoteId}
                  remoteName={remote?.name}
                  initialPath={remotePath}
                  existingTasks={allTasks}
                  excludeTaskId={isEditing ? task?.id : undefined}
                  onCancel={() => undefined}
                  onSelect={setRemotePath}
                />
              </>
            )}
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

      {/* Selective Sync Subdirectory Tree */}
      {hasSelectedLocalPath && (
        <div>
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              marginBottom: 6,
              gap: 8,
              flexWrap: 'wrap',
            }}
          >
            <label className="cs-field-label">
              选择性同步（勾选需要同步的子目录）
            </label>
            <Space spacing={6}>
              <Tag size="small" color="grey" type="light">
                已排除 {excludedFolders.length} 个子目录
              </Tag>
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconRefresh />}
                loading={treeLoading}
                onClick={() => void loadRootSubdirs(localPath)}
                aria-label="刷新子目录"
              />
            </Space>
          </div>

          <Card
            bodyStyle={{
              padding: '8px 10px',
              minHeight: 120,
              maxHeight: 200,
              overflowY: 'auto',
            }}
          >
            {treeLoading ? (
              <ListSkeleton rows={4} compact />
            ) : treeError ? (
              <EmptyState
                variant="failure"
                layout="horizontal"
                compact
                title="读取子目录失败"
                description={treeError}
              >
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={<IconRefresh />}
                  onClick={() => void loadRootSubdirs(localPath)}
                >
                  重试
                </Button>
              </EmptyState>
            ) : semiTreeData.length === 0 ? (
              <EmptyState
                variant="noContent"
                layout="horizontal"
                compact
                title="当前本地目录下无子文件夹"
                description="将同步该目录内的全部文件"
              />
            ) : (
              <Tree
                treeData={semiTreeData}
                multiple
                directory
                leafOnly
                checkRelation="related"
                value={checkedTreeKeys}
                expandedKeys={expandedTreeKeys}
                onExpand={(keys) => setExpandedTreeKeys(keys.map(String))}
                loadData={handleLoadTreeNode}
                onChange={handleTreeChange}
              />
            )}
          </Card>

          <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 4 }}>
            取消勾选的子目录会自动以 <Text code size="small">/目录名/</Text> 写入忽略规则，同步时跳过该目录及其中文件。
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
      )}

      {remote?.crypt_enabled && (
        <Banner
          fullMode={false}
          type="info"
          bordered
          closeIcon={null}
          icon={<IconLock />}
          description={
            <Text type="secondary">
              此连接已启用 rclone crypt 端到端加密，本任务将自动继承加密配置（文件名模式：
              <Text code size="small">
                {remote.crypt_config?.filename_encryption || 'standard'}
              </Text>
              ）。
            </Text>
          }
        />
      )}
    </>
  );

  const filterSection = (
    <>
      <TaskFilterTester options={filterOptions} />
      <div className="cs-field">
        <label className="cs-field-label">单文件最小大小</label>
        <Space spacing={10} wrap>
          <InputNumber
            min={0}
            step={1}
            value={minFileSize}
            onChange={(v) => setMinFileSize(Math.max(0, Number(v) || 0))}
            style={{ width: 160 }}
          />
          <Select
            value={minFileSizeUnit}
            onChange={(v) => {
              const nextUnit = String(v) as FileSizeUnit;
              setMinFileSize((value) => convertFileSizeUnit(value, minFileSizeUnit, nextUnit));
              setMinFileSizeUnit(nextUnit);
            }}
            optionList={FILE_SIZE_UNIT_OPTIONS}
            style={{ width: 90 }}
          />
          <Text size="small" type="tertiary">
            0 表示不限制；设为 1 B 可跳过 0B 空文件
          </Text>
        </Space>
      </div>

      <div className="cs-field">
        <label className="cs-field-label">单文件最大限制</label>
        <Space spacing={10} wrap>
          <InputNumber
            min={0}
            step={1}
            value={maxFileSize}
            onChange={(v) => setMaxFileSize(Math.max(0, Number(v) || 0))}
            style={{ width: 160 }}
          />
          <Select
            value={maxFileSizeUnit}
            onChange={(v) => {
              const nextUnit = String(v) as FileSizeUnit;
              setMaxFileSize((value) => convertFileSizeUnit(value, maxFileSizeUnit, nextUnit));
              setMaxFileSizeUnit(nextUnit);
            }}
            optionList={FILE_SIZE_UNIT_OPTIONS}
            style={{ width: 90 }}
          />
          <Text size="small" type="tertiary">
            0 表示不限制，超过此大小的文件将被跳过
          </Text>
        </Space>
      </div>

      <div className="cs-field">
        <label className="cs-field-label">按文件类别排除</label>
        <FileCategoryCheckboxes
          value={excludedCategories}
          onChange={setExcludedCategories}
          enabled={visible}
        />
      </div>

      <div className="cs-field">
        <label className="cs-field-label">排除系统与缓存文件</label>
        <CheckboxGroup
          value={excludedTypes}
          onChange={(vals) => setExcludedTypes(vals as string[])}
          className="cs-grid-2"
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

      <div className="cs-field">
        <label className="cs-field-label">自定义排除扩展名（输入后按回车添加）</label>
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
          header={`高级自定义规则（.gitignore 语法 · 当前共 ${compiledIgnoreRules.length} 条自定义规则${excludedCategories.length > 0 ? ` · 另排除 ${excludedCategories.length} 个文件类别` : ''}）`}
          itemKey="advanced"
        >
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <TextArea
              rows={4}
              className="cs-mono"
              value={advancedPatternsText}
              onChange={setAdvancedPatternsText}
              placeholder={'每行一条 gitignore 风格规则，例如：\ncache/\n*.part\n!important.tmp'}
            />
            <div>
              <Text size="small" type="tertiary" style={{ display: 'block', marginBottom: 4 }}>
                合并后的自定义忽略规则预览（文件类别规则在服务端合并，排在这些规则之前，可用 ! 规则重新包含个别文件）：
              </Text>
              <pre className="cs-code">
                {compiledIgnoreRules.length > 0 ? compiledIgnoreRules.join('\n') : '(无忽略规则)'}
              </pre>
            </div>
          </div>
        </Collapse.Panel>
      </Collapse>
    </>
  );

  const settingsSection = (
    <>
      {templateControls}
      {!isEditing && !mirrorMode && (
        <CapabilityRecommendations
          remote={remote}
          current={{ concurrency, conflict_policy: conflictPolicy }}
          onApply={(field, value) => {
            if (field === 'concurrency' && typeof value === 'number') {
              setConcurrency(Math.max(1, Math.min(16, value)));
            } else if (field === 'conflict_policy' && typeof value === 'string') {
              setConflictPolicy(value);
            }
          }}
        />
      )}

      <div><Button size="small" onClick={() => {
        setMode(BACKUP_POLICY.mode);
        setDeletePolicy(BACKUP_POLICY.delete_policy);
        setConflictPolicy(BACKUP_POLICY.conflict_policy);
      }}>使用安全备份预设</Button></div>

      <div className="cs-field">
        <label className="cs-field-label">同步方向</label>
        <RadioGroup
          type="pureCard"
          value={mode}
          onChange={(e) => {
            const selected = e.target.value as SyncModeKey;
            if (selected === 'upload_only' && mode !== selected) setDeletePolicy(BACKUP_POLICY.delete_policy);
            setMode(selected);
          }}
          className="cs-grid-3"
        >
          {(['download_only', 'upload_only', 'bidirectional', 'mirror_upload', 'mirror_download'] as const).map((key) => (
            <Radio
              key={key}
              value={key}
              extra={SYNOLOGY_MODE_LABELS[key].desc}
              style={{ width: '100%' }}
            >
              {SYNOLOGY_MODE_LABELS[key].label}
            </Radio>
          ))}
        </RadioGroup>
      </div>

      {mirrorMode && (
        <MirrorModeNotice
          upload={mode === 'mirror_upload'}
          localPath={localPath}
          remotePath={remotePath}
          checked={mirrorAck === mirrorScope}
          onChange={requiresMirrorAck ? (checked) => setMirrorAck(checked ? mirrorScope : '') : undefined}
        />
      )}
      {mode === 'mirror_download' && (
        <div className="cs-field">
          <label className="cs-field-label">多余文件处理方式</label>
          <Select
            value={mirrorDeletePolicy}
            onChange={(value) => setMirrorDeletePolicy(String(value ?? 'trash_local'))}
            optionList={MIRROR_LOCAL_DELETE_OPTIONS}
            style={{ width: '100%' }}
          />
        </div>
      )}
      {!mirrorMode && <Row gutter={[12, 12]}>
        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">删除策略</label>
            <Select
              value={deletePolicy}
              onChange={(v) => setDeletePolicy(String(v ?? 'propagate'))}
              style={{ width: '100%' }}
              optionList={Object.entries(DELETE_POLICY_LABELS).filter(([key]) =>
                mode !== 'upload_only' || key !== 'trash_local' || deletePolicy === key
              ).map(([k, label]) => ({
                value: k,
                label,
              }))}
            />
          </div>
        </Col>

        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">冲突处理</label>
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
        </Col>
      </Row>}
      {mode === 'upload_only' && deletePolicy !== 'ignore_delete' && (
        <Banner type="warning" fullMode={false} closeIcon={null} description="删除 NAS 文件会同步删除云端副本。" />
      )}
      {isEditing && <TaskPolicyExamples mode={mode} deletion={mode === 'mirror_download' ? mirrorDeletePolicy : deletePolicy} conflict={conflictPolicy} />}

      <Card
        style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
        bodyStyle={{
          padding: '10px 12px',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 12,
          flexWrap: 'wrap',
        }}
      >
        <Space spacing={10}>
          <Switch size="small" checked={watchEnabled} onChange={setWatchEnabled} />
          <div>
            <Text strong style={{ display: 'block' }}>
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
      </Card>

      <Collapse>
        <Collapse.Panel header="高级设置：任务级轮询覆盖" itemKey="task-interval-overrides">
          <Text size="small" type="tertiary" style={{ display: 'block', marginBottom: 12 }}>
            默认值为 0，表示跟随所属连接的处理周期（当前 {remote?.polling_interval_sec ?? '—'} 秒）；
            只有特殊任务才需要单独覆盖。
          </Text>
          <Row gutter={[12, 12]}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">定时轮询间隔（秒）</label>
                <InputNumber
                  min={0}
                  max={86400}
                  step={60}
                  value={scanIntervalSec}
                  placeholder="0 = 跟随连接"
                  onChange={(v) => {
                    const next = Math.max(0, Number(v) || 0);
                    setScanIntervalSec(next > 0 && next < 10 ? 10 : next);
                  }}
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  {mirrorMode ? '镜像同步按此间隔全量核对两端目录。' : '无增量接口的双向/下载同步或未开启实时监听时生效。'}
                </Text>
              </div>
            </Col>

            {!mirrorMode && <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">增量轮询间隔（秒）</label>
                <InputNumber
                  min={0}
                  max={86400}
                  step={30}
                  value={deltaIntervalSec}
                  placeholder="0 = 跟随连接"
                  onChange={(v) => {
                    const next = Math.max(0, Number(v) || 0);
                    setDeltaIntervalSec(next > 0 && next < 10 ? 10 : next);
                  }}
                  style={{ width: '100%' }}
                />
              </div>
            </Col>}

            {!mirrorMode && <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">全量校验间隔（秒）</label>
                <InputNumber
                  min={0}
                  max={2592000}
                  step={3600}
                  value={fullScanIntervalSec}
                  placeholder="0 = 跟随全局设置"
                  onChange={(v) => {
                    const next = Math.max(0, Number(v) || 0);
                    setFullScanIntervalSec(next > 0 && next < 10 ? 10 : next);
                  }}
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  每隔该周期强制执行一次完整的远端目录树校验（忽略目录缓存）；
                  0 表示跟随「全局设置」中的全量重扫周期。
                </Text>
              </div>
            </Col>}
          </Row>
        </Collapse.Panel>
      </Collapse>

      <div className="cs-field">
        <label className="cs-field-label">任务优先级</label>
        <RadioGroup
          type="button"
          buttonSize="small"
          disabled={hasCustomTaskOrder}
          value={priority}
          onChange={(e) => setPriority(e.target.value as 'high' | 'medium' | 'low')}
        >
          <Radio value="high">高</Radio>
          <Radio value="medium">中</Radio>
          <Radio value="low">低</Radio>
        </RadioGroup>
        <Text size="small" type="tertiary">
          {hasCustomTaskOrder
            ? '此连接按任务列表中的拖拽顺序分配执行槽位，请在任务列表中调整同步顺序。'
            : '同一存储连接按高、中、低优先级分配执行槽位，同优先级先到先执行。'}
        </Text>
      </div>

      <Row gutter={[12, 12]}>
        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">并发传输数（1 ~ 16）</label>
            <InputNumber
              min={1}
              max={16}
              value={concurrency}
              onChange={(v) => setConcurrency(Math.max(1, Math.min(16, Number(v) || driverConcurrency)))}
              style={{ width: '100%' }}
            />
          </div>
        </Col>

        <Col xs={24} sm={12}>
          <div className="cs-field">
            <div className="cs-field-header">
              <label className="cs-field-label">任务上传 / 下载限速（KB/s）</label>
              <Text size="small" type="tertiary" className="cs-mono">
                ↑ {formatSpeedLimitHint(bwUpKbps)} · ↓ {formatSpeedLimitHint(bwDownKbps)}
              </Text>
            </div>
            <Row gutter={6}>
              <Col span={12}>
                <InputNumber
                  min={0}
                  step={256}
                  value={bwUpKbps}
                  onChange={(v) => setBwUpKbps(Math.max(0, Number(v) || 0))}
                  placeholder="上传 KB/s"
                  style={{ width: '100%' }}
                />
              </Col>
              <Col span={12}>
                <InputNumber
                  min={0}
                  step={256}
                  value={bwDownKbps}
                  onChange={(v) => setBwDownKbps(Math.max(0, Number(v) || 0))}
                  placeholder="下载 KB/s"
                  style={{ width: '100%' }}
                />
              </Col>
            </Row>
          </div>
        </Col>
      </Row>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">客户端压缩</label>
          <Switch
            size="small"
            checked={compressionEnabled}
            disabled={isEditing && Boolean(task?.last_sync_at)}
            onChange={setCompressionEnabled}
          />
        </div>
        <Text size="small" type="tertiary">
          使用上游 rclone compress 布局压缩上传内容，可与客户端加密叠加。任务首次同步后不能切换压缩布局或模式，只能调整压缩级别。
        </Text>
        {compressionEnabled && (
          <Row gutter={[12, 12]} style={{ marginTop: 10 }}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">压缩算法</label>
                <Select
                  style={{ width: '100%' }}
                  value={compressionMode}
                  disabled={isEditing && Boolean(task?.last_sync_at)}
                  optionList={[
                    { value: 'gzip', label: 'gzip（兼容性优先）' },
                    { value: 'zstd', label: 'zstd（速度与压缩率更均衡）' },
                  ]}
                  onChange={(value) => {
                    const mode = value === 'zstd' ? 'zstd' : 'gzip';
                    setCompressionMode(mode);
                    setCompressionLevel(0);
                  }}
                />
              </div>
            </Col>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">压缩级别</label>
                <InputNumber
                  style={{ width: '100%' }}
                  value={compressionLevel}
                  min={compressionMode === 'zstd' ? 0 : -2}
                  max={compressionMode === 'zstd' ? 4 : 9}
                  step={1}
                  onChange={(value) => {
                    const next = Number(value) || 0;
                    setCompressionLevel(
                      compressionMode === 'zstd'
                        ? Math.max(0, Math.min(4, next))
                        : Math.max(-2, Math.min(9, next)),
                    );
                  }}
                />
                <Text size="small" type="tertiary">
                  0 表示使用算法默认级别。gzip 可用 -2、-1、0–9；zstd 可用 0–4。
                </Text>
              </div>
            </Col>
          </Row>
        )}
      </div>

      {(remote?.crypt_enabled || compressionEnabled) && (
        <Banner
          fullMode={false}
          type="info"
          bordered
          closeIcon={null}
          description="大文件中断恢复：下载支持从已下载位置 Range 续传；加密上传在支持分片续传的驱动上可跨重启继续，否则中断后需整文件重传；压缩上传受流式压缩格式限制，中断后需整文件重传。"
        />
      )}

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">NFD 文件名规范化为 NFC</label>
          <Switch
            size="small"
            checked={normalizeNFC}
            onChange={setNormalizeNFC}
          />
        </div>
        <Text size="small" type="tertiary">
          将 macOS 等系统产生的 NFD 分解字符路径规范化为 NFC 逻辑路径用于比对、去重与新文件写入，同时保留现有本地/远端原始路径的读写兼容；若同目录同时存在仅 NFC/NFD 编码不同的同名文件将报错拦截。
        </Text>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">删除保护总开关</label>
          <Switch
            size="small"
            checked={!deleteGuardDisabled}
            onChange={(checked) => setDeleteGuardDisabled(!checked)}
          />
        </div>
        <Text size="small" type="tertiary">
          {deleteGuardDisabled
            ? '已关闭：批量删除熔断、整目录删除保护、首次镜像删除/覆盖确认、配置导入后首次删除确认及未验证空目录的远端删除确认全部停用，计划中的删除与覆盖会直接执行。'
            : '开启：统一启用批量删除熔断、整目录删除保护、首次镜像同步删除/覆盖确认、配置导入后首次删除确认及未验证空目录的远端删除确认。'}
        </Text>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">防误删熔断阈值（%）</label>
          <Text size="small" type="tertiary">
            {deleteGuardDisabled
              ? '总开关已关闭，以下阈值不生效'
              : massDeletePct === 0
                ? '0（将使用默认 50% 保护阈值）'
                : `计划删除至少 ${massDeleteMinCount} 个且超过 ${massDeletePct}% 文件时触发熔断拦截`}
          </Text>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
          <div style={{ flex: 1 }}>
            <Slider
              min={0}
              max={100}
              step={5}
              disabled={deleteGuardDisabled}
              value={massDeletePct}
              onChange={(v) => setMassDeletePct(Number(v) || 0)}
            />
          </div>
          <InputNumber
            size="small"
            min={0}
            max={100}
            step={5}
            disabled={deleteGuardDisabled}
            value={massDeletePct}
            onChange={(v) => setMassDeletePct(Math.max(0, Math.min(100, Number(v) || 0)))}
            style={{ width: 92 }}
            suffix="%"
          />
        </div>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">熔断最小删除数量</label>
          <InputNumber
            size="small"
            min={1}
            max={100000}
            step={10}
            disabled={deleteGuardDisabled}
            value={massDeleteMinCount}
            onChange={(v) => setMassDeleteMinCount(Math.max(1, Math.round(Number(v) || 50)))}
            style={{ width: 120 }}
            suffix="个"
          />
        </div>
        <Text size="small" type="tertiary">
          一次同步计划删除的文件数达到该数量且比例超过上方阈值时才触发熔断，默认 50。
        </Text>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">整目录删除保护（文件数）</label>
          <InputNumber
            size="small"
            min={1}
            max={100000}
            step={1}
            disabled={deleteGuardDisabled}
            value={dirDeleteMinCount}
            onChange={(v) => setDirDeleteMinCount(Math.max(1, Math.round(Number(v) || 10)))}
            style={{ width: 120 }}
            suffix="个"
          />
        </div>
        <Text size="small" type="tertiary">
          一次同步将删除某个子目录下的全部文件，且该目录文件数不少于此值时触发熔断，需确认后才执行，默认 10。
        </Text>
      </div>
    </>
  );

  const currentStepMeta = CREATE_STEPS[createStep] ?? CREATE_STEPS[0];

  const createFooter = (
    <div className="cs-modal-footer">
      {!isMobile && (
        <Text size="small" type="tertiary">
          步骤 {createStep + 1} / {CREATE_STEPS.length} · {currentStepMeta.hint}
        </Text>
      )}
      <Space spacing={8} wrap>
        <Button
          theme="borderless"
          type="tertiary"
          disabled={saving}
          onClick={onCancel}
        >
          取消
        </Button>
        {createStep > 0 && (
          <Button
            theme="light"
            type="tertiary"
            disabled={saving}
            onClick={() => setCreateStep((prev) => Math.max(0, prev - 1))}
          >
            上一步
          </Button>
        )}
        {createStep < CREATE_STEPS.length - 1 ? (
          <Button
            theme="solid"
            type="primary"
            loading={createStep === 0 && vaultFilter.loading}
            disabled={createStep === 0 && Boolean(localPathConflict)}
            onClick={handleNextStep}
          >
            下一步
          </Button>
        ) : (
          <Button
            theme="solid"
            type="primary"
            loading={saving}
            disabled={Boolean(localPathConflict) || !precheckReady}
            onClick={() => void handleSave()}
          >
            创建任务
          </Button>
        )}
      </Space>
    </div>
  );

  const editFooter = (
    <div className="cs-modal-footer">
      <Text size="small" type="tertiary">
        {localPathConflict
          ? formatLocalPathConflictMessage(localPathConflict, localPath)
          : '保存后将立即更新同步任务配置'}
      </Text>
      <Space spacing={8}>
        <Button disabled={saving} onClick={() => {
          setCopying(true);
          setLocalPath('');
          setRemotePath('/');
          setMirrorAck('');
          setStartMode('paused');
          setCreateStep(0);
        }}>复制任务</Button>
        <Button
          theme="borderless"
          type="tertiary"
          disabled={saving}
          onClick={onCancel}
        >
          取消
        </Button>
        <Button
          theme="solid"
          type="primary"
          loading={saving}
          disabled={Boolean(localPathConflict)}
          onClick={() => void handleSave()}
        >
          保存更改
        </Button>
      </Space>
    </div>
  );

  return (
    <>
      <SideSheet
        visible={visible}
        title={
          isEditing
            ? `任务设置 — ${task?.local_path ?? ''}`
            : `新建同步任务${remote ? ` — ${remote.name}` : ''}`
        }
        placement="right"
        width="min(900px, 100vw)"
        className="cs-app-drawer"
        maskClosable={!saving}
        onCancel={saving ? undefined : onCancel}
        footer={isEditing ? editFooter : createFooter}
        bodyStyle={isEditing ? { paddingTop: 4 } : { padding: 0 }}
      >
        {isEditing ? (
          <Tabs type="line" activeKey={activeTab} onChange={setActiveTab}>
            {/* Tab 1: Folder & Selective Sync */}
            <TabPane tab="文件夹" itemKey="folder">
              <div className="cs-modal-tab-body">
                {folderSection}
                {showEditPrecheck ? <TaskPrecheckResult query={precheck} /> : (
                  <div><Button onClick={() => setShowEditPrecheck(true)}>路径预检</Button></div>
                )}
              </div>
            </TabPane>

            {/* Tab 2: File Filter */}
            <TabPane tab="文件过滤" itemKey="filter">
              <div className="cs-modal-tab-body">{filterSection}</div>
            </TabPane>

            {/* Tab 3: Task Settings */}
            <TabPane tab="任务设置" itemKey="settings">
              <div className="cs-modal-tab-body">{settingsSection}</div>
            </TabPane>
          </Tabs>
        ) : (
          <>
            <div className="cs-wizard-steps">
              {isMobile ? (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                  <div
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'space-between',
                      gap: 8,
                    }}
                  >
                    <Text strong>
                      {currentStepMeta.title}
                    </Text>
                    <Text size="small" type="tertiary" className="cs-mono">
                      步骤 {createStep + 1} / {CREATE_STEPS.length}
                    </Text>
                  </div>
                  <Progress
                    percent={Math.round(((createStep + 1) / CREATE_STEPS.length) * 100)}
                    size="small"
                    aria-label={`新建任务步骤 ${createStep + 1} / ${CREATE_STEPS.length}`}
                  />
                </div>
              ) : (
                <Steps current={createStep} size="small" type="basic">
                  {CREATE_STEPS.map((item) => (
                    <Steps.Step key={item.key} title={item.title} />
                  ))}
                </Steps>
              )}
            </div>

            <Spin spinning={saving} tip="正在创建同步任务…">
              <div ref={wizardBodyRef} className="cs-wizard-body">
                {createStep === 0 && folderSection}
                {createStep === 1 && settingsSection}
                {createStep === 2 && filterSection}
                {createStep === 3 && <>
                  <TaskPolicyExamples mode={mode} deletion={mode === 'mirror_download' ? mirrorDeletePolicy : deletePolicy} conflict={conflictPolicy} />
                  <TaskPrecheckResult query={precheck} />
                  <TaskStartOptions value={startMode} onChange={setStartMode} />
                </>}
              </div>
            </Spin>
          </>
        )}
      </SideSheet>

      <FolderPickerModal
        visible={pickerMode !== null}
        mode={pickerMode === 'remote' ? 'remote' : 'local'}
        remoteId={targetRemoteId}
        remoteName={remote?.name}
        initialPath={pickerMode === 'remote' ? remotePath : localPath}
        title={pickerMode === 'remote' ? '选择云端远端目录' : '选择本地 NAS 授权目录'}
        existingTasks={allTasks}
        excludeTaskId={isEditing ? task?.id : undefined}
        onCancel={() => setPickerMode(null)}
        onSelect={(picked) => {
          if (pickerMode === 'remote') {
            setRemotePath(picked);
          } else {
            handleLocalPathChange(picked);
          }
          setPickerMode(null);
        }}
      />
    </>
  );
}
