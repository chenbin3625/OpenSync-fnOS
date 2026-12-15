import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import App from '../src/App';
import type { RemoteItem, SyncTaskItem } from '../src/lib/api';
import ConnectionSettingsTab from '../src/components/tabs/ConnectionSettingsTab';
import ConnectionHistoryTab from '../src/components/tabs/ConnectionHistoryTab';
import NotificationSettingsPanel from '../src/components/modals/NotificationSettingsPanel';
import GlobalSettingsModal from '../src/components/modals/GlobalSettingsModal';
import ConfigBackupModal, { type ConfigBackupMode } from '../src/components/modals/ConfigBackupModal';
import TaskEditModal from '../src/components/modals/TaskEditModal';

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
  allTasks?: SyncTaskItem[];
  visible?: boolean;
  mode?: ConfigBackupMode;
  initialTab?: 'bandwidth' | 'sync' | 'retention' | 'network' | 'system' | 'notifications';
  onCancel?: () => void;
  onSaved?: () => void;
}

const counters = { cancelCalls: 0, savedCalls: 0 };

function makeRemote(id = 'a', overrides: Partial<RemoteItem> = {}): RemoteItem {
  return {
    id,
    name: overrides.name ?? id,
    driver: 'webdav',
    config: {},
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

function show(panel: string, options: ShowOptions = {}) {
  const id = options.id ?? options.remote?.id ?? 'a';
  const remote = makeRemote(id, options.remote);
  const onCancel = options.onCancel ?? (() => { counters.cancelCalls += 1; });
  const onSaved = options.onSaved ?? (() => { counters.savedCalls += 1; });

  const panels: Record<string, JSX.Element | null> = {
    none: null,
    app: <App />,
    settings: (
      <ConnectionSettingsTab
        key={id}
        remote={remote}
        onSaved={onSaved}
        onOpenReauth={noop}
        onOpenCryptGuide={noop}
      />
    ),
    history: (
      <ConnectionHistoryTab
        key={id}
        remote={remote}
        tasks={options.allTasks ?? []}
        initialSubView="conflicts"
        onInspectConflict={noop}
        onConflictsChanged={noop}
      />
    ),
    notifications: <NotificationSettingsPanel />,
    globalSettings: (
      <GlobalSettingsModal
        visible={options.visible ?? true}
        initialTab={options.initialTab}
        onCancel={onCancel}
        onSaved={onSaved}
      />
    ),
    backup: (
      <ConfigBackupModal
        visible={options.visible ?? true}
        mode={options.mode ?? 'import'}
        onCancel={onCancel}
      />
    ),
    taskEdit: (
      <TaskEditModal
        visible={options.visible ?? true}
        remote={remote}
        task={options.task ?? null}
        allTasks={options.allTasks ?? []}
        onCancel={onCancel}
        onSaved={onSaved}
      />
    ),
  };

  root.render(
    <QueryClientProvider client={client}>
      {panels[panel] ?? null}
    </QueryClientProvider>,
  );
}

function resetCounters() {
  counters.cancelCalls = 0;
  counters.savedCalls = 0;
}

Object.assign(window, { show, client, counters, resetCounters });
