import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Checkbox,
  Input,
  List,
  SideSheet,
  Space,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { IconDownload, IconUpload } from '@douyinfe/semi-icons';
import {
  api,
  readDownloadResponse,
  type ConfigImportPayload,
  type ConfigImportPlan,
  type ConfigImportTaskPlan,
} from '../../lib/api';
import { getSyncDirectionArrow, SYNOLOGY_MODE_LABELS } from '../../lib/cloudsync';
import { downloadBlob, parseContentDispositionFilename } from '../../lib/download';
import { notify } from '../../lib/notify';
import AutomaticBackupPanel, { BackupStatus } from './AutomaticBackupPanel';

const { Text } = Typography;

const MIN_PASSPHRASE_LEN = 8;

export type ConfigBackupMode = 'export' | 'import' | 'automatic';

export interface ConfigBackupModalProps {
  visible: boolean;
  mode: ConfigBackupMode;
  onCancel: () => void;
}

const TASK_STATUS_META: Record<ConfigImportTaskPlan['status'], { label: string; color: 'green' | 'orange' | 'red' | 'grey' }> = {
  ready: { label: '可导入', color: 'green' },
  conflict: { label: '路径冲突', color: 'orange' },
  missing_path: { label: '目录不可用', color: 'red' },
  invalid: { label: '无法导入', color: 'red' },
  skipped: { label: '未选择', color: 'grey' },
};

function ExportPanel({
  onDone,
  onBusyChange,
}: {
  onDone: () => void;
  onBusyChange?: (busy: boolean) => void;
}) {
  const queryClient = useQueryClient();
  const [adminPassword, setAdminPassword] = useState('');
  const [passphrase, setPassphrase] = useState('');
  const [confirm, setConfirm] = useState('');
  const [includeSettings, setIncludeSettings] = useState(true);
  const [exporting, setExporting] = useState(false);
  const mountedRef = useRef(true);
  const exportAbortRef = useRef<AbortController | null>(null);
  const onBusyChangeRef = useRef(onBusyChange);
  onBusyChangeRef.current = onBusyChange;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      exportAbortRef.current?.abort();
      onBusyChangeRef.current?.(false);
    };
  }, []);

  useEffect(() => {
    onBusyChangeRef.current?.(exporting);
  }, [exporting]);

  const tooShort = passphrase.length > 0 && [...passphrase].length < MIN_PASSPHRASE_LEN;
  const mismatch = confirm.length > 0 && confirm !== passphrase;
  const canExport = adminPassword !== '' && [...passphrase].length >= MIN_PASSPHRASE_LEN && confirm === passphrase;

  const handleExport = async () => {
    if (exporting) return;
    const controller = new AbortController();
    exportAbortRef.current?.abort();
    exportAbortRef.current = controller;
    setExporting(true);
    onBusyChangeRef.current?.(true);
    try {
      const resp = await fetch(api.configExportUrl(), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ admin_password: adminPassword, passphrase, include_settings: includeSettings }),
        signal: controller.signal,
      });
      const blob = await readDownloadResponse(resp, ['application/json']);
      if (controller.signal.aborted || !mountedRef.current) return;
      const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
      const filename = parseContentDispositionFilename(
        resp.headers.get('Content-Disposition') || '',
        `opensync-config-${stamp}.osbak`,
      );
      downloadBlob(blob, filename);
      notify.success(`配置备份已导出：${filename}`);
      void queryClient.invalidateQueries({ queryKey: ['automatic-backup'] });
      onDone();
    } catch (err) {
      if (controller.signal.aborted || !mountedRef.current) return;
      notify.error(err instanceof Error ? `导出配置备份失败：${err.message}` : '导出配置备份失败');
    } finally {
      if (exportAbortRef.current === controller) {
        exportAbortRef.current = null;
      }
      if (mountedRef.current) setExporting(false);
    }
  };

  return (
    <Space vertical align="start" spacing="medium" style={{ width: '100%' }}>
      <Banner
        type="info"
        fullMode={false}
        description="备份包含网盘连接凭据、同步任务和可选的全局设置与通知推送渠道。同步文件和基线不在备份范围内。文件整体使用 Argon2id 和 AES-256-GCM 加密，手动导出采用本次输入的恢复口令。"
      />
      <BackupStatus />
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>fnOS 管理员密码</Text>
        <Input mode="password" value={adminPassword} onChange={setAdminPassword} disabled={exporting} placeholder="验证管理员身份" />
      </div>
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>
          备份口令
        </Text>
        <Input
          mode="password"
          value={passphrase}
          onChange={setPassphrase}
          disabled={exporting}
          placeholder={`至少 ${MIN_PASSPHRASE_LEN} 个字符`}
          validateStatus={tooShort ? 'error' : 'default'}
        />
        {tooShort && (
          <Text size="small" type="danger">
            口令至少需要 {MIN_PASSPHRASE_LEN} 个字符
          </Text>
        )}
      </div>
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>
          确认口令
        </Text>
        <Input
          mode="password"
          value={confirm}
          onChange={setConfirm}
          disabled={exporting}
          placeholder="再次输入口令"
          validateStatus={mismatch ? 'error' : 'default'}
        />
        {mismatch && (
          <Text size="small" type="danger">
            两次输入的口令不一致
          </Text>
        )}
      </div>
      <Checkbox checked={includeSettings} disabled={exporting} onChange={(e) => setIncludeSettings(Boolean(e.target.checked))}>
        同时导出全局设置与通知渠道（代理、限速、保留策略、推送渠道及凭据）
      </Checkbox>
      <Button
        theme="solid"
        type="primary"
        icon={<IconDownload />}
        disabled={!canExport || exporting}
        loading={exporting}
        onClick={() => void handleExport()}
      >
        导出加密备份 (.osbak)
      </Button>
    </Space>
  );
}

function ImportPanel({
  onDone,
  onBusyChange,
}: {
  onDone: () => void;
  onBusyChange?: (busy: boolean) => void;
}) {
  const queryClient = useQueryClient();
  const [backup, setBackup] = useState('');
  const [fileName, setFileName] = useState('');
  const [passphrase, setPassphrase] = useState('');
  const [plan, setPlan] = useState<ConfigImportPlan | null>(null);
  const [selectedTasks, setSelectedTasks] = useState<Set<string>>(new Set());
  const [overrides, setOverrides] = useState<Record<string, string>>({});
  const [importSettings, setImportSettings] = useState(false);
  const [importNotifications, setImportNotifications] = useState(false);
  const [checking, setChecking] = useState(false);
  const [importing, setImporting] = useState(false);
  const [error, setError] = useState('');

  const mountedRef = useRef(true);
  const planRef = useRef<ConfigImportPlan | null>(null);
  const fileRead = useRef(0);
  const previewAbortRef = useRef<AbortController | null>(null);
  const importAbortRef = useRef<AbortController | null>(null);
  const [checkedPayload, setCheckedPayload] = useState<ConfigImportPayload | null>(null);
  const onBusyChangeRef = useRef(onBusyChange);
  onBusyChangeRef.current = onBusyChange;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      fileRead.current += 1;
      previewAbortRef.current?.abort();
      importAbortRef.current?.abort();
      onBusyChangeRef.current?.(false);
    };
  }, []);

  useEffect(() => {
    onBusyChangeRef.current?.(importing);
  }, [importing]);

  const clearPlan = () => {
    planRef.current = null;
    setPlan(null);
    setSelectedTasks(new Set());
    setImportSettings(false);
    setImportNotifications(false);
  };

  const invalidatePreview = () => {
    previewAbortRef.current?.abort();
    previewAbortRef.current = null;
    setCheckedPayload(null);
    setChecking(false);
    setError('');
  };

  const buildPayload = (): ConfigImportPayload => {
    const localPathOverrides: Record<string, string> = {};
    for (const [id, path] of Object.entries(overrides)) {
      if (path.trim()) localPathOverrides[id] = path.trim();
    }
    return {
      backup,
      passphrase,
      local_path_overrides: localPathOverrides,
    };
  };

  const applyPlan = (next: ConfigImportPlan, keepSelection: boolean) => {
    const prevReady = new Set(
      (planRef.current?.tasks ?? [])
        .filter((t) => t.status === 'ready')
        .map((t) => t.source_id),
    );
    planRef.current = next;
    setPlan(next);
    setSelectedTasks((prev) => {
      const ready = next.tasks.filter((t) => t.status === 'ready').map((t) => t.source_id);
      if (!keepSelection) return new Set(ready);
      // Keep the user's choices for tasks that were already importable; select newly fixed ones.
      return new Set(ready.filter((id) => prev.has(id) || !prevReady.has(id)));
    });
    if (!keepSelection || !next.has_settings) {
      setImportSettings(false);
    }
    if (!keepSelection || !next.has_notifications) {
      setImportNotifications(false);
    }
  };

  const runPreview = async (keepSelection = false) => {
    if (!backup || !passphrase || importing) return;
    previewAbortRef.current?.abort();
    const controller = new AbortController();
    previewAbortRef.current = controller;
    const payload = buildPayload();
    setCheckedPayload(null);
    if (!keepSelection) clearPlan();
    setChecking(true);
    setError('');
    try {
      const next = await api.previewConfigImport(payload, controller.signal);
      if (!mountedRef.current || controller.signal.aborted) return;
      applyPlan(next, keepSelection);
      setCheckedPayload(payload);
    } catch (err) {
      if (!mountedRef.current || controller.signal.aborted) return;
      clearPlan();
      setError(err instanceof Error ? err.message : '解析配置备份失败');
    } finally {
      if (previewAbortRef.current === controller) {
        previewAbortRef.current = null;
      }
      if (mountedRef.current && !controller.signal.aborted) setChecking(false);
    }
  };

  const handleFile = async (file: File | undefined) => {
    const read = ++fileRead.current;
    invalidatePreview();
    clearPlan();
    setOverrides({});
    setBackup('');
    setFileName(file?.name ?? '');
    if (!file) return;
    try {
      const contents = await file.text();
      if (mountedRef.current && read === fileRead.current) setBackup(contents);
    } catch {
      if (mountedRef.current && read === fileRead.current) setError('读取配置备份失败');
    }
  };

  const readyTaskIdSet = useMemo(
    () => new Set((plan?.tasks ?? []).filter((t) => t.status === 'ready').map((t) => t.source_id)),
    [plan],
  );
  const selectedReadyTaskIds = useMemo(
    () => [...selectedTasks].filter((id) => readyTaskIdSet.has(id)),
    [selectedTasks, readyTaskIdSet],
  );
  const effectiveImportSettings = Boolean(plan?.has_settings && importSettings);
  const effectiveImportNotifications = Boolean(plan?.has_notifications && importNotifications);

  const handleImport = async () => {
    if (!plan || !checkedPayload || checking || importing) return;
    importAbortRef.current?.abort();
    const controller = new AbortController();
    importAbortRef.current = controller;
    setImporting(true);
    onBusyChangeRef.current?.(true);
    setError('');
    try {
      const importPayload: ConfigImportPayload = {
        ...checkedPayload,
        task_ids: selectedReadyTaskIds,
        import_settings: effectiveImportSettings,
      };
      if (plan.has_notifications) {
        importPayload.import_notifications = effectiveImportNotifications;
      }
      const result = await api.importConfig(importPayload, controller.signal);
      if (controller.signal.aborted || !mountedRef.current) return;
      const imported = result.tasks.filter((t) => t.status === 'ready').length;
      const extras = [
        ...(result.settings_imported ? ['全局设置'] : []),
        ...(result.notifications_imported ? ['通知配置'] : []),
      ];
      const extraText = extras.length > 0 ? `和${extras.join('、')}` : '';
      notify.success(
        `已导入 ${result.remotes.length} 个连接、${imported} 个同步任务${extraText}。任务处于暂停状态，确认本地目录无误后手动启动。`,
        { duration: 6 },
      );
      void queryClient.invalidateQueries({ queryKey: ['remotes'] });
      void queryClient.invalidateQueries({ queryKey: ['tasks'] });
      if (result.settings_imported) void queryClient.invalidateQueries({ queryKey: ['settings'] });
      if (result.notifications_imported) {
        void queryClient.invalidateQueries({ queryKey: ['notification-settings'] });
        void queryClient.invalidateQueries({ queryKey: ['notification-channels'] });
        void queryClient.invalidateQueries({ queryKey: ['notification-deliveries'] });
      }
      onDone();
    } catch (err) {
      if (!controller.signal.aborted && mountedRef.current) {
        setError(err instanceof Error ? err.message : '导入配置失败');
      }
    } finally {
      if (importAbortRef.current === controller) {
        importAbortRef.current = null;
      }
      if (mountedRef.current) setImporting(false);
    }
  };

  const toggleTask = (id: string, checked: boolean) => {
    if (importing) return;
    setSelectedTasks((prev) => {
      const next = new Set(prev);
      if (checked) next.add(id);
      else next.delete(id);
      return next;
    });
  };

  const blockedCount = plan?.tasks.filter((t) => t.status !== 'ready').length ?? 0;

  return (
    <Space vertical align="start" spacing="medium" style={{ width: '100%' }}>
      <Banner
        type="warning"
        fullMode={false}
        description="导入的同步任务默认暂停。启动后会先做一次全量扫描重建同步基线，首次同步若计划删除任何文件，会暂停并要求你确认删除计划。"
      />
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>
          备份文件
        </Text>
        <input
          type="file"
          disabled={importing}
          accept=".osbak,application/json"
          onChange={(e) => void handleFile(e.target.files?.[0])}
        />
        {fileName && (
          <Text size="small" type="tertiary" style={{ display: 'block' }}>
            已选择：{fileName}
          </Text>
        )}
      </div>
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>
          备份口令
        </Text>
        <Input
          mode="password"
          value={passphrase}
          onChange={(v) => {
            invalidatePreview();
            setPassphrase(v);
            clearPlan();
            setOverrides({});
          }}
          disabled={importing}
          placeholder="导出备份时设置的口令"
          onEnterPress={() => {
            if (backup && passphrase && !checking && !importing) void runPreview();
          }}
        />
      </div>
      {error && <Banner type="danger" fullMode={false} description={error} />}
      <Button
        icon={<IconUpload />}
        disabled={!backup || !passphrase || checking || importing}
        loading={checking && !plan}
        onClick={() => void runPreview()}
      >
        解密并检查
      </Button>

      {plan && (
        <div style={{ width: '100%' }}>
          <Text type="tertiary" size="small" style={{ display: 'block', marginBottom: 8 }}>
            备份来自 OpenSync {plan.app_version || '未知版本'}，导出于{' '}
            {plan.exported_at ? new Date(plan.exported_at * 1000).toLocaleString() : '未知时间'}
          </Text>

          <Text strong style={{ display: 'block', margin: '8px 0' }}>
            网盘连接（{plan.remotes.length}）
          </Text>
          <List
            bordered
            size="small"
            dataSource={plan.remotes}
            emptyContent={<Text type="tertiary">备份中没有网盘连接</Text>}
            renderItem={(r) => (
              <List.Item
                main={
                  <div>
                    <Text strong>{r.name}</Text>{' '}
                    <Tag size="small">{r.driver}</Tag>
                    {r.crypt_enabled && (
                      <Tag size="small" color="violet" style={{ marginLeft: 4 }}>
                        加密
                      </Tag>
                    )}
                    {r.renamed && (
                      <Text size="small" type="warning" style={{ display: 'block' }}>
                        已存在同名连接「{r.original_name}」，导入后重命名为「{r.name}」
                      </Text>
                    )}
                  </div>
                }
              />
            )}
          />

          <Text strong style={{ display: 'block', margin: '16px 0 8px' }}>
            同步任务（{plan.tasks.length}）
          </Text>
          {blockedCount > 0 && (
            <Banner
              type="warning"
              fullMode={false}
              style={{ marginBottom: 8 }}
              description="部分任务的本地目录不存在或与已有任务冲突。可为其填写新的本地目录后点击「重新检查」，或不导入这些任务。"
            />
          )}
          <List
            bordered
            size="small"
            dataSource={plan.tasks}
            emptyContent={<Text type="tertiary">备份中没有同步任务</Text>}
            renderItem={(t) => {
              const meta = TASK_STATUS_META[t.status];
              const ready = t.status === 'ready';
              const fixable = t.status === 'conflict' || t.status === 'missing_path';
              return (
                <List.Item
                  main={
                    <div style={{ minWidth: 0, width: '100%' }}>
                      <Space spacing={6} wrap>
                        <Checkbox
                          checked={ready && selectedTasks.has(t.source_id)}
                          disabled={!ready || importing}
                          onChange={(e) => toggleTask(t.source_id, Boolean(e.target.checked))}
                        />
                        <Tag size="small" color={meta.color}>
                          {meta.label}
                        </Tag>
                        <Text size="small" type="tertiary">
                          {t.remote_name || '未知连接'} · {SYNOLOGY_MODE_LABELS[t.mode]?.short ?? t.mode}
                        </Text>
                      </Space>
                      <Text size="small" style={{ display: 'block', wordBreak: 'break-all', marginTop: 4 }}>
                        {t.local_path} {getSyncDirectionArrow(t.mode)} {t.remote_path}
                      </Text>
                      {t.message && t.status !== 'skipped' && (
                        <Text size="small" type={ready ? 'tertiary' : 'danger'} style={{ display: 'block' }}>
                          {t.message}
                        </Text>
                      )}
                      {(fixable || overrides[t.source_id] !== undefined) && (
                        <Input
                          size="small"
                          style={{ marginTop: 6 }}
                          value={overrides[t.source_id] ?? ''}
                          placeholder={`新的本地目录（原为 ${t.original_local_path}）`}
                          disabled={importing}
                          onChange={(v) => {
                            invalidatePreview();
                            setOverrides((prev) => ({ ...prev, [t.source_id]: v }));
                          }}
                        />
                      )}
                    </div>
                  }
                />
              );
            }}
          />
          {!checkedPayload && (
            <Button
              size="small"
              style={{ marginTop: 8 }}
              disabled={checking || importing}
              loading={checking}
              onClick={() => void runPreview(true)}
            >
              重新检查
            </Button>
          )}

          {plan.has_settings && (
            <div style={{ marginTop: 16 }}>
              <Checkbox
                checked={effectiveImportSettings}
                disabled={importing}
                onChange={(e) => setImportSettings(Boolean(e.target.checked))}
              >
                同时导入全局设置（会覆盖当前的代理、限速、保留策略等设置）
              </Checkbox>
            </div>
          )}

          {plan.has_notifications && (
            <div style={{ marginTop: plan.has_settings ? 8 : 16 }}>
              <Checkbox
                checked={effectiveImportNotifications}
                disabled={importing}
                onChange={(e) => setImportNotifications(Boolean(e.target.checked))}
              >
                {`同时导入通知设置与推送渠道（含 ${plan.notification_channel_count ?? 0} 个渠道，会覆盖当前通知配置）`}
              </Checkbox>
            </div>
          )}

          <Button
            theme="solid"
            type="primary"
            style={{ marginTop: 16 }}
            disabled={
              !checkedPayload ||
              checking ||
              importing ||
              (plan.remotes.length === 0 &&
                selectedReadyTaskIds.length === 0 &&
                !effectiveImportSettings &&
                !effectiveImportNotifications)
            }
            loading={importing}
            onClick={() => void handleImport()}
          >
            导入 {plan.remotes.length} 个连接、{selectedReadyTaskIds.length} 个任务
          </Button>
        </div>
      )}
    </Space>
  );
}

export default function ConfigBackupModal({ visible, mode, onCancel }: ConfigBackupModalProps) {
  // Remount panels on every open/mode switch so passphrases and previews never linger in state.
  const [session, setSession] = useState(0);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    setBusy(false);
    if (visible) {
      setSession((prev) => prev + 1);
    }
  }, [visible, mode]);

  const handleDone = useCallback(() => {
    setBusy(false);
    onCancel();
  }, [onCancel]);

  const title = useMemo(
    () => ({ export: '导出配置备份', import: '从备份导入配置', automatic: '自动加密备份' })[mode],
    [mode],
  );
  const panelKey = `${mode}-${session}`;

  return (
    <SideSheet
      title={title}
      visible={visible}
      placement="right"
      className="cs-app-drawer"
      closable={!busy}
      maskClosable={!busy}
      closeOnEsc={!busy}
      onCancel={busy ? undefined : onCancel}
      width="min(620px, 100vw)"
      bodyStyle={{ padding: 20 }}
    >
      {visible &&
        (mode === 'export' ? (
          <ExportPanel key={panelKey} onDone={handleDone} onBusyChange={setBusy} />
        ) : mode === 'import' ? (
          <ImportPanel key={panelKey} onDone={handleDone} onBusyChange={setBusy} />
        ) : (
          <AutomaticBackupPanel key={panelKey} onBusyChange={setBusy} />
        ))}
    </SideSheet>
  );
}
