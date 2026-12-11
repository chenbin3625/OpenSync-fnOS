import { useState, type ReactNode } from 'react';
import {
  Banner,
  Button,
  Card,
  Collapse,
  Input,
  Radio,
  RadioGroup,
  Select,
  Space,
  Switch,
  Tag,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import { IconCheckCircleStroked, IconTickCircle } from '@douyinfe/semi-icons';
import { api } from '../../lib/api';
import { notify } from '../../lib/notify';
import {
  buildAzureBlobConfig,
  buildBoxConfig,
  buildSeafileConfig,
  type AzureBlobAuthState,
  type BoxAuthState,
  type RcloneStorageAuthState,
  type SeafileAuthState,
} from './rcloneStorageConfig';

const { Text } = Typography;

export type RcloneStorageDriver = 'box' | 'azureblob' | 'seafile';

export interface RcloneStorageAuthFieldsProps {
  driver: RcloneStorageDriver;
  state: RcloneStorageAuthState;
  onChange: (patch: Partial<RcloneStorageAuthState>) => void;
  isEdit?: boolean;
  existingConfig?: Record<string, string>;
  proxyUrl?: string;
  disabled?: boolean;
}

const SECTION_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

const FIELD_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
  minWidth: 0,
};

const LABEL_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
};

const HINT_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

function Field({
  label,
  hint,
  children,
}: {
  label: string;
  hint?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div style={FIELD_STYLE}>
      <label style={LABEL_STYLE}>{label}</label>
      {children}
      {hint ? <Text type="tertiary" size="small">{hint}</Text> : null}
    </div>
  );
}

function SavedTag({ show, children }: { show: boolean; children: ReactNode }) {
  if (!show) return null;
  return (
    <Tag size="small" color="grey" type="light">
      {children}
    </Tag>
  );
}

function VerifyResultCard({
  result,
}: {
  result: { title: string; detail?: string } | null;
}) {
  if (!result) return null;
  return (
    <Card
      style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
      bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 4 }}
    >
      <Space spacing={6}>
        <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
        <Text strong>{result.title}</Text>
      </Space>
      {result.detail ? (
        <Text type="tertiary" size="small" className="cs-mono" style={{ wordBreak: 'break-all' }}>
          {result.detail}
        </Text>
      ) : null}
    </Card>
  );
}

function BoxFields({
  state,
  onChange,
  isEdit,
  existingConfig,
  proxyUrl,
  disabled,
}: {
  state: BoxAuthState;
  onChange: (patch: Partial<BoxAuthState>) => void;
  isEdit: boolean;
  existingConfig: Record<string, string>;
  proxyUrl: string;
  disabled?: boolean;
}) {
  const [verifying, setVerifying] = useState(false);
  const [verified, setVerified] = useState<{ title: string; detail?: string } | null>(null);
  const patch = (next: Partial<BoxAuthState>) => {
    setVerified(null);
    onChange(next);
  };
  const canVerify = !isEdit || Boolean(state.configCredentials.trim()) || Boolean(state.token.trim());

  const verify = async () => {
    const built = buildBoxConfig(state, isEdit, existingConfig);
    if ('error' in built) {
      notify.warning(built.error);
      return;
    }
    setVerifying(true);
    try {
      const result = await api.verifyBox({ config: built.config, proxy_url: proxyUrl.trim() || undefined });
      if (result.token) patch({ token: result.token, hasToken: true });
      setVerified({
        title: `Box 连接正常${result.root_folder_id && result.root_folder_id !== '0' ? `（根目录 ${result.root_folder_id}）` : ''}`,
        detail: result.auth_mode ? `认证方式：${result.auth_mode === 'jwt' ? 'JWT 服务账号' : 'OAuth Token'}` : undefined,
      });
      notify.success('Box 连接验证成功');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : 'Box 连接验证失败');
    } finally {
      setVerifying(false);
    }
  };

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="info"
        description="推荐使用 Box App 的 JWT 服务账号，避免 60 天 Refresh Token 失效和并发刷新冲突。"
      />
      <RadioGroup
        type="button"
        value={state.authMode}
        onChange={(event) =>
          patch({ authMode: event.target.value === 'token' ? 'token' : 'jwt' })
        }
        disabled={disabled}
      >
        <Radio value="jwt">JWT 服务账号</Radio>
        <Radio value="token">OAuth Token</Radio>
      </RadioGroup>

      {state.authMode === 'jwt' ? (
        <>
          <Field
            label="Box App config.json"
            hint="在 Box Developer Console 创建 JWT 应用后下载的 config.json，直接粘贴完整内容。"
          >
            <TextArea
              value={state.configCredentials}
              onChange={(value) => patch({ configCredentials: value })}
              placeholder={isEdit && state.hasConfigCredentials ? '已保存 JWT 凭据；留空保持不变' : '{ "boxAppSettings": { ... } }'}
              autosize={{ minRows: 5, maxRows: 12 }}
              className="cs-mono"
              disabled={disabled}
            />
          </Field>
          <div className="cs-grid-2">
            <Field label="服务账号类型">
              <Select
                style={{ width: '100%' }}
                value={state.boxSubType}
                onChange={(value) => patch({ boxSubType: value === 'enterprise' ? 'enterprise' : 'user' })}
                optionList={[
                  { value: 'user', label: '用户身份（user）' },
                  { value: 'enterprise', label: '企业身份（enterprise）' },
                ]}
                disabled={disabled}
              />
            </Field>
            <Field label="模拟用户 ID（可选）" hint="JWT 服务账号以指定用户身份操作时填写。">
              <Input
                value={state.impersonate}
                onChange={(value) => patch({ impersonate: value })}
                placeholder="Box user ID"
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
          </div>
        </>
      ) : (
        <>
          <Banner
            type="warning"
            description="rclone 的 Box 共享 OAuth client 已进入退役期。长期使用请填写自建 Box App 的 Client ID / Secret，或改用 JWT。"
          />
          <Field label="Box Token JSON" hint="支持 rclone authorize box 或自建 App 获取的 token JSON。">
            <TextArea
              value={state.token}
              onChange={(value) => patch({ token: value })}
              placeholder={isEdit && state.hasToken ? '已保存 Token；留空保持不变' : '{"access_token":"...","refresh_token":"...","expiry":"..."}'}
              autosize={{ minRows: 4, maxRows: 10 }}
              className="cs-mono"
              disabled={disabled}
            />
          </Field>
          <div className="cs-grid-2">
            <Field label="OAuth Client ID（可选）">
              <Input
                value={state.clientId}
                onChange={(value) => patch({ clientId: value })}
                placeholder="自建 Box App 的 Client ID"
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
            <Field label="OAuth Client Secret（可选）">
              <Input
                mode="password"
                value={state.clientSecret}
                onChange={(value) => patch({ clientSecret: value })}
                placeholder={isEdit && state.hasClientSecret ? '已保存；留空保持不变' : '自建 Box App 的 Client Secret'}
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
          </div>
        </>
      )}

      <div className="cs-grid-2">
        <Field label="根目录 Folder ID" hint="默认 0 表示 Box 根目录；可填写子目录 ID。">
          <Input
            value={state.rootFolderId}
            onChange={(value) => patch({ rootFolderId: value })}
            placeholder="0"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
        <Field label="仅显示指定所有者（可选）">
          <Input
            value={state.ownedBy}
            onChange={(value) => patch({ ownedBy: value })}
            placeholder="owner@example.com"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      </div>

      <Collapse>
        <Collapse.Panel header="Box 高级传输选项" itemKey="box-adv">
          <div style={SECTION_STYLE}>
            <div className="cs-grid-2">
              <Field label="分片上传阈值 upload_cutoff" hint="不得小于 50MiB。">
                <Input
                  value={state.uploadCutoff}
                  onChange={(value) => patch({ uploadCutoff: value })}
                  placeholder="50Mi"
                  className="cs-mono"
                  disabled={disabled}
                />
              </Field>
              <Field label="分片提交重试 commit_retries">
                <Input
                  value={state.commitRetries}
                  onChange={(value) => patch({ commitRetries: value })}
                  placeholder="100"
                  className="cs-mono"
                  disabled={disabled}
                />
              </Field>
            </div>
            <Field label="列表分页 list_chunk" hint="1–1000，默认 1000。">
              <Input
                value={state.listChunk}
                onChange={(value) => patch({ listChunk: value })}
                placeholder="1000"
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
          </div>
        </Collapse.Panel>
      </Collapse>

      <Space>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={verifying}
          disabled={disabled || !canVerify}
          onClick={() => void verify()}
        >
          验证 Box 连接
        </Button>
        {!canVerify ? <Text type="tertiary" size="small">编辑已保存连接时，请重新填写凭据后再验证。</Text> : null}
        <SavedTag show={isEdit && state.hasConfigCredentials}>已保存 JWT 凭据</SavedTag>
        <SavedTag show={isEdit && state.hasToken}>已保存 Token</SavedTag>
      </Space>
      <VerifyResultCard result={verified} />
    </div>
  );
}

function AzureBlobFields({
  state,
  onChange,
  isEdit,
  existingConfig,
  proxyUrl,
  disabled,
}: {
  state: AzureBlobAuthState;
  onChange: (patch: Partial<AzureBlobAuthState>) => void;
  isEdit: boolean;
  existingConfig: Record<string, string>;
  proxyUrl: string;
  disabled?: boolean;
}) {
  const [verifying, setVerifying] = useState(false);
  const [verified, setVerified] = useState<{ title: string; detail?: string } | null>(null);
  const patch = (next: Partial<AzureBlobAuthState>) => {
    setVerified(null);
    onChange(next);
  };
  const canVerify =
    !isEdit ||
    state.authMode === 'msi' ||
    Boolean(state.key) ||
    Boolean(state.sasUrl) ||
    Boolean(state.connectionString) ||
    Boolean(state.clientSecret);

  const verify = async () => {
    const built = buildAzureBlobConfig(state, isEdit, existingConfig);
    if ('error' in built) {
      notify.warning(built.error);
      return;
    }
    setVerifying(true);
    try {
      const result = await api.verifyAzureBlob({ config: built.config, proxy_url: proxyUrl.trim() || undefined });
      setVerified({
        title: `Azure Blob 连接正常：${result.container || state.container}`,
        detail: result.endpoint,
      });
      notify.success('Azure Blob 连接验证成功');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : 'Azure Blob 连接验证失败');
    } finally {
      setVerifying(false);
    }
  };

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="info"
        description="Azure Blob 是对象存储；空目录通过 directory marker 保留。目录改名会使用服务端 Copy + Delete。"
      />
      <Field label="认证方式">
        <Select
          style={{ width: '100%' }}
          value={state.authMode}
          onChange={(value) => patch({ authMode: value as AzureBlobAuthState['authMode'] })}
          optionList={[
            { value: 'key', label: 'Storage Account Key' },
            { value: 'sas', label: 'SAS URL' },
            { value: 'connection_string', label: 'Connection String' },
            { value: 'entra', label: 'Entra 服务主体' },
            { value: 'msi', label: 'Managed Identity（MSI）' },
          ]}
          disabled={disabled}
        />
      </Field>

      <div className="cs-grid-2">
        <Field label="容器 Container *" hint="3–63 位小写字母、数字或连字符。">
          <Input
            value={state.container}
            onChange={(value) => patch({ container: value })}
            placeholder="my-container"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
        <Field label="服务 Endpoint（可选）" hint="Azure China、US Gov 或 Azurite 时填写；留空使用全球 Azure。">
          <Input
            value={state.endpoint}
            onChange={(value) => patch({ endpoint: value })}
            placeholder="https://account.blob.core.windows.net"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      </div>

      {state.authMode === 'key' && (
        <div className="cs-grid-2">
          <Field label="Storage Account *">
            <Input
              value={state.account}
              onChange={(value) => patch({ account: value })}
              placeholder="accountname"
              className="cs-mono"
              disabled={disabled}
            />
          </Field>
          <Field label="Account Key *">
            <Input
              mode="password"
              value={state.key}
              onChange={(value) => patch({ key: value })}
              placeholder={isEdit && state.hasKey ? '已保存；留空保持不变' : 'Storage Account Key'}
              className="cs-mono"
              disabled={disabled}
            />
          </Field>
        </div>
      )}

      {state.authMode === 'sas' && (
        <Field label="SAS URL *" hint="支持账户级或容器级 SAS；容器级 SAS 的容器名必须与上方一致。">
          <Input
            mode="password"
            value={state.sasUrl}
            onChange={(value) => patch({ sasUrl: value })}
            placeholder={isEdit && state.hasSasUrl ? '已保存；留空保持不变' : 'https://account.blob.core.windows.net/container?sv=...'}
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      )}

      {state.authMode === 'connection_string' && (
        <Field label="Connection String *" hint="可包含 AccountKey、SAS 或 Azurite 的 BlobEndpoint。">
          <Input
            mode="password"
            value={state.connectionString}
            onChange={(value) => patch({ connectionString: value })}
            placeholder={isEdit && state.hasConnectionString ? '已保存；留空保持不变' : 'DefaultEndpointsProtocol=https;AccountName=...;AccountKey=...'}
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      )}

      {state.authMode === 'entra' && (
        <>
          <div className="cs-grid-2">
            <Field label="Storage Account *">
              <Input
                value={state.account}
                onChange={(value) => patch({ account: value })}
                placeholder="accountname"
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
            <Field label="Tenant ID *">
              <Input
                value={state.tenant}
                onChange={(value) => patch({ tenant: value })}
                placeholder="directory (tenant) ID"
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
          </div>
          <div className="cs-grid-2">
            <Field label="Client ID *">
              <Input
                value={state.clientId}
                onChange={(value) => patch({ clientId: value })}
                placeholder="application (client) ID"
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
            <Field label="Client Secret *">
              <Input
                mode="password"
                value={state.clientSecret}
                onChange={(value) => patch({ clientSecret: value })}
                placeholder={isEdit && state.hasClientSecret ? '已保存；留空保持不变' : 'Client Secret Value'}
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
          </div>
        </>
      )}

      {state.authMode === 'msi' && (
        <>
          <Field label="Storage Account *">
            <Input
              value={state.account}
              onChange={(value) => patch({ account: value })}
              placeholder="accountname"
              className="cs-mono"
              disabled={disabled}
            />
          </Field>
          <div className="cs-grid-2">
            <Field label="MSI Client ID（可选）" hint="用户分配身份填 Client ID。">
              <Input
                value={state.msiClientId}
                onChange={(value) => patch({ msiClientId: value })}
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
            <Field label="MSI Resource ID（可选）">
              <Input
                value={state.msiMiResId}
                onChange={(value) => patch({ msiMiResId: value })}
                placeholder="/subscriptions/.../userAssignedIdentities/..."
                className="cs-mono"
                disabled={disabled}
              />
            </Field>
          </div>
          <Text type="tertiary" size="small">MSI 仅在 Azure VM、容器实例等支持托管身份的运行环境可用。</Text>
        </>
      )}

      <Collapse>
        <Collapse.Panel header="Azure 高级传输选项" itemKey="azure-adv">
          <div style={SECTION_STYLE}>
            <div className="cs-grid-2">
              <Field label="分片大小 chunk_size" hint="1Mi–256Mi，默认 4Mi。">
                <Input
                  value={state.chunkSize}
                  onChange={(value) => patch({ chunkSize: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </Field>
              <Field label="分片并发 upload_concurrency" hint="1–64，默认 16。">
                <Input
                  value={state.uploadConcurrency}
                  onChange={(value) => patch({ uploadConcurrency: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </Field>
            </div>
            <div className="cs-grid-2">
              <Field label="复制分片阈值 copy_cutoff">
                <Input
                  value={state.copyCutoff}
                  onChange={(value) => patch({ copyCutoff: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </Field>
              <Field label="复制并发 copy_concurrency">
                <Input
                  value={state.copyConcurrency}
                  onChange={(value) => patch({ copyConcurrency: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </Field>
            </div>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <Switch
                checked={state.directoryMarkers}
                onChange={(checked) => patch({ directoryMarkers: checked })}
                size="small"
                disabled={disabled}
              />
              <Text size="small">用 0 字节 marker 保留空目录（推荐开启）</Text>
            </div>
          </div>
        </Collapse.Panel>
      </Collapse>

      <Space>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={verifying}
          disabled={disabled || !canVerify}
          onClick={() => void verify()}
        >
          验证 Azure Blob 连接
        </Button>
        {!canVerify ? <Text type="tertiary" size="small">编辑已保存连接时，请重新填写密钥后再验证。</Text> : null}
        <SavedTag show={isEdit && state.hasKey}>已保存 Account Key</SavedTag>
        <SavedTag show={isEdit && state.hasSasUrl}>已保存 SAS</SavedTag>
        <SavedTag show={isEdit && state.hasConnectionString}>已保存连接串</SavedTag>
      </Space>
      <VerifyResultCard result={verified} />
    </div>
  );
}

function SeafileFields({
  state,
  onChange,
  isEdit,
  existingConfig,
  proxyUrl,
  disabled,
}: {
  state: SeafileAuthState;
  onChange: (patch: Partial<SeafileAuthState>) => void;
  isEdit: boolean;
  existingConfig: Record<string, string>;
  proxyUrl: string;
  disabled?: boolean;
}) {
  const [authing, setAuthing] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [verified, setVerified] = useState<{ title: string; detail?: string } | null>(null);
  const patch = (next: Partial<SeafileAuthState>) => {
    setVerified(null);
    onChange(next);
  };
  const hasAnyToken = Boolean(state.authToken.trim()) || (isEdit && state.hasAuthToken);
  const canVerify = Boolean(state.authToken.trim());

  const exchange = async () => {
    if (!state.url.trim() || !state.user.trim() || !state.password) {
      notify.warning('请填写 Seafile 地址、用户名和密码');
      return;
    }
    setAuthing(true);
    try {
      const result = await api.seafileAuthToken({
        url: state.url.trim(),
        user: state.user.trim(),
        pass: state.password,
        otp: state.otp.trim() || undefined,
        proxy_url: proxyUrl.trim() || undefined,
        insecure_skip_verify: state.insecureSkipVerify,
      });
      if (result.requires_2fa) {
        patch({ requires2FA: true, authToken: '', hasAuthToken: false });
        notify.info(result.message || '请输入两步验证码后重试');
        return;
      }
      if (!result.auth_token) {
        notify.error('Seafile 未返回 Auth Token');
        return;
      }
      patch({
        authToken: result.auth_token,
        hasAuthToken: true,
        password: '',
        otp: '',
        requires2FA: false,
      });
      notify.success('Seafile Auth Token 获取成功');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : 'Seafile 认证失败');
    } finally {
      setAuthing(false);
    }
  };

  const verify = async () => {
    const built = buildSeafileConfig(state, isEdit, existingConfig);
    if ('error' in built) {
      notify.warning(built.error);
      return;
    }
    setVerifying(true);
    try {
      const result = await api.verifySeafile({ config: built.config, proxy_url: proxyUrl.trim() || undefined });
      setVerified({
        title: `Seafile 连接正常${result.library ? `：${result.library}` : ''}`,
        detail: result.url,
      });
      notify.success('Seafile 连接验证成功');
    } catch (err) {
      notify.error(err instanceof Error ? err.message : 'Seafile 连接验证失败');
    } finally {
      setVerifying(false);
    }
  };

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="info"
        description="OpenSync 会先用账号密码（可带 2FA）换取 auth_token，只保存 token，不保存密码。"
      />
      <Field label="Seafile 服务地址 *" hint="例如 https://seafile.example.com/；支持子路径部署。">
        <Input
          value={state.url}
          onChange={(value) => patch({ url: value })}
          placeholder="https://seafile.example.com/"
          className="cs-mono"
          disabled={disabled}
        />
      </Field>
      <div className="cs-grid-2">
        <Field label="用户名 *">
          <Input
            value={state.user}
            onChange={(value) => patch({ user: value })}
            placeholder="user@example.com"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
        <Field label="密码 *">
          <Input
            mode="password"
            value={state.password}
            onChange={(value) => patch({ password: value })}
            placeholder="仅用于换取 Auth Token"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      </div>
      {state.requires2FA ? (
        <Field label="两步验证码" hint="输入认证器 App 生成的 6 位动态验证码。">
          <Input
            value={state.otp}
            onChange={(value) => patch({ otp: value })}
            placeholder="123456"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      ) : null}
      <Space>
        <Button
          size="small"
          type="primary"
          theme="light"
          loading={authing}
          disabled={disabled}
          onClick={() => void exchange()}
        >
          {state.requires2FA ? '提交验证码并获取 Token' : '获取 Auth Token'}
        </Button>
        <SavedTag show={hasAnyToken}>已获取 Auth Token</SavedTag>
      </Space>

      <Collapse>
        <Collapse.Panel header="手动导入 Auth Token（高级）" itemKey="seafile-token">
          <Field
            label="Auth Token"
            hint="一般无需手动填写；如需迁移已有 rclone 配置，可粘贴 auth_token。"
          >
            <TextArea
              value={state.authToken}
              onChange={(value) => patch({ authToken: value })}
              placeholder={isEdit && state.hasAuthToken ? '已保存 Auth Token；留空保持不变' : 'Seafile auth_token'}
              autosize={{ minRows: 2, maxRows: 6 }}
              className="cs-mono"
              disabled={disabled}
            />
          </Field>
        </Collapse.Panel>
      </Collapse>

      <div className="cs-grid-2">
        <Field label="资料库 Library" hint="留空表示 root 模式（仅非加密库）；加密库必须填写。">
          <Input
            value={state.library}
            onChange={(value) => patch({ library: value })}
            placeholder="My Library"
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
        <Field label="资料库密码 Library Key" hint="仅加密资料库需要；保存时使用 rclone obscure 混淆。">
          <Input
            mode="password"
            value={state.libraryKey}
            onChange={(value) => patch({ libraryKey: value })}
            placeholder={isEdit && state.hasLibraryKey ? '已保存；留空保持不变' : '加密资料库密码'}
            className="cs-mono"
            disabled={disabled}
          />
        </Field>
      </div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
        <Switch
          checked={state.createLibrary}
          onChange={(checked) => patch({ createLibrary: checked })}
          size="small"
          disabled={disabled}
        />
        <Text size="small">资料库不存在时自动创建</Text>
      </div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
        <Switch
          checked={state.insecureSkipVerify}
          onChange={(checked) => patch({ insecureSkipVerify: checked })}
          size="small"
          disabled={disabled}
        />
        <Text size="small">允许自签名 HTTPS 证书（局域网 Seafile 常见）</Text>
      </div>

      <Space>
        <Button
          size="small"
          type="primary"
          theme="light"
          icon={<IconCheckCircleStroked />}
          loading={verifying}
          disabled={disabled || !canVerify}
          onClick={() => void verify()}
        >
          验证 Seafile 连接
        </Button>
        {!canVerify ? <Text type="tertiary" size="small">请先获取或粘贴 Auth Token 后再验证。</Text> : null}
      </Space>
      <VerifyResultCard result={verified} />
      <Text type="tertiary" size="small" style={HINT_STYLE}>
        提示：Seafile 加密资料库会忽略 HTTP Range，断点下载会退化为整文件下载。仅支持账号 Auth Token，不支持资料库 API Token。
      </Text>
    </div>
  );
}

export default function RcloneStorageAuthFields({
  driver,
  state,
  onChange,
  isEdit = false,
  existingConfig = {},
  proxyUrl = '',
  disabled = false,
}: RcloneStorageAuthFieldsProps) {
  if (driver === 'box') {
    return (
      <BoxFields
        state={state.box}
        onChange={(patch) => onChange({ box: { ...state.box, ...patch } })}
        isEdit={isEdit}
        existingConfig={existingConfig}
        proxyUrl={proxyUrl}
        disabled={disabled}
      />
    );
  }
  if (driver === 'azureblob') {
    return (
      <AzureBlobFields
        state={state.azureBlob}
        onChange={(patch) => onChange({ azureBlob: { ...state.azureBlob, ...patch } })}
        isEdit={isEdit}
        existingConfig={existingConfig}
        proxyUrl={proxyUrl}
        disabled={disabled}
      />
    );
  }
  return (
    <SeafileFields
      state={state.seafile}
      onChange={(patch) => onChange({ seafile: { ...state.seafile, ...patch } })}
      isEdit={isEdit}
      existingConfig={existingConfig}
      proxyUrl={proxyUrl}
      disabled={disabled}
    />
  );
}
