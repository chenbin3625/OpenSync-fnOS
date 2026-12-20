import { useEffect, useRef, useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { Banner, Button, Input, InputNumber, Space, Switch, Typography } from '@douyinfe/semi-ui';
import { formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';
import { operationsApi } from '../../lib/operationsApi';
import FolderPickerModal from '../FolderPickerModal';

const { Text } = Typography;

function backupStatus(at?: number, changed?: boolean | null): string {
  if (!at) return '暂无记录';
  return `${formatTimestamp(at)} · ${changed == null ? '配置变化未知' : changed ? '配置已变更' : '配置未变更'}`;
}

function normalizeInt(value: unknown): number {
  const num = Number(value);
  return Number.isFinite(num) ? Math.trunc(num) : NaN;
}

export function BackupStatus() {
  const query = useQuery({
    queryKey: ['automatic-backup'],
    queryFn: ({ signal }) => operationsApi.getAutomaticBackup(signal),
  });
  if (query.isPending) return <Text type="secondary">正在读取备份记录…</Text>;
  if (query.isError) return <Text type="danger">无法读取备份记录：{query.error.message}</Text>;
  const status = query.data;
  return (
    <Space vertical align="start" spacing={4}>
      <Text type="secondary">最近导出 · {backupStatus(status.last_export_at, status.changed_since_export)}</Text>
      <Text type="secondary">最近自动备份 · {backupStatus(status.last_success_at, status.changed_since_backup)}</Text>
    </Space>
  );
}

export interface AutomaticBackupPanelProps {
  onBusyChange?: (busy: boolean) => void;
}

export default function AutomaticBackupPanel({ onBusyChange }: AutomaticBackupPanelProps) {
  const query = useQuery({
    queryKey: ['automatic-backup'],
    queryFn: ({ signal }) => operationsApi.getAutomaticBackup(signal),
  });
  const [draft, setDraft] = useState<Partial<{ enabled: boolean; path: string; interval_hours: number; retain: number }>>({});
  const [passphrase, setPassphrase] = useState('');
  const [confirm, setConfirm] = useState('');
  const [adminPassword, setAdminPassword] = useState('');
  const [picking, setPicking] = useState(false);

  const onBusyChangeRef = useRef(onBusyChange);
  onBusyChangeRef.current = onBusyChange;

  const save = useMutation({
    mutationFn: (payload: { enabled: boolean; path: string; interval_hours: number; retain: number; passphrase: string; admin_password: string }) =>
      operationsApi.saveAutomaticBackup(payload),
    onSettled: () => setAdminPassword(''),
    onSuccess: async () => {
      await query.refetch();
      setDraft({}); setPassphrase(''); setConfirm('');
      notify.success('自动备份设置已保存');
    },
    onError: (err) => notify.error(err.message),
  });
  const run = useMutation({
    mutationFn: (password: string) => operationsApi.runAutomaticBackup(password),
    onSuccess: () => notify.success('自动加密备份已写入目录'),
    onError: (err) => notify.error(err.message),
    onSettled: () => { setAdminPassword(''); void query.refetch(); },
  });

  const busy = save.isPending || run.isPending;

  useEffect(() => {
    onBusyChangeRef.current?.(busy);
  }, [busy]);

  useEffect(() => () => {
    onBusyChangeRef.current?.(false);
  }, []);

  if (!query.data) return <Text type={query.isError ? 'danger' : 'secondary'}>{query.error?.message ?? '正在读取自动备份设置…'}</Text>;
  const status = query.data;
  const form = { enabled: status.enabled, path: status.path, interval_hours: status.interval_hours, retain: status.retain, ...draft };
  const intervalHours = normalizeInt(form.interval_hours);
  const retainCount = normalizeInt(form.retain);
  const invalidInterval = !Number.isInteger(intervalHours) || intervalHours < 1 || intervalHours > 720;
  const invalidRetain = !Number.isInteger(retainCount) || retainCount < 1 || retainCount > 100;
  const dirty =
    Boolean(form.enabled) !== Boolean(status.enabled) ||
    (form.path ?? '').trim() !== (status.path ?? '').trim() ||
    intervalHours !== normalizeInt(status.interval_hours) ||
    retainCount !== normalizeInt(status.retain) ||
    Boolean(passphrase || confirm);
  const invalidPassphrase = Boolean(passphrase || confirm) && ([...passphrase].length < 8 || passphrase !== confirm);
  return (
    <Space vertical align="start" style={{ width: '100%' }}>
      <Banner type="info" description="配置备份包含连接凭据、任务和全局设置。同步文件和基线不在备份范围内。恢复口令由本机主密钥加密保存，请另行保存口令以便换机恢复。" />
      <BackupStatus />
      {status.last_error && (
        <Banner type="danger" description={`最近自动备份失败：${status.last_error}`} />
      )}
      <Space><Switch aria-label="启用自动加密备份" disabled={busy} checked={form.enabled} onChange={(enabled) => setDraft((prev) => ({ ...prev, enabled }))} />启用自动加密备份</Space>
      <Space wrap>
        <Text>备份目录</Text><Text type="secondary" style={{ overflowWrap: 'anywhere' }}>{form.path || '请选择授权目录'}</Text>
        <Button size="small" disabled={busy} onClick={() => setPicking(true)}>选择目录</Button>
      </Space>
      <Space wrap>
        <label>周期（小时） <InputNumber aria-label="备份周期" disabled={busy} min={1} max={720} precision={0} value={form.interval_hours} onChange={(value) => setDraft((prev) => ({ ...prev, interval_hours: normalizeInt(value) }))} /></label>
        <label>保留份数 <InputNumber aria-label="保留份数" disabled={busy} min={1} max={100} precision={0} value={form.retain} onChange={(value) => setDraft((prev) => ({ ...prev, retain: normalizeInt(value) }))} /></label>
      </Space>
      {(invalidInterval || invalidRetain) && (
        <Text type="danger">
          {invalidInterval ? '备份周期须为 1–720 的整数小时。' : ''}
          {invalidRetain ? '保留份数须为 1–100 的整数。' : ''}
        </Text>
      )}
      <Input mode="password" aria-label="独立恢复口令" disabled={busy} value={passphrase} onChange={setPassphrase} placeholder={status.passphrase_configured ? '已加密保存，留空保留原口令' : '独立恢复口令，至少 8 个字符'} />
      <Input mode="password" aria-label="确认恢复口令" disabled={busy} value={confirm} onChange={setConfirm} placeholder="再次输入恢复口令" />
      {invalidPassphrase && <Text type="danger">恢复口令至少 8 个字符，两次输入须一致</Text>}
      <Input mode="password" aria-label="fnOS 管理员密码" disabled={busy} value={adminPassword} onChange={setAdminPassword} placeholder="保存设置或立即备份时验证 fnOS 管理员密码" />
      <Space wrap>
        <Button
          theme="solid"
          loading={save.isPending}
          disabled={
            busy ||
            !adminPassword ||
            !dirty ||
            invalidInterval ||
            invalidRetain ||
            invalidPassphrase ||
            (form.enabled && (!form.path || (!passphrase && !status.passphrase_configured)))
          }
          onClick={() =>
            save.mutate({
              enabled: form.enabled,
              path: form.path,
              interval_hours: intervalHours,
              retain: retainCount,
              passphrase,
              admin_password: adminPassword,
            })
          }
        >
          保存自动备份设置
        </Button>
        <Button loading={run.isPending} disabled={busy || !adminPassword || dirty || !status.enabled} onClick={() => run.mutate(adminPassword)}>立即备份</Button>
      </Space>
      {picking && !busy && <FolderPickerModal mode="local" visible initialPath={form.path} title="选择自动备份目录" onCancel={() => setPicking(false)}
        onSelect={(path) => { setDraft((prev) => ({ ...prev, path })); setPicking(false); }} />}
    </Space>
  );
}
