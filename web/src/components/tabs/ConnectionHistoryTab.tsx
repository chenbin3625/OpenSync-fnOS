import { useEffect, useState } from 'react';
import { Radio, RadioGroup } from '@douyinfe/semi-ui';
import type { ConflictItem, RemoteItem, SyncTaskItem } from '../../lib/api';
import { useViewport } from '../../lib/useViewport';
import ConflictsPanel from '../history/ConflictsPanel';
import SyncRunsPanel from '../history/SyncRunsPanel';
import TransferLogsPanel from '../history/TransferLogsPanel';

export type HistorySubView = 'logs' | 'conflicts' | 'runs';

export interface ConnectionHistoryTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  initialSubView?: HistorySubView;
  onInspectConflict: (conflict: ConflictItem) => void;
  onConflictsChanged: () => void;
}

export default function ConnectionHistoryTab({
  remote,
  tasks,
  initialSubView = 'logs',
  onInspectConflict,
  onConflictsChanged,
}: ConnectionHistoryTabProps) {
  const { isCompact } = useViewport();
  const [subView, setSubView] = useState<HistorySubView>(initialSubView);

  useEffect(() => {
    setSubView(initialSubView);
  }, [initialSubView]);

  const switcher = (
    <RadioGroup
      type="button"
      buttonSize="small"
      value={subView}
      onChange={(e) => setSubView(e.target.value as HistorySubView)}
    >
      <Radio value="logs">{isCompact ? '历史' : '文件历史'}</Radio>
      <Radio value="conflicts">{isCompact ? '冲突' : '同步冲突'}</Radio>
      <Radio value="runs">{isCompact ? '批次' : '执行批次'}</Radio>
    </RadioGroup>
  );

  return (
    <div className="cs-stack">
      {subView === 'logs' && (
        <TransferLogsPanel
          key={remote.id}
          scope="connection"
          active={subView === 'logs'}
          remote={remote}
          tasks={tasks}
          headerPrefix={switcher}
        />
      )}

      {subView === 'conflicts' && (
        <ConflictsPanel
          key={remote.id}
          scope="connection"
          active={subView === 'conflicts'}
          remote={remote}
          tasks={tasks}
          onInspectConflict={onInspectConflict}
          onConflictsChanged={onConflictsChanged}
          headerPrefix={switcher}
        />
      )}

      {subView === 'runs' && (
        <SyncRunsPanel
          key={remote.id}
          scope="connection"
          active={subView === 'runs'}
          remote={remote}
          tasks={tasks}
          headerPrefix={switcher}
        />
      )}
    </div>
  );
}
