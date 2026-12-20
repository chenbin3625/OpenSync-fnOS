import React from 'react';
import ReactDOM from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Button, Card, Empty, LocaleProvider, Typography } from '@douyinfe/semi-ui';
import zh_CN from '@douyinfe/semi-ui/lib/es/locale/source/zh_CN';
import { initTheme } from './lib/theme';
import './styles.css';
import App from './App';

declare global {
  interface Window {
    __OPENSYNC_CLEAR_BOOT_LISTENERS__?: () => void;
  }
}

initTheme();

function BootFailureIcon(): JSX.Element {
  return (
    <svg
      width="96"
      height="96"
      viewBox="0 0 96 96"
      fill="none"
      aria-hidden="true"
    >
      <circle cx="48" cy="48" r="40" fill="var(--semi-color-danger-light-default)" />
      <circle cx="48" cy="48" r="28" stroke="var(--semi-color-danger)" strokeWidth="4" />
      <path d="M38 38L58 58M58 38L38 58" stroke="var(--semi-color-danger)" strokeWidth="4" strokeLinecap="round" />
    </svg>
  );
}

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
              image={<BootFailureIcon />}
              darkModeImage={<BootFailureIcon />}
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

const rootEl = document.getElementById('root')!;
ReactDOM.createRoot(rootEl).render(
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
window.__OPENSYNC_CLEAR_BOOT_LISTENERS__?.();
