import { useState } from 'react';
import { Button, Select, Space, Typography } from '@douyinfe/semi-ui';
import { useQueries, useQuery } from '@tanstack/react-query';
import { api, request, type RemoteCapabilityReport, type RemoteItem } from '../../lib/api';
import { DRIVER_ORDER } from '../../lib/cloudsync';
import { DRIVER_META, type DriverKey } from '../../lib/format';

const rows = [
  ['rapid_upload', '秒传'], ['upload_resume', '上传续传'], ['hash', '内容哈希'],
  ['delta', '增量扫描'], ['server_move', '服务端移动'], ['quota', '空间配额'],
];

export default function CapabilityComparison({ driver, current, crypt, compression }: {
  driver: DriverKey; current?: RemoteItem | null; crypt?: boolean; compression?: boolean;
}) {
  const [expanded, setExpanded] = useState(false);
  const [other, setOther] = useState('');
  const remotes = useQuery({ queryKey: ['remotes'], queryFn: api.listRemotes, enabled: expanded });
  const candidates = [{ driver, remote: current }, {
    driver: other.startsWith('driver:') ? other.slice(7) as DriverKey : undefined,
    remote: remotes.data?.find((remote) => other === `remote:${remote.id}`),
  }];
  const reports = useQueries({ queries: candidates.map(({ driver: key, remote }) => ({
    queryKey: ['compare-capabilities', remote?.id, remote?.updated_at, key],
    queryFn: ({ signal }: { signal: AbortSignal }) => remote
      ? request<RemoteCapabilityReport>(`api/v1/remotes/${encodeURIComponent(remote.id)}/capabilities?quota=true`, { signal })
      : api.getDriverCapabilities(key!, signal),
    enabled: expanded && Boolean(remote || key), staleTime: 60_000, retry: false,
  })) });

  if (!expanded) return <div><Button size="small" onClick={() => setExpanded(true)}>对比云盘能力</Button></div>;
  return (
    <section className="cs-field" style={{ marginBottom: 12 }} aria-label="对比云盘能力">
      <Space wrap>
        <Select value={other || undefined} onChange={(value) => setOther(String(value ?? ''))} placeholder="选择另一种驱动或连接" aria-label="对比对象"
          optionList={[
            ...(remotes.data ?? []).filter((remote) => remote.id !== current?.id).map((remote) => ({ value: `remote:${remote.id}`, label: `连接 · ${remote.name}` })),
            ...DRIVER_ORDER.map((key) => ({ value: `driver:${key}`, label: `驱动 · ${DRIVER_META[key].label}` })),
          ]} />
        <Button size="small" onClick={() => setExpanded(false)}>收起</Button>
      </Space>
      <div style={{ overflowX: 'auto' }}>
        <table style={{ width: '100%', textAlign: 'left', borderSpacing: '8px 4px' }}>
          <thead><tr><th scope="col">能力</th>{candidates.map(({ driver: key, remote }, index) => (
            <th key={index} scope="col">{remote?.name ?? (key ? DRIVER_META[key].label : '对比对象')}
              <div><Typography.Text size="small" type="tertiary">{reports[index].isFetching ? '查询中' : reports[index].data?.source === 'backend' ? '连接检测' : reports[index].data ? '驱动默认' : '等待选择或查询失败'}</Typography.Text></div>
            </th>
          ))}</tr></thead>
          <tbody>{rows.map(([key, label]) => <tr key={key}><th scope="row">{label}</th>{reports.map((report, index) => {
            const item = report.data?.items.find((entry) => entry.key === key);
            const plannedCrypt = index === 0 && crypt && !current?.crypt_enabled;
            const affected = index === 0 && ((plannedCrypt && ['rapid_upload', 'hash', 'delta'].includes(key)) ||
              (compression && ['upload_resume', 'rapid_upload', 'delta'].includes(key)));
            return <td key={index} title={affected ? '任务当前选择会影响这项能力' : item?.impact}>
              {affected ? '当前配置下停用或受限' : item?.value ?? '未知'}
            </td>;
          })}</tr>)}</tbody>
        </table>
      </div>
      <Typography.Text size="small" type="tertiary">加密影响明文哈希、秒传和增量扫描。压缩影响增量扫描、秒传和上传续传。</Typography.Text>
    </section>
  );
}
