import { useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Banner, Button, Checkbox, Input, Pagination, SideSheet, Space, Spin, Typography } from '@douyinfe/semi-ui';
import { api, type SyncTaskItem } from '../../lib/api';
import { formatBytes, formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';
import { transferSafetyApi, type TrashItem, type TrashRestoreResult } from '../../lib/transferSafetyApi';
import FolderPickerModal from '../FolderPickerModal';

const { Text } = Typography;

interface SafetyModalProps {
  task: SyncTaskItem;
  view: 'trash' | 'capacity';
  onClose: () => void;
  onChanged: () => void;
}

export default function TaskTransferSafetyModal({ task, view, onClose, onChanged }: SafetyModalProps) {
  const queryClient = useQueryClient();
  const [search, setSearch] = useState('');
  const [query, setQuery] = useState('');
  const [offset, setOffset] = useState(0);
  const [selected, setSelected] = useState<Set<string>>(() => new Set());
  const [destination, setDestination] = useState<string | null>(task.mode === 'mirror_download' ? null : '');
  const [selectingFolder, setSelectingFolder] = useState(false);
  const [mirrorConfirmed, setMirrorConfirmed] = useState(false);
  const [pausedLocallyForTaskId, setPausedLocallyForTaskId] = useState<string | null>(null);
  const [restoring, setRestoring] = useState(false);
  const [pausing, setPausing] = useState(false);
  const [results, setResults] = useState<TrashRestoreResult[]>([]);
  const mountedRef = useRef(true);
  const restoreRequest = useRef<AbortController | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      restoreRequest.current?.abort();
    };
  }, []);

  useEffect(() => {
    if (task.status === 'paused') {
      setPausedLocallyForTaskId(null);
    }
  }, [task.status]);

  const isPaused = task.status === 'paused' || pausedLocallyForTaskId === task.id;
  const busy = restoring || pausing;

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
      setSelected(new Set());
      return;
    }
    const limit = trash.data.limit > 0 ? trash.data.limit : 50;
    const clamped = Math.floor((trash.data.total - 1) / limit) * limit;
    if (clamped !== offset) {
      setOffset(clamped);
      setSelected(new Set());
    }
  }, [trash.data, offset]);
  const capacity = useQuery({
    queryKey: ['task-capacity', task.id],
    queryFn: ({ signal }) => transferSafetyApi.capacity(task.id, signal),
    enabled: view === 'capacity',
    retry: false,
  });
  const items = trash.data?.items ?? [];
  const chosen = useMemo(
    () => items.filter((item) => selected.has(item.path)),
    [items, selected],
  );
  const local = task.local_path.replace(/\/+$/, '');
  const mirrorInPlace = task.mode === 'mirror_download' && destination !== null &&
    (destination === '' || destination === local || destination.startsWith(`${local}/`));

  const restore = async () => {
    if (chosen.length === 0 || destination === null) return;
    const controller = new AbortController();
    restoreRequest.current = controller;
    setRestoring(true);
    setResults([]);
    try {
      const next = await transferSafetyApi.restore(task.id, chosen, destination, mirrorConfirmed, controller.signal);
      if (!mountedRef.current) return;
      setResults(next);
      const restored = next.filter((item) => item.target).length;
      if (restored > 0) notify.success(`已恢复 ${restored} 个文件`);
    } catch (error) {
      if (!controller.signal.aborted && mountedRef.current) {
        notify.error(error instanceof Error ? error.message : '恢复失败');
      }
    } finally {
      if (restoreRequest.current === controller) {
        restoreRequest.current = null;
      }
      if (mountedRef.current) {
        setRestoring(false);
        setSelected(new Set());
      }
      void queryClient.invalidateQueries({ queryKey: ['task-trash', task.id] });
    }
  };

  const pauseTask = async () => {
    setPausing(true);
    try {
      await api.pauseTask(task.id);
      if (!mountedRef.current) return;
      setPausedLocallyForTaskId(task.id);
      onChanged();
    } catch (error) {
      if (mountedRef.current) {
        notify.error(error instanceof Error ? error.message : '暂停失败');
      }
    } finally {
      if (mountedRef.current) setPausing(false);
    }
  };

  const restoreTargetLabel = (item: TrashItem) => item.original_path || '原路径待确认';
  const activeQuery = view === 'trash' ? trash : capacity;

  return (
    <SideSheet
      visible
      title={view === 'trash' ? '本地回收站' : '传输空间'}
      placement="right"
      className="cs-app-drawer"
      width="min(560px, 100vw)"
      closable={!busy}
      maskClosable={!busy}
      closeOnEsc={!busy}
      onCancel={busy ? undefined : onClose}
    >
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
                onEnterPress={() => { setQuery(search); setOffset(0); setSelected(new Set()); }} />
              <Button disabled={busy} onClick={() => { setQuery(search); setOffset(0); setSelected(new Set()); }}>搜索</Button>
              <Button disabled={busy} onClick={() => void trash.refetch()}>刷新</Button>
            </Space>
            {trash.isFetching && <Spin />}
            {trash.isSuccess && items.length === 0 && <Text type="secondary">没有符合条件的回收站文件</Text>}
            {items.length > 0 && (
              <Checkbox
                disabled={busy}
                checked={chosen.length === items.length}
                indeterminate={chosen.length > 0 && chosen.length < items.length}
                onChange={(event) =>
                  setSelected(event.target.checked ? new Set(items.map((item) => item.path)) : new Set())
                }
              >
                全选本页
              </Checkbox>
            )}
            <div style={{ width: '100%' }}>
              {items.map((item) => (
                <div key={item.path} style={{ padding: '8px 0', borderBottom: '1px solid var(--semi-color-border)', overflowWrap: 'anywhere' }}>
                  <Checkbox
                    disabled={busy}
                    checked={selected.has(item.path)}
                    onChange={(event) =>
                      setSelected((previous) => {
                        const next = new Set(previous);
                        if (event.target.checked) next.add(item.path);
                        else next.delete(item.path);
                        return next;
                      })
                    }
                  >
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
                    setSelected(new Set());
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
                {!isPaused && <Button loading={pausing} disabled={busy} onClick={() => void pauseTask()}>暂停镜像任务</Button>}
                <Checkbox checked={mirrorConfirmed} disabled={busy} onChange={(event) => setMirrorConfirmed(Boolean(event.target.checked))}>确认镜像范围内恢复风险</Checkbox>
              </Space>
            )}
            {destination === '' && chosen.some((item) => !item.original_path) && <Text type="warning">所选文件的原路径待确认，请选择授权目录。</Text>}
            <Space wrap>
              <Button theme="solid" loading={restoring}
                disabled={busy || chosen.length === 0 || destination === null || (destination === '' && chosen.some((item) => !item.original_path)) || (mirrorInPlace && (!isPaused || !mirrorConfirmed))}
                onClick={() => void restore()}>恢复选中的 {chosen.length} 个文件</Button>
              {restoring && <Button onClick={() => restoreRequest.current?.abort()}>取消本批剩余恢复</Button>}
            </Space>
            {results.map((result) => (
              <Text key={result.path} type={result.error ? 'danger' : 'success'} style={{ overflowWrap: 'anywhere' }}>
                {result.error ? `${result.path} · ${result.error}` : `已恢复至 ${result.target}`}
              </Text>
            ))}
            {selectingFolder && !busy && (
              <FolderPickerModal
                visible
                mode="local"
                title="选择回收站恢复目录"
                onCancel={() => setSelectingFolder(false)}
                onSelect={(path) => { setDestination(path); setSelectingFolder(false); setMirrorConfirmed(false); }}
              />
            )}
          </>
        )}
      </Space>
    </SideSheet>
  );
}
