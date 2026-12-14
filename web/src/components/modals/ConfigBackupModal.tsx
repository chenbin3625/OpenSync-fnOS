import { useEffect, useMemo, useState } from 'react';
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
  type ConfigImportPayload,
  type ConfigImportPlan,
  type ConfigImportTaskPlan,
} from '../../lib/api';
import { notify } from '../../lib/notify';
import { getSyncDirectionArrow, SYNOLOGY_MODE_LABELS } from '../../lib/cloudsync';
import { useViewport } from '../../lib/useViewport';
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

function parseFilename(contentDisposition: string, fallback: string): string {
  const match = /filename\*?=(?:UTF-8'')?"?([^";\r\n]+)"?/i.exec(contentDisposition);
  if (!match?.[1]) return fallback;
  try {
    return decodeURIComponent(match[1].trim());
  } catch {
    return match[1].trim();
  }
}

function ExportPanel({ onDone }: { onDone: () => void }) {
  const queryClient = useQueryClient();
  const [adminPassword, setAdminPassword] = useState('');
  const [passphrase, setPassphrase] = useState('');
  const [confirm, setConfirm] = useState('');
  const [includeSettings, setIncludeSettings] = useState(true);
  const [exporting, setExporting] = useState(false);

  const tooShort = passphrase.length > 0 && [...passphrase].length < MIN_PASSPHRASE_LEN;
  const mismatch = confirm.length > 0 && confirm !== passphrase;
  const canExport = adminPassword !== '' && [...passphrase].length >= MIN_PASSPHRASE_LEN && confirm === passphrase;

  const handleExport = async () => {
    setExporting(true);
    try {
      const resp = await fetch(api.configExportUrl(), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ admin_password: adminPassword, passphrase, include_settings: includeSettings }),
      });
      if (!resp.ok) {
        let message = `HTTP ${resp.status}`;
        try {
          const body = (await resp.json()) as { error?: { message?: string } };
          if (body.error?.message) message = body.error.message;
        } catch {
          // non-JSON response
        }
        throw new Error(message);
      }
      const blob = await resp.blob();
      const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
      const filename = parseFilename(resp.headers.get('Content-Disposition') || '', `opensync-config-${stamp}.osbak`);
      const objectUrl = window.URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = objectUrl;
      anchor.download = filename;
      anchor.style.display = 'none';
      document.body.appendChild(anchor);
      anchor.click();
      document.body.removeChild(anchor);
      window.setTimeout(() => window.URL.revokeObjectURL(objectUrl), 1000);
      notify.success(`配置备份已导出：${filename}`);
      void queryClient.invalidateQueries({ queryKey: ['automatic-backup'] });
      onDone();
    } catch (err) {
      notify.error(err instanceof Error ? `导出配置备份失败：${err.message}` : '导出配置备份失败');
    } finally {
      setExporting(false);
    }
  };

  return (
    <Space vertical align="start" spacing="medium" style={{ width: '100%' }}>
      <Banner
        type="info"
        fullMode={false}
        description="备份包含网盘连接凭据、同步任务和可选的全局设置。同步文件和基线不在备份范围内。文件整体使用 Argon2id 和 AES-256-GCM 加密，手动导出采用本次输入的恢复口令。"
      />
      <BackupStatus />
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>fnOS 管理员密码</Text>
        <Input mode="password" value={adminPassword} onChange={setAdminPassword} placeholder="验证管理员身份" />
      </div>
      <div style={{ width: '100%' }}>
        <Text strong style={{ display: 'block', marginBottom: 6 }}>
          备份口令
        </Text>
        <Input
          mode="password"
          value={passphrase}
          onChange={setPassphrase}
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
          placeholder="再次输入口令"
          validateStatus={mismatch ? 'error' : 'default'}
        />
        {mismatch && (
          <Text size="small" type="danger">
            两次输入的口令不一致
          </Text>
        )}
      </div>
      <Checkbox checked={includeSettings} onChange={(e) => setIncludeSettings(Boolean(e.target.checked))}>
        同时导出全局设置（代理、限速、保留策略等）
      </Checkbox>
      <Button
        theme="solid"
        type="primary"
        icon={<IconDownload />}
        disabled={!canExport}
        loading={exporting}
        onClick={() => void handleExport()}
      >
        导出加密备份 (.osbak)
      </Button>
    </Space>
  );
}

function ImportPanel({ onDone }: { onDone: () => void }) {
  const queryClient = useQueryClient();
  const [backup, setBackup] = useState('');
  const [fileName, setFileName] = useState('');
  const [passphrase, setPassphrase] = useState('');
  const [plan, setPlan] = useState<ConfigImportPlan | null>(null);
  const [selectedTasks, setSelectedTasks] = useState<Set<string>>(new Set());
  const [overrides, setOverrides] = useState<Record<string, string>>({});
  const [importSettings, setImportSettings] = useState(false);
  const [checking, setChecking] = useState(false);
  const [importing, setImporting] = useState(false);
  const [error, setError] = useState('');

  const buildPayload = (taskIds?: string[]): ConfigImportPayload => {
    const localPathOverrides: Record<string, string> = {};
    for (const [id, path] of Object.entries(overrides)) {
      if (path.trim()) localPathOverrides[id] = path.trim();
    }
    return {
      backup,
      passphrase,
      local_path_overrides: localPathOverrides,
      ...(taskIds ? { task_ids: taskIds } : {}),
    };
  };

  const applyPlan = (next: ConfigImportPlan, keepSelection: boolean) => {
    const prevReady = new Set(plan?.tasks.filter((t) => t.status === 'ready').map((t) => t.source_id));
    setPlan(next);
    setSelectedTasks((prev) => {
      const ready = next.tasks.filter((t) => t.status === 'ready').map((t) => t.source_id);
      if (!keepSelection) return new Set(ready);
      // Keep the user's choices for tasks that were already importable; select newly fixed ones.
      return new Set(ready.filter((id) => prev.has(id) || !prevReady.has(id)));
    });
  };

  const runPreview = async (keepSelection = false) => {
    setChecking(true);
    setError('');
    try {
      const next = await api.previewConfigImport(buildPayload());
      applyPlan(next, keepSelection);
      if (!keepSelection) setImportSettings(false);
    } catch (err) {
      setPlan(null);
      setError(err instanceof Error ? err.message : '解析配置备份失败');
    } finally {
      setChecking(false);
    }
  };

  const handleFile = async (file: File | undefined) => {
    setPlan(null);
    setError('');
    setOverrides({});
    if (!file) {
      setBackup('');
      setFileName('');
      return;
    }
    setFileName(file.name);
    setBackup(await file.text());
  };

  const handleImport = async () => {
    if (!plan) return;
    setImporting(true);
    setError('');
    try {
      const result = await api.importConfig({
        ...buildPayload([...selectedTasks]),
        import_settings: importSettings,
      });
      const imported = result.tasks.filter((t) => t.status === 'ready').length;
      notify.success(
        `已导入 ${result.remotes.length} 个连接、${imported} 个同步任务${result.settings_imported ? '和全局设置' : ''}。任务处于暂停状态，确认本地目录无误后手动启动。`,
        { duration: 6 },
      );
      void queryClient.invalidateQueries({ queryKey: ['remotes'] });
      void queryClient.invalidateQueries({ queryKey: ['tasks'] });
      if (result.settings_imported) void queryClient.invalidateQueries({ queryKey: ['settings'] });
      onDone();
    } catch (err) {
      setError(err instanceof Error ? err.message : '导入配置失败');
    } finally {
      setImporting(false);
    }
  };

  const toggleTask = (id: string, checked: boolean) => {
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
            setPassphrase(v);
            setPlan(null);
          }}
          placeholder="导出备份时设置的口令"
          onEnterPress={() => {
            if (backup && passphrase) void runPreview();
          }}
        />
      </div>
      {error && <Banner type="danger" fullMode={false} description={error} />}
      <Button
        icon={<IconUpload />}
        disabled={!backup || !passphrase}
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
                          checked={selectedTasks.has(t.source_id)}
                          disabled={!ready}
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
                          onChange={(v) => setOverrides((prev) => ({ ...prev, [t.source_id]: v }))}
                        />
                      )}
                    </div>
                  }
                />
              );
            }}
          />
          {Object.values(overrides).some((v) => v.trim()) && (
            <Button size="small" style={{ marginTop: 8 }} loading={checking} onClick={() => void runPreview(true)}>
              重新检查
            </Button>
          )}

          {plan.has_settings && (
            <div style={{ marginTop: 16 }}>
              <Checkbox checked={importSettings} onChange={(e) => setImportSettings(Boolean(e.target.checked))}>
                同时导入全局设置（会覆盖当前的代理、限速、保留策略等设置）
              </Checkbox>
            </div>
          )}

          <Button
            theme="solid"
            type="primary"
            style={{ marginTop: 16 }}
            disabled={plan.remotes.length === 0 && selectedTasks.size === 0 && !importSettings}
            loading={importing}
            onClick={() => void handleImport()}
          >
            导入 {plan.remotes.length} 个连接、{selectedTasks.size} 个任务
          </Button>
        </div>
      )}
    </Space>
  );
}

export default function ConfigBackupModal({ visible, mode, onCancel }: ConfigBackupModalProps) {
  const { isMobile } = useViewport();
  // Remount panels on every open so passphrases and decrypted previews never linger in state.
  const [session, setSession] = useState(0);
  useEffect(() => {
    if (visible) setSession((n) => n + 1);
  }, [visible]);
  const title = useMemo(() => ({ export: '导出配置备份', import: '从备份导入配置', automatic: '自动加密备份' })[mode], [mode]);

  return (
    <SideSheet
      title={title}
      visible={visible}
      onCancel={onCancel}
      width={isMobile ? '100%' : 560}
      bodyStyle={{ padding: 20 }}
    >
      {visible &&
        (mode === 'export' ? (
          <ExportPanel key={session} onDone={onCancel} />
        ) : mode === 'import' ? (
          <ImportPanel key={session} onDone={onCancel} />
        ) : (
          <AutomaticBackupPanel key={session} />
        ))}
    </SideSheet>
  );
}
