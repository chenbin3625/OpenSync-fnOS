import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Banner, Button, Checkbox, Input, Pagination, SideSheet, Space, Spin, Typography } from '@douyinfe/semi-ui';
import { api, type SyncTaskItem } from '../../lib/api';
import { formatBytes, formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';
import { transferSafetyApi, type TrashItem, type TrashRestoreResult } from '../../lib/transferSafetyApi';
import { useViewport } from '../../lib/useViewport';
import FolderPickerModal from '../FolderPickerModal';

const { Text } = Typography;

interface SafetyModalProps {
  task: SyncTaskItem;
  view: 'trash' | 'capacity';
  onClose: () => void;
  onChanged: () => void;
}

export default function TaskTransferSafetyModal({ task, view, onClose, onChanged }: SafetyModalProps) {
  const { isMobile } = useViewport();
  const queryClient = useQueryClient();
  const [search, setSearch] = useState('');
  const [query, setQuery] = useState('');
  const [offset, setOffset] = useState(0);
  const [selected, setSelected] = useState<string[]>([]);
  const [destination, setDestination] = useState<string | null>(task.mode === 'mirror_download' ? null : '');
  const [selectingFolder, setSelectingFolder] = useState(false);
  const [mirrorConfirmed, setMirrorConfirmed] = useState(false);
  const [paused, setPaused] = useState(task.status === 'paused');
  const [busy, setBusy] = useState(false);
  const [results, setResults] = useState<TrashRestoreResult[]>([]);
  const restoreRequest = useRef<AbortController | null>(null);
  useEffect(() => () => restoreRequest.current?.abort(), []);

  const trash = useQuery({
    queryKey: ['task-trash', task.id, query, offset],
    queryFn: ({ signal }) => transferSafetyApi.trash(task.id, query, offset, signal),
    enabled: view === 'trash',
    retry: false,
  });
  useEffect(() => {
    if (!trash.data || offset <= 0 || trash.data.items.length > 0) return;
    if (trash.data.total <= 0) {
      setOffset(0);
      setSelected([]);
      return;
    }
    const limit = trash.data.limit > 0 ? trash.data.limit : 50;
    const clamped = Math.floor((trash.data.total - 1) / limit) * limit;
    if (clamped !== offset) {
      setOffset(clamped);
      setSelected([]);
    }
  }, [trash.data, offset]);
  const capacity = useQuery({
    queryKey: ['task-capacity', task.id],
    queryFn: ({ signal }) => transferSafetyApi.capacity(task.id, signal),
    enabled: view === 'capacity',
    retry: false,
  });
  const items = trash.data?.items ?? [];
  const chosen = items.filter((item) => selected.includes(item.path));
  const local = task.local_path.replace(/\/+$/, '');
  const mirrorInPlace = task.mode === 'mirror_download' && destination !== null &&
    (destination === '' || destination === local || destination.startsWith(`${local}/`));

  const restore = async () => {
    if (chosen.length === 0 || destination === null) return;
    const controller = new AbortController();
    restoreRequest.current = controller;
    setBusy(true);
    setResults([]);
    try {
      const next = await transferSafetyApi.restore(task.id, chosen, destination, mirrorConfirmed, controller.signal);
      setResults(next);
      const restored = next.filter((item) => item.target).length;
      if (restored > 0) notify.success(`已恢复 ${restored} 个文件`);
    } catch (error) {
      if (!controller.signal.aborted) notify.error(error instanceof Error ? error.message : '恢复失败');
    } finally {
      restoreRequest.current = null;
      setBusy(false);
      setSelected([]);
      void queryClient.invalidateQueries({ queryKey: ['task-trash', task.id] });
    }
  };

  const pauseTask = async () => {
    setBusy(true);
    try {
      await api.pauseTask(task.id);
      setPaused(true);
      onChanged();
    } catch (error) {
      notify.error(error instanceof Error ? error.message : '暂停失败');
    } finally {
      setBusy(false);
    }
  };

  const restoreTargetLabel = (item: TrashItem) => item.original_path || '原路径待确认';
  const activeQuery = view === 'trash' ? trash : capacity;

  return (
    <SideSheet visible title={view === 'trash' ? '本地回收站' : '传输空间'} width={isMobile ? '100%' : 630} onCancel={onClose}>
      <Space vertical align="start" spacing={14} style={{ width: '100%' }}>
        <Text type="secondary" style={{ overflowWrap: 'anywhere' }}>{task.local_path}</Text>
        {activeQuery.error && (
          <Banner type="danger" fullMode={false} closeIcon={null} description={activeQuery.error.message} />
        )}
        {view === 'capacity' ? (
          <>
            <Button onClick={() => void capacity.refetch()} loading={capacity.isFetching}>刷新容量</Button>
            {capacity.data && ([
              ['download', 'NAS 下载根目录所在卷'],
              ['spool', '应用密文暂存卷'],
              ['cloud', '云端配额'],
            ] as const).map(([key, label]) => {
              const reading = capacity.data[key];
              return (
                <Space key={key} vertical align="start" spacing={4}>
                  <Text strong>{label}</Text>
                  <Text>{reading.available_bytes === null
                    ? reading.reason ?? '容量未知'
                    : `可用 ${formatBytes(reading.available_bytes)} · 预留 ${formatBytes(reading.reserved_bytes)}`}</Text>
                </Space>
              );
            })}
            {task.last_error && <Banner type="warning" fullMode={false} closeIcon={null} description={task.last_error} />}
          </>
        ) : (
          <>
            <Space wrap>
              <Input aria-label="搜索回收站" placeholder="搜索文件名或路径" value={search} disabled={busy} onChange={setSearch}
                onEnterPress={() => { setQuery(search); setOffset(0); setSelected([]); }} />
              <Button disabled={busy} onClick={() => { setQuery(search); setOffset(0); setSelected([]); }}>搜索</Button>
              <Button disabled={busy} onClick={() => void trash.refetch()}>刷新</Button>
            </Space>
            {trash.isFetching && <Spin />}
            {trash.isSuccess && items.length === 0 && <Text type="secondary">没有符合条件的回收站文件</Text>}
            {items.length > 0 && (
              <Checkbox disabled={busy} checked={chosen.length === items.length} indeterminate={chosen.length > 0 && chosen.length < items.length}
                onChange={(event) => setSelected(event.target.checked ? items.map((item) => item.path) : [])}>全选本页</Checkbox>
            )}
            <div style={{ width: '100%' }}>
              {items.map((item) => (
                <div key={item.path} style={{ padding: '8px 0', borderBottom: '1px solid var(--semi-color-border)', overflowWrap: 'anywhere' }}>
                  <Checkbox disabled={busy} checked={selected.includes(item.path)}
                    onChange={(event) => setSelected((previous) => event.target.checked ? [...previous, item.path] : previous.filter((path) => path !== item.path))}>
                    {restoreTargetLabel(item)}
                  </Checkbox>
                  {!item.original_path && <div><Text size="small">{item.path}</Text></div>}
                  <Text size="small" type="secondary">{formatBytes(item.size)} · 删除于 {formatTimestamp(item.deleted_at)} · 预计保留至 {formatTimestamp(item.expires_at)}</Text>
                </div>
              ))}
            </div>
            {trash.data && (trash.data.total > trash.data.limit || offset > 0) && (
              <Pagination
                total={trash.data.total}
                pageSize={trash.data.limit}
                currentPage={Math.floor(offset / (trash.data.limit || 50)) + 1}
                onPageChange={(page) => {
                  if (!busy) {
                    setOffset((page - 1) * (trash.data?.limit || 50));
                    setSelected([]);
                  }
                }}
              />
            )}
            {task.mode === 'mirror_download' && (
              <Banner type="warning" fullMode={false} closeIcon={null} description="优先恢复到镜像目录之外。恢复到镜像范围内时，下一次镜像运行可能再次清理这些文件。" />
            )}
            <Space wrap>
              <Button disabled={busy} onClick={() => setSelectingFolder(true)}>选择授权目录</Button>
              {destination !== '' && <Button disabled={busy} onClick={() => setDestination('')}>恢复至原位置</Button>}
              <Text style={{ overflowWrap: 'anywhere' }}>{destination === null ? '请选择镜像范围外的授权目录' : destination || '原位置'}</Text>
            </Space>
            {mirrorInPlace && (
              <Space wrap>
                {!paused && <Button disabled={busy} onClick={() => void pauseTask()}>暂停镜像任务</Button>}
                <Checkbox checked={mirrorConfirmed} disabled={busy} onChange={(event) => setMirrorConfirmed(Boolean(event.target.checked))}>确认镜像范围内恢复风险</Checkbox>
              </Space>
            )}
            {destination === '' && chosen.some((item) => !item.original_path) && <Text type="warning">所选文件的原路径待确认，请选择授权目录。</Text>}
            <Space wrap>
              <Button theme="solid" loading={busy && restoreRequest.current !== null}
                disabled={busy || chosen.length === 0 || destination === null || (destination === '' && chosen.some((item) => !item.original_path)) || (mirrorInPlace && (!paused || !mirrorConfirmed))}
                onClick={() => void restore()}>恢复选中的 {chosen.length} 个文件</Button>
              {restoreRequest.current && <Button onClick={() => restoreRequest.current?.abort()}>取消本批剩余恢复</Button>}
            </Space>
            {results.map((result) => (
              <Text key={result.path} type={result.error ? 'danger' : 'success'} style={{ overflowWrap: 'anywhere' }}>
                {result.error ? `${result.path} · ${result.error}` : `已恢复至 ${result.target}`}
              </Text>
            ))}
            <FolderPickerModal visible={selectingFolder} mode="local" title="选择回收站恢复目录" onCancel={() => setSelectingFolder(false)}
              onSelect={(path) => { setDestination(path); setSelectingFolder(false); setMirrorConfirmed(false); }} />
          </>
        )}
      </Space>
    </SideSheet>
  );
}
