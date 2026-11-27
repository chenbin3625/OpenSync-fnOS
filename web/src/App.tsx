import { useEffect, useMemo, useRef, useState } from 'react';
import { Navigate, Route, Routes, useLocation, useNavigate } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Badge, Button, Layout, Nav, Tag, Tooltip, Typography } from '@douyinfe/semi-ui';
import {
  IconActivity,
  IconChevronLeft,
  IconChevronRight,
  IconCloud,
  IconHome,
  IconMoon,
  IconSetting,
  IconSun,
  IconSync,
} from '@douyinfe/semi-icons';
import { api } from './lib/api';
import { notify } from './lib/notify';
import { useWSStore } from './lib/ws';
import { isInFnOSIframe, openFnOSAppSettings } from './lib/fnosSdk';
import DashboardPage from './pages/DashboardPage';
import TasksPage from './pages/TasksPage';
import RemotesPage from './pages/RemotesPage';
import ActivityPage from './pages/ActivityPage';
import SettingsPage from './pages/SettingsPage';

const { Sider, Header, Content } = Layout;
const { Text } = Typography;

const THEME_STORAGE_KEY = 'fn-cloudsync-theme';

interface RouteMeta {
  key: string;
  path: string;
  label: string;
  title: string;
}

const ROUTES: RouteMeta[] = [
  { key: '/', path: '/', label: '同步总览', title: '同步总览' },
  { key: '/tasks', path: '/tasks', label: '同步任务', title: '同步任务' },
  { key: '/remotes', path: '/remotes', label: '网盘管理', title: '网盘管理' },
  { key: '/activity', path: '/activity', label: '冲突与日志', title: '冲突与日志' },
  { key: '/settings', path: '/settings', label: '系统设置', title: '系统设置' },
];

export default function App() {
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const [collapsed, setCollapsed] = useState<boolean>(() => window.innerWidth < 900);
  const [darkMode, setDarkMode] = useState<boolean>(
    () => document.body.getAttribute('theme-mode') === 'dark',
  );

  const wsStatus = useWSStore((s) => s.status);
  const lastAlert = useWSStore((s) => s.lastAlert);
  const clearAlert = useWSStore((s) => s.clearAlert);

  const hasConnectedOnceRef = useRef(false);
  const prevWsStatusRef = useRef(wsStatus);
  const warnedNoRootsRef = useRef(false);

  const { data: sysInfo } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
    refetchInterval: 30_000,
  });

  useEffect(() => {
    useWSStore.getState().connect();
  }, []);

  useEffect(() => {
    const onResize = () => {
      if (window.innerWidth < 840) {
        setCollapsed(true);
      }
    };
    window.addEventListener('resize', onResize);
    return () => window.removeEventListener('resize', onResize);
  }, []);

  // Global Toast notifications for WebSocket connection transitions
  useEffect(() => {
    const prev = prevWsStatusRef.current;
    prevWsStatusRef.current = wsStatus;

    if (wsStatus === 'connected') {
      if (hasConnectedOnceRef.current && prev !== 'connected') {
        notify.success('实时推送连接已恢复', { id: 'ws-status', duration: 2.5 });
      }
      hasConnectedOnceRef.current = true;
    } else if (wsStatus === 'disconnected' && hasConnectedOnceRef.current && prev === 'connected') {
      notify.warning('实时推送连接已断开，正在自动重连…', { id: 'ws-status', duration: 4 });
    }
  }, [wsStatus]);

  // Global Toast notifications for live WebSocket alerts across all pages
  useEffect(() => {
    if (!lastAlert) return;

    const alert = lastAlert;
    clearAlert();

    if (alert.type === 'conflict.new') {
      queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      notify.warning(
        <span>
          {alert.message}{' '}
          <Text link size="small" onClick={() => navigate('/activity')}>
            查看冲突
          </Text>
        </span>,
        { duration: 5 },
      );
      return;
    }

    if (alert.type === 'remote.alert') {
      queryClient.invalidateQueries({ queryKey: ['remotes'] });
      queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      notify.error(
        <span>
          {alert.message}{' '}
          <Text link size="small" onClick={() => navigate('/remotes')}>
            前往检查
          </Text>
        </span>,
        { duration: 6 },
      );
      return;
    }

    notify.error(alert.message, { duration: 5 });
  }, [lastAlert, clearAlert, navigate, queryClient]);

  // One-time Toast reminder when no shared folders are authorized in fnOS
  useEffect(() => {
    if (!sysInfo || warnedNoRootsRef.current) return;
    const roots = sysInfo.fnos?.authorized_roots ?? [];
    if (roots.length === 0) {
      warnedNoRootsRef.current = true;
      const inIframe = isInFnOSIframe();
      notify.warning(
        <span>
          尚未授权本地共享目录，请先在 fnOS 应用设置中添加目录
          {inIframe && (
            <>
              {' '}
              <Text
                link
                size="small"
                onClick={async () => {
                  const ok = await openFnOSAppSettings();
                  if (!ok) {
                    notify.warning('未能唤起应用设置，请从桌面「应用中心 → 云盘同步 → 应用设置」手动打开');
                  }
                }}
              >
                打开设置
              </Text>
            </>
          )}
        </span>,
        { id: 'fnos-no-roots', duration: 6 },
      );
    }
  }, [sysInfo]);

  const toggleTheme = () => {
    const next = !darkMode;
    setDarkMode(next);
    if (next) {
      document.body.setAttribute('theme-mode', 'dark');
    } else {
      document.body.removeAttribute('theme-mode');
    }
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, next ? 'dark' : 'light');
    } catch {
      // ignore storage failure
    }
  };

  const activeRoute = useMemo(() => {
    return ROUTES.find((r) => r.path === location.pathname) ?? ROUTES[0];
  }, [location.pathname]);

  const openConflicts = sysInfo?.db.open_conflicts ?? 0;

  const wsBadgeMeta = useMemo(() => {
    if (wsStatus === 'connected') {
      return { color: 'green' as const, label: '实时在线' };
    }
    if (wsStatus === 'connecting') {
      return { color: 'amber' as const, label: '连接中' };
    }
    return { color: 'red' as const, label: '已断开' };
  }, [wsStatus]);

  const navItems = useMemo(
    () => [
      { itemKey: '/', text: '同步总览', icon: <IconHome /> },
      { itemKey: '/tasks', text: '同步任务', icon: <IconSync /> },
      { itemKey: '/remotes', text: '网盘管理', icon: <IconCloud /> },
      {
        itemKey: '/activity',
        text:
          openConflicts > 0 && !collapsed ? (
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              冲突与日志
              <Badge count={openConflicts} type="danger" />
            </span>
          ) : (
            '冲突与日志'
          ),
        icon:
          openConflicts > 0 && collapsed ? (
            <Badge dot type="danger">
              <IconActivity />
            </Badge>
          ) : (
            <IconActivity />
          ),
      },
      { itemKey: '/settings', text: '系统设置', icon: <IconSetting /> },
    ],
    [openConflicts, collapsed],
  );

  return (
    <Layout className="fn-app-layout">
      <Sider
        className="fn-sider"
        style={{
          width: collapsed ? 'var(--fn-sidebar-collapsed)' : 'var(--fn-sidebar-width)',
          transition: 'width 0.18s ease',
        }}
      >
        <div className={`fn-sider-brand ${collapsed ? 'collapsed' : ''}`}>
          <div className="fn-brand-logo" aria-hidden="true">
            <IconCloud size="default" />
          </div>
          {!collapsed && (
            <div className="fn-brand-text">
              <span className="fn-brand-title">云盘同步</span>
              <span className="fn-brand-sub">fn-cloudsync</span>
            </div>
          )}
        </div>

        <div className="fn-sider-nav">
          <Nav
            isCollapsed={collapsed}
            style={{ width: '100%', height: '100%', borderRight: 'none' }}
            selectedKeys={[activeRoute.key]}
            items={navItems}
            onSelect={(data) => {
              const target = String(data.itemKey ?? '/');
              if (target !== location.pathname) {
                navigate(target);
              }
            }}
          />
        </div>

        <div className={`fn-sider-footer ${collapsed ? 'collapsed' : ''}`}>
          {!collapsed && <span className="fn-mono">v{sysInfo?.version ?? '0.1.0'}</span>}
          <Tooltip content={collapsed ? '展开侧边栏' : '收起侧边栏'} position="right">
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={collapsed ? <IconChevronRight /> : <IconChevronLeft />}
              onClick={() => setCollapsed((c) => !c)}
              aria-label={collapsed ? '展开侧边栏' : '收起侧边栏'}
            />
          </Tooltip>
        </div>
      </Sider>

      <Layout className="fn-main-layout">
        <Header className="fn-header">
          <div className="fn-header-left">
            <span className="fn-header-title">{activeRoute.title}</span>
          </div>

          <div className="fn-header-right">
            <Tag size="small" color={wsBadgeMeta.color} type="light" style={{ cursor: 'default' }}>
              <span className={`fn-ws-dot ${wsStatus}`} />
              {wsBadgeMeta.label}
            </Tag>

            <Tooltip content={darkMode ? '切换亮色模式' : '切换暗色模式'} position="bottomRight">
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={darkMode ? <IconSun /> : <IconMoon />}
                onClick={toggleTheme}
                aria-label="切换主题"
              />
            </Tooltip>
          </div>
        </Header>

        <Content className="fn-content">
          <Routes>
            <Route path="/" element={<DashboardPage />} />
            <Route path="/tasks" element={<TasksPage />} />
            <Route path="/remotes" element={<RemotesPage />} />
            <Route path="/activity" element={<ActivityPage />} />
            <Route path="/settings" element={<SettingsPage />} />
            <Route path="*" element={<Navigate to="/" replace />} />
          </Routes>
        </Content>
      </Layout>
    </Layout>
  );
}
