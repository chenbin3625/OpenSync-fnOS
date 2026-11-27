import React from 'react';
import ReactDOM from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { LocaleProvider } from '@douyinfe/semi-ui';
import zh_CN from '@douyinfe/semi-ui/lib/es/locale/source/zh_CN';
import '@douyinfe/semi-ui/dist/css/semi.min.css';
import './styles.css';
import App from './App';

const THEME_STORAGE_KEY = 'fn-cloudsync-theme';

function initTheme(): void {
  try {
    const saved = window.localStorage.getItem(THEME_STORAGE_KEY);
    const preferDark =
      saved === 'dark' ||
      (saved === null && window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
    if (preferDark) {
      document.body.setAttribute('theme-mode', 'dark');
    } else {
      document.body.removeAttribute('theme-mode');
    }
  } catch {
    // ignore storage access errors in sandboxed iframes
  }
}

initTheme();

class RootErrorBoundary extends React.Component<
  { children: React.ReactNode },
  { error: Error | null }
> {
  constructor(props: { children: React.ReactNode }) {
    super(props);
    this.state = { error: null };
  }

  static getDerivedStateFromError(error: Error) {
    return { error };
  }

  render() {
    if (this.state.error) {
      return (
        <div
          style={{
            fontFamily: 'system-ui, sans-serif',
            padding: 24,
            color: 'var(--semi-color-danger)',
          }}
        >
          <h3>界面渲染异常</h3>
          <pre style={{ whiteSpace: 'pre-wrap', fontSize: 12 }}>
            {this.state.error.message}
            {'\n'}
            {this.state.error.stack}
          </pre>
        </div>
      );
    }
    return this.props.children;
  }
}

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: 1,
      refetchOnWindowFocus: false,
      staleTime: 10_000,
    },
  },
});

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    <RootErrorBoundary>
      <LocaleProvider locale={zh_CN}>
        <QueryClientProvider client={queryClient}>
          <App />
        </QueryClientProvider>
      </LocaleProvider>
    </RootErrorBoundary>
  </React.StrictMode>,
);
