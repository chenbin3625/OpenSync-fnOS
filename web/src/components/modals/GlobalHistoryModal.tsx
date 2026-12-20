import { useState } from 'react';
import { SideSheet, TabPane, Tabs } from '@douyinfe/semi-ui';
import type { ConflictItem, RemoteItem, SyncTaskItem } from '../../lib/api';
import { useViewport } from '../../lib/useViewport';
import ConflictsPanel from '../history/ConflictsPanel';
import SyncRunsPanel from '../history/SyncRunsPanel';
import TransferLogsPanel from '../history/TransferLogsPanel';

export interface GlobalHistoryModalProps {
  visible: boolean;
  remotes: RemoteItem[];
  tasks: SyncTaskItem[];
  conflictCount: number;
  onCancel: () => void;
  onInspectConflict: (conflict: ConflictItem) => void;
  onConflictsChanged: () => void;
}

export default function GlobalHistoryModal({
  visible,
  remotes,
  tasks,
  onCancel,
  onInspectConflict,
  onConflictsChanged,
}: GlobalHistoryModalProps) {
  const { isMobile, isCompact } = useViewport();
  const [activeTab, setActiveTab] = useState<'logs' | 'conflicts' | 'runs'>('logs');

  return (
    <SideSheet
      visible={visible}
      title="全局历史"
      placement="right"
      width={isMobile ? '100%' : 'min(1160px, 92vw)'}
      maskClosable
      className="cs-global-history-drawer"
      onCancel={onCancel}
      bodyStyle={{ paddingTop: 4 }}
    >
      <Tabs
        type="line"
        activeKey={activeTab}
        onChange={(k) => setActiveTab(k as 'logs' | 'conflicts' | 'runs')}
      >
        <TabPane itemKey="logs" tab={isCompact ? '历史' : '文件历史'}>
          <div style={{ paddingTop: 10 }}>
            <TransferLogsPanel
              scope="global"
              active={visible && activeTab === 'logs'}
              remotes={remotes}
              tasks={tasks}
            />
          </div>
        </TabPane>

        <TabPane itemKey="conflicts" tab={isCompact ? '冲突' : '同步冲突'}>
          <div style={{ paddingTop: 10 }}>
            <ConflictsPanel
              scope="global"
              active={visible && activeTab === 'conflicts'}
              remotes={remotes}
              tasks={tasks}
              onInspectConflict={onInspectConflict}
              onConflictsChanged={onConflictsChanged}
            />
          </div>
        </TabPane>

        <TabPane itemKey="runs" tab={isCompact ? '批次' : '执行批次'}>
          <div style={{ paddingTop: 10 }}>
            <SyncRunsPanel
              scope="global"
              active={visible && activeTab === 'runs'}
              remotes={remotes}
              tasks={tasks}
            />
          </div>
        </TabPane>
      </Tabs>
    </SideSheet>
  );
}
