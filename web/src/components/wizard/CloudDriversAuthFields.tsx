import { useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  Switch,
  TabPane,
  Tabs,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconRefresh,
  IconSync,
} from '@douyinfe/semi-icons';
import {
  api,
  type AliyunDriveVerifyResult,
  type BaiduPanVerifyResult,
  type Cloud189VerifyResult,
  type Pan115QRStartResult,
  type Pan115VerifyResult,
} from '../../lib/api';
import { formatBytes } from '../../lib/format';
import { notify } from '../../lib/notify';
import type { DriverAuthState } from './CreateConnectionWizard';

const { Text } = Typography;

const SECTION_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

const FIELD_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
};

const FIELD_HEADER_STYLE: React.CSSProperties = {
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'space-between',
  gap: 8,
  flexWrap: 'wrap',
};

const LABEL_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
  display: 'inline-flex',
  alignItems: 'center',
  gap: 6,
};

const HINT_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

export interface CloudDriversAuthFieldsProps {
  driver: 'cloud189' | 'pan115' | 'aliyundrive' | 'baidupan';
  state: DriverAuthState;
  onChange: (patch: Partial<DriverAuthState>) => void;
  proxyUrl?: string;
  isEdit?: boolean;
  active?: boolean;
}

export default function CloudDriversAuthFields({
  driver,
  state,
  onChange,
  proxyUrl,
  isEdit = false,
  active = true,
}: CloudDriversAuthFieldsProps): JSX.Element {
  const onChangeRef = useRef(onChange);
  onChangeRef.current = onChange;

  // Cloud189 verify state
  const [c189Verifying, setC189Verifying] = useState(false);
  const [c189VerifyResult, setC189VerifyResult] = useState<Cloud189VerifyResult | null>(null);

  // Pan115 verify + QR state
  const [p115Verifying, setP115Verifying] = useState(false);
  const [p115VerifyResult, setP115VerifyResult] = useState<Pan115VerifyResult | null>(null);
  const [p115QrSession, setP115QrSession] = useState<Pan115QRStartResult | null>(null);
  const [p115QrStarting, setP115QrStarting] = useState(false);
  const [p115QrStatus, setP115QrStatus] = useState<'idle' | 'waiting' | 'scanned' | 'confirmed' | 'expired' | 'error'>('idle');
  const [p115QrMessage, setP115QrMessage] = useState('');
  const [p115QrRemain, setP115QrRemain] = useState(0);
  const p115SidRef = useRef<string | null>(null);

  // AliyunDrive verify state
  const [aliVerifying, setAliVerifying] = useState(false);
  const [aliVerifyResult, setAliVerifyResult] = useState<AliyunDriveVerifyResult | null>(null);

  // BaiduPan verify state
  const [baiduVerifying, setBaiduVerifying] = useState(false);
  const [baiduVerifyResult, setBaiduVerifyResult] = useState<BaiduPanVerifyResult | null>(null);

  // Cancel any active 115 QR session when unmounting or switching driver/tab
  useEffect(() => {
    return () => {
      if (p115SidRef.current) {
        void api.cancelPan115QR(p115SidRef.current).catch(() => {});
        p115SidRef.current = null;
      }
    };
  }, []);

  // Poll 115 QR status while waiting/scanned
  useEffect(() => {
    if (!active || driver !== 'pan115' || !p115QrSession) return;
    if (p115QrStatus !== 'waiting' && p115QrStatus !== 'scanned') return;

    let cancelled = false;
    const sid = p115QrSession.session_id;

    const timer = window.setInterval(async () => {
      try {
        const res = await api.pollPan115QR(sid);
        if (cancelled) return;
        setP115QrStatus(res.status);
        setP115QrMessage(res.message || '');
        if (res.status === 'confirmed') {
          p115SidRef.current = null;
          onChangeRef.current({
            p115AccessToken: res.access_token || '',
            p115RefreshToken: res.refresh_token || '',
            p115TokenExpiresAt: res.token_expires_at || '',
          });
          notify.success('115 开放平台扫码授权成功，Token 已自动填充');
        } else if (res.status === 'expired') {
          p115SidRef.current = null;
        }
      } catch (err) {
        if (cancelled) return;
        setP115QrStatus('error');
        setP115QrMessage(err instanceof Error ? err.message : '轮询扫码状态失败');
      }
    }, 2200);

    const countdown = window.setInterval(() => {
      setP115QrRemain((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);

    return () => {
      cancelled = true;
      window.clearInterval(timer);
      window.clearInterval(countdown);
    };
  }, [active, driver, p115QrSession, p115QrStatus]);

  const handleStartPan115QR = async () => {
    const cid = state.p115ClientId.trim();
    if (!cid) {
      notify.warning('请先填写 115 开放平台 AppID (client_id)');
      return;
    }
    if (p115SidRef.current) {
      void api.cancelPan115QR(p115SidRef.current).catch(() => {});
      p115SidRef.current = null;
    }
    setP115QrStarting(true);
    setP115QrMessage('');
    try {
      const res = await api.startPan115QR({ client_id: cid, proxy_url: proxyUrl });
      p115SidRef.current = res.session_id;
      setP115QrSession(res);
      setP115QrStatus('waiting');
      setP115QrRemain(res.expires_in || 300);
      setP115QrMessage('请使用 115 App 扫描二维码');
    } catch (err) {
      setP115QrStatus('error');
      setP115QrMessage(err instanceof Error ? err.message : '生成二维码失败');
      notify.error(err instanceof Error ? err.message : '获取 115 扫码二维码失败');
    } finally {
      setP115QrStarting(false);
    }
  };

  const handleVerifyCloud189 = async () => {
    setC189Verifying(true);
    try {
      const res = await api.verifyCloud189({
        username: state.c189Username.trim() || undefined,
        password: state.c189Password || undefined,
        sms_code: state.c189SmsCode.trim() || undefined,
        access_token: state.c189AccessToken.trim() || undefined,
        refresh_token: state.c189RefreshToken.trim() || undefined,
        device_id: state.c189DeviceId.trim() || undefined,
        type: state.c189Type,
        family_id: state.c189FamilyId.trim() || undefined,
        root_folder_id: state.c189RootFolderId.trim() || undefined,
        proxy_url: proxyUrl,
      });
      setC189VerifyResult(res);
      if (res.credentials) {
        const patch: Partial<DriverAuthState> = {};
        if (res.credentials.access_token) patch.c189AccessToken = res.credentials.access_token;
        if (res.credentials.refresh_token) patch.c189RefreshToken = res.credentials.refresh_token;
        if (res.credentials.device_id) patch.c189DeviceId = res.credentials.device_id;
        if (res.credentials.session_key) patch.c189SessionKey = res.credentials.session_key;
        if (res.credentials.session_secret) patch.c189SessionSecret = res.credentials.session_secret;
        if (res.credentials.user_finger) patch.c189UserFinger = res.credentials.user_finger;
        if (res.family_id && !state.c189FamilyId.trim()) patch.c189FamilyId = res.family_id;
        if (Object.keys(patch).length > 0) onChange(patch);
      }
      notify.success('天翼云盘凭证校验成功');
    } catch (err) {
      setC189VerifyResult(null);
      notify.error(err instanceof Error ? err.message : '天翼云盘校验失败');
    } finally {
      setC189Verifying(false);
    }
  };

  const handleVerifyPan115 = async () => {
    setP115Verifying(true);
    try {
      const res = await api.verifyPan115({
        client_id: state.p115ClientId.trim() || undefined,
        client_secret: state.p115ClientSecret.trim() || undefined,
        access_token: state.p115AccessToken.trim() || undefined,
        refresh_token: state.p115RefreshToken.trim() || undefined,
        token_expires_at: state.p115TokenExpiresAt.trim() || undefined,
        root_folder_id: state.p115RootFolderId.trim() || undefined,
        proxy_url: proxyUrl,
      });
      setP115VerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.access_token) patch.p115AccessToken = res.access_token;
      if (res.refresh_token) patch.p115RefreshToken = res.refresh_token;
      if (res.token_expires_at) patch.p115TokenExpiresAt = res.token_expires_at;
      if (Object.keys(patch).length > 0) onChange(patch);
      notify.success('115 网盘开放平台校验成功');
    } catch (err) {
      setP115VerifyResult(null);
      notify.error(err instanceof Error ? err.message : '115 网盘校验失败');
    } finally {
      setP115Verifying(false);
    }
  };

  const handleVerifyAliyunDrive = async () => {
    setAliVerifying(true);
    try {
      const res = await api.verifyAliyunDrive({
        drive_type: state.aliDriveType,
        drive_id: state.aliDriveId.trim() || undefined,
        client_id: state.aliClientId.trim() || undefined,
        client_secret: state.aliClientSecret.trim() || undefined,
        refresh_token: state.aliRefreshToken.trim() || undefined,
        access_token: state.aliAccessToken.trim() || undefined,
        api_url_address: state.aliApiUrlAddress.trim() || undefined,
        root_folder_id: state.aliRootFolderId.trim() || undefined,
        remove_way: state.aliRemoveWay,
        proxy_url: proxyUrl,
      });
      setAliVerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.drive_id) patch.aliDriveId = res.drive_id;
      if (res.credentials?.access_token) patch.aliAccessToken = res.credentials.access_token;
      if (res.credentials?.refresh_token) patch.aliRefreshToken = res.credentials.refresh_token;
      if (res.credentials?.token_expires_at) patch.aliTokenExpiresAt = res.credentials.token_expires_at;
      if (Object.keys(patch).length > 0) onChange(patch);
      notify.success('阿里云盘 OpenAPI 校验成功');
    } catch (err) {
      setAliVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '阿里云盘校验失败');
    } finally {
      setAliVerifying(false);
    }
  };

  const handleVerifyBaiduPan = async () => {
    setBaiduVerifying(true);
    try {
      const res = await api.verifyBaiduPan({
        client_id: state.baiduClientId.trim() || undefined,
        client_secret: state.baiduClientSecret.trim() || undefined,
        refresh_token: state.baiduRefreshToken.trim() || undefined,
        access_token: state.baiduAccessToken.trim() || undefined,
        api_url_address: state.baiduApiUrlAddress.trim() || undefined,
        root_path: state.baiduRootPath.trim() || undefined,
        download_api: state.baiduDownloadApi,
        proxy_url: proxyUrl,
      });
      setBaiduVerifyResult(res);
      const patch: Partial<DriverAuthState> = {};
      if (res.access_token) patch.baiduAccessToken = res.access_token;
      if (res.refresh_token) patch.baiduRefreshToken = res.refresh_token;
      if (res.token_expires_at) patch.baiduTokenExpiresAt = res.token_expires_at;
      if (Object.keys(patch).length > 0) onChange(patch);
      notify.success('百度网盘开放平台校验成功');
    } catch (err) {
      setBaiduVerifyResult(null);
      notify.error(err instanceof Error ? err.message : '百度网盘校验失败');
    } finally {
      setBaiduVerifying(false);
    }
  };

  // ==================== 1. Cloud189 (天翼云盘) ====================
  if (driver === 'cloud189') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>空间类型</label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={c189Verifying}
              onClick={() => void handleVerifyCloud189()}
            >
              校验账号并获取会话
            </Button>
          </div>
          <RadioGroup
            type="button"
            value={state.c189Type}
            onChange={(e) => {
              onChange({ c189Type: e.target.value as 'personal' | 'family' });
              setC189VerifyResult(null);
            }}
          >
            <Radio value="personal">个人云</Radio>
            <Radio value="family">家庭云</Radio>
          </RadioGroup>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>天翼账号（手机号 / 邮箱）</label>
            <Input
              value={state.c189Username}
              onChange={(val) => {
                onChange({ c189Username: val });
                setC189VerifyResult(null);
              }}
              placeholder={isEdit ? '留空保持不变' : '请输入天翼云盘手机号或账号'}
            />
          </div>
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>登录密码{isEdit ? '（留空不变）' : ''}</label>
              {isEdit && state.c189HasPassword && (
                <Tag size="small" color="grey" type="light">已配置</Tag>
              )}
            </div>
            <Input
              mode="password"
              value={state.c189Password}
              onChange={(val) => {
                onChange({ c189Password: val });
                setC189VerifyResult(null);
              }}
              placeholder={isEdit ? '留空保持原有密码' : '请输入登录密码'}
            />
          </div>
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>Refresh Token（可选，替代账号密码）</label>
              {isEdit && state.c189HasRefreshToken && (
                <Tag size="small" color="grey" type="light">已配置</Tag>
              )}
            </div>
            <Input
              mode="password"
              className="cs-mono"
              value={state.c189RefreshToken}
              onChange={(val) => onChange({ c189RefreshToken: val })}
              placeholder="校验登录成功后会自动保存并续期"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>短信验证码 / 设备 ID</label>
            <Input
              value={state.c189SmsCode}
              onChange={(val) => onChange({ c189SmsCode: val })}
              placeholder="首次异地登录要求短信验证时填入"
            />
          </div>
        </div>

        {c189VerifyResult && (
          <Banner
            type="success"
            fullMode={false}
            closeIcon={null}
            description={
              <Text size="small">
                账号 <b>{c189VerifyResult.account || c189VerifyResult.login_name || '已验证'}</b>
                {' · '}
                {c189VerifyResult.type === 'family' ? '家庭云' : '个人云'}
                {c189VerifyResult.total_space > 0
                  ? ` · 已用 ${formatBytes(c189VerifyResult.used_space)} / ${formatBytes(c189VerifyResult.total_space)}`
                  : ''}
              </Text>
            }
          />
        )}

        <Card bodyStyle={{ padding: '12px 14px' }}>
          <div className="cs-grid-2">
            {state.c189Type === 'family' && (
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>家庭云 ID (family_id)</label>
                <Input
                  className="cs-mono"
                  value={state.c189FamilyId}
                  onChange={(val) => onChange({ c189FamilyId: val })}
                  placeholder="留空则自动选择默认家庭云"
                />
              </div>
            )}
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 ID（可选，个人云默认 -11）</label>
              <Input
                className="cs-mono"
                value={state.c189RootFolderId}
                onChange={(val) => onChange({ c189RootFolderId: val })}
                placeholder="-11"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~8)</label>
              <InputNumber
                min={1}
                max={8}
                value={state.c189UploadConcurrency}
                onChange={(v) => onChange({ c189UploadConcurrency: Number(v) || 3 })}
                style={{ width: '100%' }}
              />
            </div>
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>启用秒传 (Rapid Upload)</label>
                <Switch
                  size="small"
                  checked={state.c189RapidUpload}
                  onChange={(checked) => onChange({ c189RapidUpload: checked })}
                />
              </div>
              <span style={HINT_STYLE}>相同内容文件免重复上传，显著加速备份</span>
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 2. Pan115 (115 开放平台) ====================
  if (driver === 'pan115') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_HEADER_STYLE}>
          <Text size="small" type="tertiary">
            基于 115 官方开放平台（115 Open）协议
          </Text>
          <Button
            size="small"
            type="primary"
            theme="light"
            icon={<IconCheckCircleStroked />}
            loading={p115Verifying}
            disabled={!state.p115AccessToken.trim() && !state.p115RefreshToken.trim()}
            onClick={() => void handleVerifyPan115()}
          >
            校验 Token 并查看容量
          </Button>
        </div>

        <Tabs
          type="card"
          activeKey={state.p115Tab}
          onChange={(k) => onChange({ p115Tab: k as 'qr' | 'token' })}
        >
          <TabPane tab="115 App 扫码授权（PKCE）" itemKey="qr">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <label style={LABEL_STYLE}>115 开放平台 AppID (client_id) *</label>
                <div style={{ display: 'flex', gap: 8 }}>
                  <Input
                    className="cs-mono"
                    value={state.p115ClientId}
                    onChange={(val) => onChange({ p115ClientId: val })}
                    placeholder="填写 115 开放平台应用的 AppID"
                  />
                  <Button
                    type="primary"
                    icon={p115QrSession ? <IconRefresh /> : <IconSync />}
                    loading={p115QrStarting}
                    onClick={() => void handleStartPan115QR()}
                  >
                    {p115QrSession ? '刷新二维码' : '获取扫码二维码'}
                  </Button>
                </div>
              </div>

              {p115QrSession && (
                <Card bodyStyle={{ padding: 14, display: 'flex', alignItems: 'center', gap: 16 }}>
                  <img
                    src={p115QrSession.qr_code_image}
                    alt="115 扫码授权二维码"
                    style={{
                      width: 144,
                      height: 144,
                      borderRadius: 8,
                      border: '1px solid var(--semi-color-border)',
                      background: '#fff',
                      opacity: p115QrStatus === 'expired' ? 0.3 : 1,
                    }}
                  />
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <Tag
                      color={
                        p115QrStatus === 'confirmed'
                          ? 'green'
                          : p115QrStatus === 'scanned'
                            ? 'blue'
                            : p115QrStatus === 'expired' || p115QrStatus === 'error'
                              ? 'red'
                              : 'orange'
                      }
                    >
                      {p115QrStatus === 'confirmed'
                        ? '已授权'
                        : p115QrStatus === 'scanned'
                          ? '已扫码，等待手机确认'
                          : p115QrStatus === 'expired'
                            ? '已过期'
                            : p115QrStatus === 'error'
                              ? '出错'
                              : `等待扫码（剩余 ${p115QrRemain}s）`}
                    </Tag>
                    <Text size="small">{p115QrMessage}</Text>
                  </div>
                </Card>
              )}
            </div>
          </TabPane>

          <TabPane tab="手动填写 Token" itemKey="token">
            <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>Refresh Token *</label>
                  {isEdit && state.p115HasRefreshToken && (
                    <Tag size="small" color="grey" type="light">已配置</Tag>
                  )}
                </div>
                <Input
                  mode="password"
                  className="cs-mono"
                  value={state.p115RefreshToken}
                  onChange={(val) => onChange({ p115RefreshToken: val })}
                  placeholder={isEdit ? '留空保持原有 Refresh Token' : '粘贴 115 开放平台 Refresh Token'}
                />
              </div>
              <div style={FIELD_STYLE}>
                <div style={FIELD_HEADER_STYLE}>
                  <label style={LABEL_STYLE}>Access Token（可选）</label>
                  {isEdit && state.p115HasAccessToken && (
                    <Tag size="small" color="grey" type="light">已配置</Tag>
                  )}
                </div>
                <Input
                  mode="password"
                  className="cs-mono"
                  value={state.p115AccessToken}
                  onChange={(val) => onChange({ p115AccessToken: val })}
                  placeholder={isEdit ? '留空保持原有 Access Token' : '留空则自动用 Refresh Token 换取'}
                />
              </div>
            </div>
          </TabPane>
        </Tabs>

        {p115VerifyResult && (
          <Banner
            type="success"
            fullMode={false}
            closeIcon={null}
            description={
              <Text size="small">
                用户 <b>{p115VerifyResult.user_name || p115VerifyResult.user_id}</b>
                {p115VerifyResult.vip_level ? ` (${p115VerifyResult.vip_level})` : ''}
                {p115VerifyResult.total_space > 0
                  ? ` · 已用 ${formatBytes(p115VerifyResult.used_space)} / ${formatBytes(p115VerifyResult.total_space)}`
                  : ''}
              </Text>
            }
          />
        )}

        <Card bodyStyle={{ padding: '12px 14px' }}>
          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 CID（默认 0）</label>
              <Input
                className="cs-mono"
                value={state.p115RootFolderId}
                onChange={(val) => onChange({ p115RootFolderId: val })}
                placeholder="0"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~6)</label>
              <InputNumber
                min={1}
                max={6}
                value={state.p115UploadConcurrency}
                onChange={(v) => onChange({ p115UploadConcurrency: Number(v) || 2 })}
                style={{ width: '100%' }}
              />
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 3. AliyunDrive (阿里云盘 OpenAPI) ====================
  if (driver === 'aliyundrive') {
    return (
      <div style={SECTION_STYLE}>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>网盘空间</label>
            <Button
              size="small"
              type="primary"
              theme="light"
              icon={<IconCheckCircleStroked />}
              loading={aliVerifying}
              disabled={!state.aliRefreshToken.trim() && !state.aliAccessToken.trim()}
              onClick={() => void handleVerifyAliyunDrive()}
            >
              校验 Token 并发现 Drive ID
            </Button>
          </div>
          <RadioGroup
            type="button"
            value={state.aliDriveType}
            onChange={(e) => {
              onChange({ aliDriveType: e.target.value as 'resource' | 'backup' | 'default', aliDriveId: '' });
              setAliVerifyResult(null);
            }}
          >
            <Radio value="resource">资源库（推荐）</Radio>
            <Radio value="backup">备份盘</Radio>
            <Radio value="default">默认盘</Radio>
          </RadioGroup>
        </div>

        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>Refresh Token *</label>
            {isEdit && state.aliHasRefreshToken && (
              <Tag size="small" color="grey" type="light">已配置</Tag>
            )}
          </div>
          <Input
            mode="password"
            className="cs-mono"
            value={state.aliRefreshToken}
            onChange={(val) => {
              onChange({ aliRefreshToken: val });
              setAliVerifyResult(null);
            }}
            placeholder={isEdit ? '留空保持原有 Refresh Token' : '阿里云盘 OpenAPI Refresh Token'}
          />
        </div>

        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>自建 Client ID（可选）</label>
            <Input
              className="cs-mono"
              value={state.aliClientId}
              onChange={(val) => onChange({ aliClientId: val })}
              placeholder="留空则使用下方在线刷新服务"
            />
          </div>
          <div style={FIELD_STYLE}>
            <div style={FIELD_HEADER_STYLE}>
              <label style={LABEL_STYLE}>自建 Client Secret（可选）</label>
              {isEdit && state.aliHasClientSecret && (
                <Tag size="small" color="grey" type="light">已配置</Tag>
              )}
            </div>
            <Input
              mode="password"
              className="cs-mono"
              value={state.aliClientSecret}
              onChange={(val) => onChange({ aliClientSecret: val })}
              placeholder={isEdit ? '留空保持不变' : '自建开放平台应用密钥'}
            />
          </div>
        </div>

        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>在线 Token 刷新地址</label>
          <Input
            className="cs-mono"
            value={state.aliApiUrlAddress}
            onChange={(val) => onChange({ aliApiUrlAddress: val })}
            placeholder="https://api.oplist.org/alicloud/renewapi"
          />
        </div>

        {aliVerifyResult && (
          <Banner
            type="success"
            fullMode={false}
            closeIcon={null}
            description={
              <Text size="small">
                账号 <b>{aliVerifyResult.nick_name || aliVerifyResult.user_name || aliVerifyResult.user_id}</b>
                {' · '}Drive ID: <Text code size="small">{aliVerifyResult.drive_id}</Text>
              </Text>
            }
          />
        )}

        <Card bodyStyle={{ padding: '12px 14px' }}>
          <div className="cs-grid-2">
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>根目录 File ID（默认 root）</label>
              <Input
                className="cs-mono"
                value={state.aliRootFolderId}
                onChange={(val) => onChange({ aliRootFolderId: val })}
                placeholder="root"
              />
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>删除方式</label>
              <RadioGroup
                type="button"
                value={state.aliRemoveWay}
                onChange={(e) => onChange({ aliRemoveWay: e.target.value as 'trash' | 'delete' })}
              >
                <Radio value="trash">移入回收站</Radio>
                <Radio value="delete">彻底删除</Radio>
              </RadioGroup>
            </div>
            <div style={FIELD_STYLE}>
              <div style={FIELD_HEADER_STYLE}>
                <label style={LABEL_STYLE}>启用秒传 (SHA1 + proof_code)</label>
                <Switch
                  size="small"
                  checked={state.aliRapidUpload}
                  onChange={(checked) => onChange({ aliRapidUpload: checked })}
                />
              </div>
            </div>
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>分片上传并发数 (1~6)</label>
              <InputNumber
                min={1}
                max={6}
                value={state.aliUploadConcurrency}
                onChange={(v) => onChange({ aliUploadConcurrency: Number(v) || 2 })}
                style={{ width: '100%' }}
              />
            </div>
          </div>
        </Card>
      </div>
    );
  }

  // ==================== 4. BaiduPan (百度网盘 OpenAPI) ====================
  const vipLabel = (vip: number) => (vip === 2 ? 'SVIP' : vip === 1 ? 'VIP' : '普通用户');
  return (
    <div style={SECTION_STYLE}>
      <div style={FIELD_HEADER_STYLE}>
        <label style={LABEL_STYLE}>百度网盘开放平台 (xpan OpenAPI)</label>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={baiduVerifying}
          disabled={!state.baiduRefreshToken.trim() && !state.baiduAccessToken.trim()}
          onClick={() => void handleVerifyBaiduPan()}
        >
          校验 Token 并查看账号
        </Button>
      </div>

      <div style={FIELD_STYLE}>
        <div style={FIELD_HEADER_STYLE}>
          <label style={LABEL_STYLE}>Refresh Token *</label>
          {isEdit && state.baiduHasRefreshToken && (
            <Tag size="small" color="grey" type="light">已配置</Tag>
          )}
        </div>
        <Input
          mode="password"
          className="cs-mono"
          value={state.baiduRefreshToken}
          onChange={(val) => {
            onChange({ baiduRefreshToken: val });
            setBaiduVerifyResult(null);
          }}
          placeholder={isEdit ? '留空保持原有 Refresh Token' : '百度网盘开放平台 OAuth Refresh Token'}
        />
      </div>

      <div className="cs-grid-2">
        <div style={FIELD_STYLE}>
          <label style={LABEL_STYLE}>AppKey / Client ID（可选）</label>
          <Input
            className="cs-mono"
            value={state.baiduClientId}
            onChange={(val) => onChange({ baiduClientId: val })}
            placeholder="留空则使用下方在线刷新服务"
          />
        </div>
        <div style={FIELD_STYLE}>
          <div style={FIELD_HEADER_STYLE}>
            <label style={LABEL_STYLE}>SecretKey / Client Secret（可选）</label>
            {isEdit && state.baiduHasClientSecret && (
              <Tag size="small" color="grey" type="light">已配置</Tag>
            )}
          </div>
          <Input
            mode="password"
            className="cs-mono"
            value={state.baiduClientSecret}
            onChange={(val) => onChange({ baiduClientSecret: val })}
            placeholder={isEdit ? '留空保持不变' : '自建开放平台 SecretKey'}
          />
        </div>
      </div>

      <div style={FIELD_STYLE}>
        <label style={LABEL_STYLE}>在线 Token 刷新地址</label>
        <Input
          className="cs-mono"
          value={state.baiduApiUrlAddress}
          onChange={(val) => onChange({ baiduApiUrlAddress: val })}
          placeholder="https://api.oplist.org/baiduyun/renewapi"
        />
      </div>

      {baiduVerifyResult && (
        <Banner
          type="success"
          fullMode={false}
          closeIcon={null}
          description={
            <Text size="small">
              账号 <b>{baiduVerifyResult.netdisk_name || baiduVerifyResult.baidu_name}</b>
              {' · '}
              {vipLabel(baiduVerifyResult.vip_type)}
              {' · '}根目录 <Text code size="small">{baiduVerifyResult.root_path || '/'}</Text>
            </Text>
          }
        />
      )}

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <div className="cs-grid-2">
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>同步根路径（默认 /，应用目录如 /apps/xxx）</label>
            <Input
              className="cs-mono"
              value={state.baiduRootPath}
              onChange={(val) => onChange({ baiduRootPath: val })}
              placeholder="/"
            />
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>下载接口模式</label>
            <RadioGroup
              type="button"
              value={state.baiduDownloadApi}
              onChange={(e) => onChange({ baiduDownloadApi: e.target.value as 'official' | 'crack' })}
            >
              <Radio value="official">官方接口</Radio>
              <Radio value="crack">直链模式</Radio>
            </RadioGroup>
          </div>
          <div style={FIELD_STYLE}>
            <label style={LABEL_STYLE}>分片上传并发数 (1~8)</label>
            <InputNumber
              min={1}
              max={8}
              value={state.baiduUploadConcurrency}
              onChange={(v) => onChange({ baiduUploadConcurrency: Number(v) || 3 })}
              style={{ width: '100%' }}
            />
          </div>
          {state.baiduDownloadApi === 'crack' && (
            <div style={FIELD_STYLE}>
              <label style={LABEL_STYLE}>自定义下载 User-Agent</label>
              <Input
                className="cs-mono"
                value={state.baiduCustomCrackUa}
                onChange={(val) => onChange({ baiduCustomCrackUa: val })}
                placeholder="netdisk"
              />
            </div>
          )}
        </div>
      </Card>
    </div>
  );
}
