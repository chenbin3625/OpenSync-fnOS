import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Button,
  Input,
  Progress,
  Select,
  SideSheet,
  Space,
  Spin,
  Steps,
  TabPane,
  Tabs,
  Typography,
} from '@douyinfe/semi-ui';
import type { TreeNodeData, Value as TreeValue } from '@douyinfe/semi-ui/lib/es/tree';
import { api, type RemoteItem, type SyncTaskItem } from '../../lib/api';
import {
  PERSONAL_VAULT_FOLDERS,
  composeIgnoreRules,
  findLocalPathConflict,
  formatLocalPathConflictMessage,
  taskRuleFields,
} from '../../lib/cloudsync';
import {
  DEFAULT_NEW_TASK_MODE,
  type SyncModeKey,
  defaultTaskConcurrency,
  isMirrorMode,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { readTaskTemplates, saveTaskTemplates, type TaskPolicyTemplate } from '../../lib/taskTemplates';
import { usePersonalVaultFilter } from '../../lib/usePersonalVaultFilter';
import { useViewport } from '../../lib/useViewport';
import FolderPickerModal from '../FolderPickerModal';
import {
  BACKUP_POLICY,
  TaskPolicyExamples,
  TaskPrecheckResult,
  TaskStartOptions,
  useTaskPrecheck,
  type TaskStartMode,
} from '../TaskCreationOptions';
import TaskFilterSection, {
  FILE_SIZE_UNIT_FACTORS,
  convertFileSizeUnit,
  fileSizeFromBytes,
  normalizeExtensionTag,
  type FileSizeUnit,
} from './TaskFilterSection';
import TaskFolderSection from './TaskFolderSection';
import TaskSettingsSection from './TaskSettingsSection';

const { Text } = Typography;

const MAX_AUTO_EXPAND_ROOTS = 12;
const AUTO_EXPAND_CONCURRENCY = 3;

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
  const hasCustomTaskOrder = useMemo(
    () => allTasks.some((item) => item.remote_id === targetRemoteId && item.sort_order),
    [allTasks, targetRemoteId],
  );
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
  const treeAbortRef = useRef<AbortController | null>(null);
  const localPathRef = useRef(localPath);
  localPathRef.current = localPath;
  const subdirTreeRef = useRef(subdirTree);
  subdirTreeRef.current = subdirTree;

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
  const requiresMirrorAck =
    mirrorMode &&
    (!isEditing ||
      task?.mode !== mode ||
      task.local_path !== localPath.trim() ||
      task.remote_path !== remotePath.trim());

  useEffect(() => {
    if (!visible) {
      treeAbortRef.current?.abort();
      treeAbortRef.current = null;
      setCopying(false);
      return;
    }
    setMirrorAck('');
    setMirrorDeletePolicy(
      task?.mode === 'mirror_download' && task.delete_policy === 'propagate'
        ? 'propagate'
        : 'trash_local',
    );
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
      setMassDeleteMinCount(
        task.mass_delete_min_count && task.mass_delete_min_count > 0
          ? task.mass_delete_min_count
          : 50,
      );
      setDirDeleteMinCount(
        task.dir_delete_min_count && task.dir_delete_min_count > 0 ? task.dir_delete_min_count : 10,
      );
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
    async (nodes: SubdirNode[], basePath: string, requestSeq: number, signal: AbortSignal) => {
      const roots = nodes.filter((node) => node.depth === 0).slice(0, MAX_AUTO_EXPAND_ROOTS);
      if (roots.length === 0) return;
      const results: Array<{ relPath: string; children: SubdirNode[] }> = [];
      let nextIdx = 0;

      const worker = async () => {
        while (nextIdx < roots.length && !signal.aborted && requestSeq === treeRequestSeq.current) {
          const node = roots[nextIdx];
          nextIdx += 1;
          try {
            const res = await api.listFolders(node.fullPath, signal);
            if (signal.aborted || requestSeq !== treeRequestSeq.current) return;
            const children: SubdirNode[] = (res.entries ?? []).map((entry) => ({
              relPath: normalizeRelFolder(basePath, entry.path, `${node.relPath}/${entry.name}`),
              fullPath: entry.path,
              name: entry.name,
              depth: node.depth + 1,
              loaded: true,
            }));
            results.push({ relPath: node.relPath, children });
          } catch {
            // Skip unreadable/aborted subdirectories so lazy expand still works for others.
          }
        }
      };

      const workerCount = Math.min(AUTO_EXPAND_CONCURRENCY, roots.length);
      await Promise.all(Array.from({ length: workerCount }, () => worker()));
      if (signal.aborted || requestSeq !== treeRequestSeq.current || results.length === 0) return;
      setSubdirTree((prev) =>
        results.reduce(
          (tree, item) => updateNodeChildren(tree, item.relPath, item.children),
          prev,
        ),
      );
      setExpandedTreeKeys(
        results.filter((item) => item.children.length > 0).map((item) => item.relPath),
      );
    },
    [],
  );

  const loadRootSubdirs = useCallback(
    async (targetPath: string) => {
      const requestSeq = ++treeRequestSeq.current;
      treeAbortRef.current?.abort();
      const clean = targetPath.trim();
      if (!clean) {
        treeAbortRef.current = null;
        setSubdirTree([]);
        setTreeError('');
        setTreeLoading(false);
        return;
      }
      const controller = new AbortController();
      treeAbortRef.current = controller;
      setTreeLoading(true);
      setTreeError('');
      try {
        const res = await api.listFolders(clean, controller.signal);
        if (controller.signal.aborted || requestSeq !== treeRequestSeq.current) return;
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
          void autoExpandRootSubdirs(nodes, clean, requestSeq, controller.signal);
        }
      } catch (err) {
        if (controller.signal.aborted || requestSeq !== treeRequestSeq.current) return;
        setSubdirTree([]);
        setTreeError(err instanceof Error ? err.message : '读取子目录失败');
      } finally {
        if (!controller.signal.aborted && requestSeq === treeRequestSeq.current) {
          setTreeLoading(false);
        }
      }
    },
    [autoExpandRootSubdirs, isEditing],
  );

  useEffect(() => {
    if (!visible) return;
    treeRequestSeq.current += 1;
    treeAbortRef.current?.abort();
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
    return () => {
      window.clearTimeout(timer);
      treeAbortRef.current?.abort();
    };
  }, [visible, localPath, loadRootSubdirs]);

  const handleLoadTreeNode = useCallback(async (treeNode?: TreeNodeData): Promise<void> => {
    if (!treeNode || !treeNode.key) return;
    const relKey = String(treeNode.key);
    const requestSeq = treeRequestSeq.current;
    const rootAtRequest = localPathRef.current.trim();
    const target = findSubdirNode(subdirTreeRef.current, relKey);
    if (!target || target.loaded || target.depth >= 1) return;
    const signal = treeAbortRef.current?.signal;
    try {
      const res = await api.listFolders(target.fullPath, signal);
      if (
        signal?.aborted ||
        requestSeq !== treeRequestSeq.current ||
        rootAtRequest !== localPathRef.current.trim()
      ) {
        return;
      }
      const children: SubdirNode[] = (res.entries ?? []).map((entry) => ({
        relPath: normalizeRelFolder(
          localPathRef.current.trim(),
          entry.path,
          `${target.relPath}/${entry.name}`,
        ),
        fullPath: entry.path,
        name: entry.name,
        depth: target.depth + 1,
        loaded: true,
      }));
      setSubdirTree((prev) => updateNodeChildren(prev, relKey, children));
    } catch {
      if (
        signal?.aborted ||
        requestSeq !== treeRequestSeq.current ||
        rootAtRequest !== localPathRef.current.trim()
      ) {
        return;
      }
      setSubdirTree((prev) => updateNodeChildren(prev, relKey, []));
    }
  }, []);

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

  const handleTreeChange = useCallback(
    (val?: TreeValue) => {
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
      setExcludedFolders((prev) => {
        const preserved = prev.filter((f) => !loadedRelPathSet.has(f));
        return Array.from(new Set([...preserved, ...nextTreeExcluded]));
      });
    },
    [subdirTree, loadedRelPathSet],
  );

  const vaultFilter = usePersonalVaultFilter(visible && !isEditing ? remote : null, remotePath);
  const skipVault = vaultFilter.available && excludePersonalVault;

  const compiledIgnoreRules = useMemo(() => {
    if (isEditing && task?.ignore_rules && !skipVault) {
      const original = taskRuleFields(task.ignore_rules);
      if (
        original.advancedPatternsText === advancedPatternsText &&
        JSON.stringify([excludedFolders, excludedTypes, customExts]) ===
          JSON.stringify([original.excludedFolders, original.excludedTypes, original.customExts])
      ) {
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
  }, [isEditing, task?.ignore_rules, excludedFolders, excludedTypes, customExts, advancedPatternsText, skipVault]);

  const localPathConflict = useMemo(
    () =>
      findLocalPathConflict(localPath, allTasks, targetRemoteId, isEditing ? task?.id : undefined),
    [localPath, allTasks, targetRemoteId, isEditing, task?.id],
  );

  const minFileSizeBytes = useMemo(
    () => Math.max(0, Math.round(minFileSize * FILE_SIZE_UNIT_FACTORS[minFileSizeUnit])),
    [minFileSize, minFileSizeUnit],
  );
  const maxFileSizeBytes = useMemo(
    () => Math.max(0, Math.round(maxFileSize * FILE_SIZE_UNIT_FACTORS[maxFileSizeUnit])),
    [maxFileSize, maxFileSizeUnit],
  );

  const filterOptions = useMemo(
    () => ({
      ignore_rules: compiledIgnoreRules,
      excluded_categories: excludedCategories,
      min_file_size_bytes: minFileSizeBytes,
      max_file_size_bytes: maxFileSizeBytes,
      normalize_nfc: normalizeNFC,
    }),
    [compiledIgnoreRules, excludedCategories, minFileSizeBytes, maxFileSizeBytes, normalizeNFC],
  );

  const trimmedRemote = remotePath.trim();
  const normalizedRemotePath = trimmedRemote.startsWith('/') ? trimmedRemote : `/${trimmedRemote}`;
  const precheck = useTaskPrecheck(
    {
      ...filterOptions,
      remote_id: targetRemoteId ?? '',
      local_path: localPath.trim(),
      remote_path: normalizedRemotePath,
      mode,
      task_id: isEditing ? task?.id : undefined,
    },
    visible && (isEditing ? showEditPrecheck : createStep === 3),
  );
  const precheckReady = Boolean(
    precheck.data &&
      !precheck.error &&
      !precheck.isFetching &&
      !precheck.data.remote_path_issues?.some((issue) => issue.severity === 'blocked'),
  );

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
        {!isEditing && (
          <Select
            placeholder="选择本机模板"
            value={selectedTemplate || undefined}
            optionList={templates.map(({ name }) => ({ value: name, label: name }))}
            onChange={(value) => setSelectedTemplate(String(value ?? ''))}
          />
        )}
        {!isEditing && (
          <Button
            disabled={!selectedTemplate}
            onClick={() => {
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
            }}
          >
            应用模板
          </Button>
        )}
        {!isEditing && (
          <Button
            disabled={!selectedTemplate}
            onClick={() => {
              updateTemplates(templates.filter(({ name }) => name !== selectedTemplate));
              setSelectedTemplate('');
            }}
          >
            删除模板
          </Button>
        )}
      </Space>
      <Space wrap>
        <Input
          value={templateName}
          maxLength={80}
          placeholder="模板名称"
          aria-label="模板名称"
          onChange={setTemplateName}
        />
        <Button
          disabled={!templateName.trim()}
          onClick={() => {
            const name = templateName.trim();
            updateTemplates([
              ...templates.filter((template) => template.name !== name),
              {
                name,
                policy: {
                  mode,
                  deletePolicy,
                  conflictPolicy,
                  mirrorDeletePolicy,
                  watchEnabled,
                  normalizeNFC,
                  excludedTypes,
                  excludedCategories,
                  customExts,
                  advancedPatternsText,
                  minBytes: filterOptions.min_file_size_bytes,
                  maxBytes: filterOptions.max_file_size_bytes,
                },
              },
            ]);
          }}
        >
          {templates.some(({ name }) => name === templateName.trim()) ? '更新同名模板' : '保存为模板'}
        </Button>
      </Space>
      <Text size="small" type="tertiary">
        模板存于当前浏览器，套用后重新选择任务目录并运行预检。
      </Text>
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
      if (
        filterOptions.max_file_size_bytes > 0 &&
        filterOptions.min_file_size_bytes > filterOptions.max_file_size_bytes
      ) {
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
      delete_policy:
        mode === 'mirror_download'
          ? mirrorDeletePolicy
          : mode === 'mirror_upload'
            ? 'propagate'
            : deletePolicy,
      conflict_policy:
        mode === 'mirror_download'
          ? 'remote_wins'
          : mode === 'mirror_upload'
            ? 'local_wins'
            : conflictPolicy,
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
      const saved =
        task && isEditing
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

  const handleLocalPathChange = useCallback(
    (nextPath: string) => {
      if (!isEditing && nextPath.trim() !== localPathRef.current.trim()) {
        setExcludedFolders([]);
      }
      setLocalPath(nextPath);
    },
    [isEditing],
  );

  const handleReloadTree = useCallback(() => {
    void loadRootSubdirs(localPathRef.current);
  }, [loadRootSubdirs]);

  const handleRemoveOrphanedFolder = useCallback((folder: string) => {
    setExcludedFolders((prev) => prev.filter((item) => item !== folder));
  }, []);

  const handleMinFileSizeUnitChange = useCallback(
    (nextUnit: FileSizeUnit) => {
      setMinFileSize((value) => convertFileSizeUnit(value, minFileSizeUnit, nextUnit));
      setMinFileSizeUnit(nextUnit);
    },
    [minFileSizeUnit],
  );

  const handleMaxFileSizeUnitChange = useCallback(
    (nextUnit: FileSizeUnit) => {
      setMaxFileSize((value) => convertFileSizeUnit(value, maxFileSizeUnit, nextUnit));
      setMaxFileSizeUnit(nextUnit);
    },
    [maxFileSizeUnit],
  );

  const handleApplyBackupPreset = useCallback(() => {
    setMode(BACKUP_POLICY.mode);
    setDeletePolicy(BACKUP_POLICY.delete_policy);
    setConflictPolicy(BACKUP_POLICY.conflict_policy);
  }, []);

  const folderElement = (
    <TaskFolderSection
      isEditing={isEditing}
      mode={mode}
      remote={remote}
      targetRemoteId={targetRemoteId}
      excludeTaskId={isEditing ? task?.id : undefined}
      allTasks={allTasks}
      localPath={localPath}
      remotePath={remotePath}
      localPathConflict={localPathConflict}
      vaultFilterAvailable={vaultFilter.available}
      vaultFilterUnknown={vaultFilter.unknown}
      excludePersonalVault={excludePersonalVault}
      excludedFolders={excludedFolders}
      orphanedExcludedFolders={orphanedExcludedFolders}
      treeLoading={treeLoading}
      treeError={treeError}
      semiTreeData={semiTreeData}
      checkedTreeKeys={checkedTreeKeys}
      expandedTreeKeys={expandedTreeKeys}
      onLocalPathChange={handleLocalPathChange}
      onRemotePathChange={setRemotePath}
      onOpenPicker={setPickerMode}
      onExcludePersonalVaultChange={setExcludePersonalVault}
      onReloadTree={handleReloadTree}
      onExpandTree={setExpandedTreeKeys}
      onLoadTreeNode={handleLoadTreeNode}
      onTreeChange={handleTreeChange}
      onRemoveOrphanedFolder={handleRemoveOrphanedFolder}
    />
  );

  const filterElement = (
    <TaskFilterSection
      visible={visible}
      filterOptions={filterOptions}
      compiledIgnoreRules={compiledIgnoreRules}
      minFileSize={minFileSize}
      minFileSizeUnit={minFileSizeUnit}
      maxFileSize={maxFileSize}
      maxFileSizeUnit={maxFileSizeUnit}
      excludedCategories={excludedCategories}
      excludedTypes={excludedTypes}
      customExts={customExts}
      advancedPatternsText={advancedPatternsText}
      onMinFileSizeChange={setMinFileSize}
      onMinFileSizeUnitChange={handleMinFileSizeUnitChange}
      onMaxFileSizeChange={setMaxFileSize}
      onMaxFileSizeUnitChange={handleMaxFileSizeUnitChange}
      onExcludedCategoriesChange={setExcludedCategories}
      onExcludedTypesChange={setExcludedTypes}
      onCustomExtsChange={setCustomExts}
      onAdvancedPatternsTextChange={setAdvancedPatternsText}
    />
  );

  const settingsElement = (
    <TaskSettingsSection
      templateControls={templateControls}
      isEditing={isEditing}
      mirrorMode={mirrorMode}
      mirrorScope={mirrorScope}
      requiresMirrorAck={requiresMirrorAck}
      mirrorAck={mirrorAck}
      remote={remote}
      task={task}
      localPath={localPath}
      remotePath={remotePath}
      mode={mode}
      mirrorDeletePolicy={mirrorDeletePolicy}
      deletePolicy={deletePolicy}
      conflictPolicy={conflictPolicy}
      watchEnabled={watchEnabled}
      enabled={enabled}
      scanIntervalSec={scanIntervalSec}
      deltaIntervalSec={deltaIntervalSec}
      fullScanIntervalSec={fullScanIntervalSec}
      hasCustomTaskOrder={hasCustomTaskOrder}
      priority={priority}
      driverConcurrency={driverConcurrency}
      concurrency={concurrency}
      bwUpKbps={bwUpKbps}
      bwDownKbps={bwDownKbps}
      compressionEnabled={compressionEnabled}
      compressionMode={compressionMode}
      compressionLevel={compressionLevel}
      normalizeNFC={normalizeNFC}
      deleteGuardDisabled={deleteGuardDisabled}
      massDeletePct={massDeletePct}
      massDeleteMinCount={massDeleteMinCount}
      dirDeleteMinCount={dirDeleteMinCount}
      onApplyBackupPreset={handleApplyBackupPreset}
      onModeChange={setMode}
      onMirrorAckChange={setMirrorAck}
      onMirrorDeletePolicyChange={setMirrorDeletePolicy}
      onDeletePolicyChange={setDeletePolicy}
      onConflictPolicyChange={setConflictPolicy}
      onWatchEnabledChange={setWatchEnabled}
      onEnabledChange={setEnabled}
      onScanIntervalSecChange={setScanIntervalSec}
      onDeltaIntervalSecChange={setDeltaIntervalSec}
      onFullScanIntervalSecChange={setFullScanIntervalSec}
      onPriorityChange={setPriority}
      onConcurrencyChange={setConcurrency}
      onBwUpKbpsChange={setBwUpKbps}
      onBwDownKbpsChange={setBwDownKbps}
      onCompressionEnabledChange={setCompressionEnabled}
      onCompressionModeChange={setCompressionMode}
      onCompressionLevelChange={setCompressionLevel}
      onNormalizeNFCChange={setNormalizeNFC}
      onDeleteGuardDisabledChange={setDeleteGuardDisabled}
      onMassDeletePctChange={setMassDeletePct}
      onMassDeleteMinCountChange={setMassDeleteMinCount}
      onDirDeleteMinCountChange={setDirDeleteMinCount}
    />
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
        <Button theme="borderless" type="tertiary" disabled={saving} onClick={onCancel}>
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
        <Button
          disabled={saving}
          onClick={() => {
            treeAbortRef.current?.abort();
            setCopying(true);
            setLocalPath('');
            setRemotePath('/');
            setExcludedFolders([]);
            setSubdirTree([]);
            setExpandedTreeKeys([]);
            setMirrorAck('');
            setStartMode('paused');
            setCreateStep(0);
          }}
        >
          复制任务
        </Button>
        <Button theme="borderless" type="tertiary" disabled={saving} onClick={onCancel}>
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
        closable={!saving}
        maskClosable={!saving}
        closeOnEsc={!saving}
        onCancel={saving ? undefined : onCancel}
        footer={isEditing ? editFooter : createFooter}
        bodyStyle={isEditing ? { paddingTop: 4 } : { padding: 0 }}
      >
        {isEditing ? (
          <Tabs type="line" activeKey={activeTab} onChange={setActiveTab}>
            {/* Tab 1: Folder & Selective Sync */}
            <TabPane tab="文件夹" itemKey="folder">
              {activeTab === 'folder' && (
                <div className="cs-modal-tab-body">
                  {folderElement}
                  {showEditPrecheck ? (
                    <TaskPrecheckResult query={precheck} />
                  ) : (
                    <div>
                      <Button onClick={() => setShowEditPrecheck(true)}>路径预检</Button>
                    </div>
                  )}
                </div>
              )}
            </TabPane>

            {/* Tab 2: File Filter */}
            <TabPane tab="文件过滤" itemKey="filter">
              {activeTab === 'filter' && <div className="cs-modal-tab-body">{filterElement}</div>}
            </TabPane>

            {/* Tab 3: Task Settings */}
            <TabPane tab="任务设置" itemKey="settings">
              {activeTab === 'settings' && (
                <div className="cs-modal-tab-body">{settingsElement}</div>
              )}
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
                    <Text strong>{currentStepMeta.title}</Text>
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
                {createStep === 0 && folderElement}
                {createStep === 1 && settingsElement}
                {createStep === 2 && filterElement}
                {createStep === 3 && (
                  <>
                    <TaskPolicyExamples
                      mode={mode}
                      deletion={mode === 'mirror_download' ? mirrorDeletePolicy : deletePolicy}
                      conflict={conflictPolicy}
                    />
                    <TaskPrecheckResult query={precheck} />
                    <TaskStartOptions value={startMode} onChange={setStartMode} />
                  </>
                )}
              </div>
            </Spin>
          </>
        )}
      </SideSheet>

      {pickerMode !== null && (
        <FolderPickerModal
          visible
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
      )}
    </>
  );
}
