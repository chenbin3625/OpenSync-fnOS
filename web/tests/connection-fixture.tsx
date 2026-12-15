import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import App from '../src/App';
import type { RemoteItem } from '../src/lib/api';
import Settings from '../src/components/tabs/ConnectionSettingsTab';
import History from '../src/components/tabs/ConnectionHistoryTab';
import Notifications from '../src/components/modals/NotificationSettingsPanel';
import Backup from '../src/components/modals/ConfigBackupModal';
import Wizard from '../src/components/wizard/CreateConnectionWizard';

const root = createRoot(document.getElementById('root')!);
const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
const noop = () => {};
function show(panel: string, id = 'a', name = id) {
  const remote: RemoteItem = {
    id, name, driver: 'webdav', config: {}, status: 'ready', proxy_url: '', crypt_enabled: false,
    rate_limit_qps: 0, last_error: '', created_at: 0, updated_at: 0,
  };
  const panels: Record<string, JSX.Element> = {
    app: <App />,
    settings: <Settings key={id} remote={remote} onSaved={noop} onOpenReauth={noop} onOpenCryptGuide={noop} />,
    history: <History key={id} remote={remote} tasks={[]} initialSubView="conflicts" onInspectConflict={noop} onConflictsChanged={noop} />,
    notifications: <Notifications />,
    backup: <Backup visible mode="import" onCancel={noop} />,
    wizard: <Wizard visible initialDriver="webdav" existingRemoteCount={0} onCancel={noop} onCreated={noop} />,
  };
  root.render(<QueryClientProvider client={client}>{panels[panel] ?? null}</QueryClientProvider>);
}
Object.assign(window, { show, client });
