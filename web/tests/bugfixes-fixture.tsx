import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import App from '../src/App';
import type { DriverKey } from '../src/lib/format';
import type { RemoteItem, SyncTaskItem } from '../src/lib/api';
import { useWSStore } from '../src/lib/ws';
import TaskPlanModal from '../src/components/modals/TaskPlanModal';
import AuditHistoryModal from '../src/components/modals/AuditHistoryModal';
import TaskListTab from '../src/components/tabs/TaskListTab';
import CreateConnectionWizard from '../src/components/wizard/CreateConnectionWizard';
import ReauthRemoteModal from '../src/components/modals/ReauthRemoteModal';
import TaskTransferSafetyModal from '../src/components/modals/TaskTransferSafetyModal';
import AutomaticBackupPanel from '../src/components/modals/AutomaticBackupPanel';

const root = createRoot(document.getElementById('root')!);
const client = new QueryClient({
  defaultOptions: {
    queries: { retry: false, staleTime: Infinity },
  },
});

const noop = () => {};

interface ShowOptions {
  id?: string;
  remote?: Partial<RemoteItem>;
  task?: SyncTaskItem | null;
  tasks?: SyncTaskItem[];
  visible?: boolean;
  planId?: string;
  taskId?: string;
  initialDriver?: DriverKey | null;
  view?: 'trash' | 'capacity';
}

const counters = { savedCalls: 0, createdCalls: 0, cancelCalls: 0, changedCalls: 0 };

function makeRemote(id = 'r1', overrides: Partial<RemoteItem> = {}): RemoteItem {
  return {
    id,
    name: overrides.name ?? id,
    driver: 'webdav',
    config: { url: 'https://dav.example.com/dav' },
    status: 'ready',
    proxy_url: '',
    crypt_enabled: false,
    rate_limit_qps: 0,
    bandwidth_up_kbps: 0,
    bandwidth_down_kbps: 0,
    polling_interval_sec: 60,
    last_error: '',
    created_at: 0,
    updated_at: 0,
    ...overrides,
  };
}

function makeTask(id = 't1', remoteId = 'r1', overrides: Partial<SyncTaskItem> = {}): SyncTaskItem {
  return {
    id,
    remote_id: remoteId,
    local_path: `/vol1/${id}`,
    remote_path: `/${id}`,
    mode: 'bidirectional',
    delete_policy: 'trash_local',
    conflict_policy: 'keep_both_rename_local',
    ignore_rules: [],
    watch_enabled: true,
    concurrency: 2,
    enabled: true,
    status: 'idle',
    created_at: 100,
    updated_at: 100,
    ...overrides,
  };
}

function show(panel: string, options: ShowOptions = {}) {
  const id = options.id ?? options.remote?.id ?? 'r1';
  const remote = makeRemote(id, options.remote);
  const task = options.task === undefined ? makeTask('t1', id) : options.task;
  const tasks = options.tasks ?? (task ? [task] : []);

  const panels: Record<string, JSX.Element | null> = {
    none: null,
    app: <App />,
    taskPlan: (
      <TaskPlanModal
        taskId={options.taskId ?? 't1'}
        planId={options.planId ?? 'plan-1'}
        title="确认同步计划"
        onClose={() => { counters.cancelCalls += 1; }}
        onDiscarded={noop}
      />
    ),
    taskList: (
      <TaskListTab
        remote={remote}
        tasks={tasks}
        setApprovalTaskId={noop}
        onRefresh={noop}
        onCreateTask={noop}
        onEditTask={noop}
      />
    ),
    auditHistory: (
      <AuditHistoryModal
        visible={options.visible ?? true}
        task={task}
        onClose={() => { counters.cancelCalls += 1; }}
        onChanged={() => { counters.changedCalls += 1; }}
      />
    ),
    wizard: (
      <CreateConnectionWizard
        visible={options.visible ?? true}
        initialDriver={options.initialDriver ?? 'webdav'}
        existingRemoteCount={0}
        onCancel={() => { counters.cancelCalls += 1; }}
        onCreated={() => { counters.createdCalls += 1; }}
      />
    ),
    reauth: (
      <ReauthRemoteModal
        visible={options.visible ?? true}
        remote={remote}
        onCancel={() => { counters.cancelCalls += 1; }}
        onSaved={() => { counters.savedCalls += 1; }}
      />
    ),
    transferSafety: task ? (
      <TaskTransferSafetyModal
        task={task}
        view={options.view ?? 'trash'}
        onClose={() => { counters.cancelCalls += 1; }}
        onChanged={() => { counters.changedCalls += 1; }}
      />
    ) : null,
    autoBackup: <AutomaticBackupPanel />,
  };

  root.render(
    <QueryClientProvider client={client}>
      {panels[panel] ?? null}
    </QueryClientProvider>,
  );
}

function resetCounters() {
  counters.savedCalls = 0;
  counters.createdCalls = 0;
  counters.cancelCalls = 0;
  counters.changedCalls = 0;
}

function triggerAuditWSRevision() {
  useWSStore.setState((state) => ({ auditRevision: state.auditRevision + 1 }));
}

Object.assign(window, { show, client, counters, resetCounters, triggerAuditWSRevision });
