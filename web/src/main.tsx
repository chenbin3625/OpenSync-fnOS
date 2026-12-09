import React from 'react';
import ReactDOM from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Button, Card, Empty, LocaleProvider, Typography } from '@douyinfe/semi-ui';
import { IllustrationFailure, IllustrationFailureDark } from '@douyinfe/semi-illustrations';
import zh_CN from '@douyinfe/semi-ui/lib/es/locale/source/zh_CN';
import '@douyinfe/semi-ui/dist/css/semi.min.css';
import './styles.css';
import App from './App';

const THEME_STORAGE_KEY = 'opensync-theme';

function initTheme(): void {
  let preferDark = false;
  try {
    const saved = window.localStorage.getItem(THEME_STORAGE_KEY);
    preferDark =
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
  document.documentElement.setAttribute('data-theme', preferDark ? 'dark' : 'light');
  document.documentElement.style.colorScheme = preferDark ? 'dark' : 'light';
  document.documentElement.removeAttribute('data-booting');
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
            height: '100vh',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'center',
            padding: 24,
            backgroundColor: 'var(--semi-color-bg-0)',
          }}
        >
          <Card style={{ width: '100%', maxWidth: 640 }}>
            <Empty
              image={<IllustrationFailure style={{ width: 136, height: 136 }} />}
              darkModeImage={<IllustrationFailureDark style={{ width: 136, height: 136 }} />}
              title="界面渲染异常"
              description={this.state.error.message || '发生了未预期的渲染错误'}
            >
              <div style={{ display: 'flex', flexDirection: 'column', gap: 12, alignItems: 'center', width: '100%' }}>
                <Button theme="solid" type="primary" onClick={() => window.location.reload()}>
                  重新加载页面
                </Button>
                {this.state.error.stack && (
                  <Typography.Paragraph
                    type="tertiary"
                    size="small"
                    className="cs-code"
                    style={{ width: '100%', maxHeight: 200, overflowY: 'auto', textAlign: 'left' }}
                  >
                    {this.state.error.stack}
                  </Typography.Paragraph>
                )}
              </div>
            </Empty>
          </Card>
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
