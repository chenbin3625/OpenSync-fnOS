import { Tag, Tooltip } from '@douyinfe/semi-ui';
import { LOCAL_SCAN_TYPE_META } from '../lib/cloudsync';
import { formatTimestamp } from '../lib/format';

export interface LocalScanTagProps {
  type?: string;
  reason?: string;
  scannedAt?: number;
  /** 在标签文字前加「本地」，用于任务列表等脱离批次上下文的位置 */
  withPrefix?: boolean;
}

/** 展示一次同步的本地扫描类型（增量 / 局部 / 全量），悬停显示触发原因。 */
export default function LocalScanTag({ type, reason, scannedAt, withPrefix }: LocalScanTagProps) {
  if (!type) return null;
  const meta = LOCAL_SCAN_TYPE_META[type] ?? { label: type, color: 'blue' as const };
  const label = withPrefix ? `本地${meta.label}` : meta.label;
  const tip = (
    <div style={{ maxWidth: 320, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
      <div>
        最近一次本地扫描：{meta.label}
        {scannedAt ? `（${formatTimestamp(scannedAt)}）` : ''}
      </div>
      {reason && <div>原因：{reason}</div>}
    </div>
  );
  return (
    <Tooltip content={tip}>
      <Tag size="small" color={meta.color} type="light" style={{ whiteSpace: 'nowrap', cursor: 'help' }}>
        {label}
      </Tag>
    </Tooltip>
  );
}
