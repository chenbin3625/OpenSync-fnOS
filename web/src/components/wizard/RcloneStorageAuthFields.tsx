import { useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Collapse,
  Input,
  Radio,
  RadioGroup,
  Select,
  Space,
  Switch,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import { IconCheckCircleStroked } from '@douyinfe/semi-icons';
import { api } from '../../lib/api';
import { notify } from '../../lib/notify';
import {
  AUTH_HINT_STYLE,
  AuthField,
  AuthSection,
  SavedSecretTag,
  VerifyResultCard,
} from './shared/AuthFormPrimitives';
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
  active?: boolean;
  disabled?: boolean;
}

function useActiveRequestGuard(active: boolean) {
  const mountedRef = useRef(true);
  const activeRef = useRef(active);
  const genRef = useRef(0);
  activeRef.current = active;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      genRef.current += 1;
    };
  }, []);

  useEffect(() => {
    if (!active) {
      genRef.current += 1;
    }
  }, [active]);

  const isCurrent = (gen: number) =>
    mountedRef.current && activeRef.current && gen === genRef.current;

  return { genRef, isCurrent };
}

function BoxFields({
  state,
  onChange,
  isEdit,
  existingConfig,
  proxyUrl,
  active,
  disabled,
}: {
  state: BoxAuthState;
  onChange: (patch: Partial<BoxAuthState>) => void;
  isEdit: boolean;
  existingConfig: Record<string, string>;
  proxyUrl: string;
  active: boolean;
  disabled?: boolean;
}) {
  const [verifying, setVerifying] = useState(false);
  const [verified, setVerified] = useState<{ title: string; detail?: string } | null>(null);
  const { genRef, isCurrent } = useActiveRequestGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerified(null);
    }
  }, [active]);

  const patch = (next: Partial<BoxAuthState>) => {
    genRef.current += 1;
    setVerifying(false);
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
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const result = await api.verifyBox({ config: built.config, proxy_url: proxyUrl.trim() || undefined });
      if (!isCurrent(gen)) return;
      if (result.token) onChange({ token: result.token, hasToken: true });
      setVerified({
        title: `Box 连接正常${result.root_folder_id && result.root_folder_id !== '0' ? `（根目录 ${result.root_folder_id}）` : ''}`,
        detail: result.auth_mode ? `认证方式：${result.auth_mode === 'jwt' ? 'JWT 服务账号' : 'OAuth Token'}` : undefined,
      });
      notify.success('Box 连接验证成功');
    } catch (err) {
      if (isCurrent(gen)) {
        notify.error(err instanceof Error ? err.message : 'Box 连接验证失败');
      }
    } finally {
      if (isCurrent(gen)) {
        setVerifying(false);
      }
    }
  };

  return (
    <AuthSection>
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
          <AuthField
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
          </AuthField>
          <div className="cs-grid-2">
            <AuthField label="服务账号类型">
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
            </AuthField>
            <AuthField label="模拟用户 ID（可选）" hint="JWT 服务账号以指定用户身份操作时填写。">
              <Input
                value={state.impersonate}
                onChange={(value) => patch({ impersonate: value })}
                placeholder="Box user ID"
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
          </div>
        </>
      ) : (
        <>
          <Banner
            type="warning"
            description="rclone 的 Box 共享 OAuth client 已进入退役期。长期使用请填写自建 Box App 的 Client ID / Secret，或改用 JWT。"
          />
          <AuthField label="Box Token JSON" hint="支持 rclone authorize box 或自建 App 获取的 token JSON。">
            <TextArea
              value={state.token}
              onChange={(value) => patch({ token: value })}
              placeholder={isEdit && state.hasToken ? '已保存 Token；留空保持不变' : '{"access_token":"...","refresh_token":"...","expiry":"..."}'}
              autosize={{ minRows: 4, maxRows: 10 }}
              className="cs-mono"
              disabled={disabled}
            />
          </AuthField>
          <div className="cs-grid-2">
            <AuthField label="OAuth Client ID（可选）">
              <Input
                value={state.clientId}
                onChange={(value) => patch({ clientId: value })}
                placeholder="自建 Box App 的 Client ID"
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
            <AuthField label="OAuth Client Secret（可选）">
              <Input
                mode="password"
                value={state.clientSecret}
                onChange={(value) => patch({ clientSecret: value })}
                placeholder={isEdit && state.hasClientSecret ? '已保存；留空保持不变' : '自建 Box App 的 Client Secret'}
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
          </div>
        </>
      )}

      <div className="cs-grid-2">
        <AuthField label="根目录 Folder ID" hint="默认 0 表示 Box 根目录；可填写子目录 ID。">
          <Input
            value={state.rootFolderId}
            onChange={(value) => patch({ rootFolderId: value })}
            placeholder="0"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
        <AuthField label="仅显示指定所有者（可选）">
          <Input
            value={state.ownedBy}
            onChange={(value) => patch({ ownedBy: value })}
            placeholder="owner@example.com"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
      </div>

      <Collapse>
        <Collapse.Panel header="Box 高级传输选项" itemKey="box-adv">
          <AuthSection>
            <div className="cs-grid-2">
              <AuthField label="分片上传阈值 upload_cutoff" hint="不得小于 50MiB。">
                <Input
                  value={state.uploadCutoff}
                  onChange={(value) => patch({ uploadCutoff: value })}
                  placeholder="50Mi"
                  className="cs-mono"
                  disabled={disabled}
                />
              </AuthField>
              <AuthField label="分片提交重试 commit_retries">
                <Input
                  value={state.commitRetries}
                  onChange={(value) => patch({ commitRetries: value })}
                  placeholder="100"
                  className="cs-mono"
                  disabled={disabled}
                />
              </AuthField>
            </div>
            <AuthField label="列表分页 list_chunk" hint="1–1000，默认 1000。">
              <Input
                value={state.listChunk}
                onChange={(value) => patch({ listChunk: value })}
                placeholder="1000"
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
          </AuthSection>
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
        <SavedSecretTag show={isEdit && state.hasConfigCredentials}>已保存 JWT 凭据</SavedSecretTag>
        <SavedSecretTag show={isEdit && state.hasToken}>已保存 Token</SavedSecretTag>
      </Space>
      <VerifyResultCard result={verified} />
    </AuthSection>
  );
}

function AzureBlobFields({
  state,
  onChange,
  isEdit,
  existingConfig,
  proxyUrl,
  active,
  disabled,
}: {
  state: AzureBlobAuthState;
  onChange: (patch: Partial<AzureBlobAuthState>) => void;
  isEdit: boolean;
  existingConfig: Record<string, string>;
  proxyUrl: string;
  active: boolean;
  disabled?: boolean;
}) {
  const [verifying, setVerifying] = useState(false);
  const [verified, setVerified] = useState<{ title: string; detail?: string } | null>(null);
  const { genRef, isCurrent } = useActiveRequestGuard(active);

  useEffect(() => {
    if (!active) {
      setVerifying(false);
      setVerified(null);
    }
  }, [active]);

  const patch = (next: Partial<AzureBlobAuthState>) => {
    genRef.current += 1;
    setVerifying(false);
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
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const result = await api.verifyAzureBlob({ config: built.config, proxy_url: proxyUrl.trim() || undefined });
      if (!isCurrent(gen)) return;
      setVerified({
        title: `Azure Blob 连接正常：${result.container || state.container}`,
        detail: result.endpoint,
      });
      notify.success('Azure Blob 连接验证成功');
    } catch (err) {
      if (isCurrent(gen)) {
        notify.error(err instanceof Error ? err.message : 'Azure Blob 连接验证失败');
      }
    } finally {
      if (isCurrent(gen)) {
        setVerifying(false);
      }
    }
  };

  return (
    <AuthSection>
      <Banner
        type="info"
        description="Azure Blob 是对象存储；空目录通过 directory marker 保留。目录改名会使用服务端 Copy + Delete。"
      />
      <AuthField label="认证方式">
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
      </AuthField>

      <div className="cs-grid-2">
        <AuthField label="容器 Container" required hint="3–63 位小写字母、数字或连字符。">
          <Input
            value={state.container}
            onChange={(value) => patch({ container: value })}
            placeholder="my-container"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
        <AuthField label="服务 Endpoint（可选）" hint="Azure China、US Gov 或 Azurite 时填写；留空使用全球 Azure。">
          <Input
            value={state.endpoint}
            onChange={(value) => patch({ endpoint: value })}
            placeholder="https://account.blob.core.windows.net"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
      </div>

      {state.authMode === 'key' && (
        <div className="cs-grid-2">
          <AuthField label="Storage Account" required>
            <Input
              value={state.account}
              onChange={(value) => patch({ account: value })}
              placeholder="accountname"
              className="cs-mono"
              disabled={disabled}
            />
          </AuthField>
          <AuthField label="Account Key" required>
            <Input
              mode="password"
              value={state.key}
              onChange={(value) => patch({ key: value })}
              placeholder={isEdit && state.hasKey ? '已保存；留空保持不变' : 'Storage Account Key'}
              className="cs-mono"
              disabled={disabled}
            />
          </AuthField>
        </div>
      )}

      {state.authMode === 'sas' && (
        <AuthField label="SAS URL" required hint="支持账户级或容器级 SAS；容器级 SAS 的容器名必须与上方一致。">
          <Input
            mode="password"
            value={state.sasUrl}
            onChange={(value) => patch({ sasUrl: value })}
            placeholder={isEdit && state.hasSasUrl ? '已保存；留空保持不变' : 'https://account.blob.core.windows.net/container?sv=...'}
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
      )}

      {state.authMode === 'connection_string' && (
        <AuthField label="Connection String" required hint="可包含 AccountKey、SAS 或 Azurite 的 BlobEndpoint。">
          <Input
            mode="password"
            value={state.connectionString}
            onChange={(value) => patch({ connectionString: value })}
            placeholder={isEdit && state.hasConnectionString ? '已保存；留空保持不变' : 'DefaultEndpointsProtocol=https;AccountName=...;AccountKey=...'}
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
      )}

      {state.authMode === 'entra' && (
        <>
          <div className="cs-grid-2">
            <AuthField label="Storage Account" required>
              <Input
                value={state.account}
                onChange={(value) => patch({ account: value })}
                placeholder="accountname"
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
            <AuthField label="Tenant ID" required>
              <Input
                value={state.tenant}
                onChange={(value) => patch({ tenant: value })}
                placeholder="directory (tenant) ID"
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
          </div>
          <div className="cs-grid-2">
            <AuthField label="Client ID" required>
              <Input
                value={state.clientId}
                onChange={(value) => patch({ clientId: value })}
                placeholder="application (client) ID"
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
            <AuthField label="Client Secret" required>
              <Input
                mode="password"
                value={state.clientSecret}
                onChange={(value) => patch({ clientSecret: value })}
                placeholder={isEdit && state.hasClientSecret ? '已保存；留空保持不变' : 'Client Secret Value'}
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
          </div>
        </>
      )}

      {state.authMode === 'msi' && (
        <>
          <AuthField label="Storage Account" required>
            <Input
              value={state.account}
              onChange={(value) => patch({ account: value })}
              placeholder="accountname"
              className="cs-mono"
              disabled={disabled}
            />
          </AuthField>
          <div className="cs-grid-2">
            <AuthField label="MSI Client ID（可选）" hint="用户分配身份填 Client ID。">
              <Input
                value={state.msiClientId}
                onChange={(value) => patch({ msiClientId: value })}
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
            <AuthField label="MSI Resource ID（可选）">
              <Input
                value={state.msiMiResId}
                onChange={(value) => patch({ msiMiResId: value })}
                placeholder="/subscriptions/.../userAssignedIdentities/..."
                className="cs-mono"
                disabled={disabled}
              />
            </AuthField>
          </div>
          <Text type="tertiary" size="small">MSI 仅在 Azure VM、容器实例等支持托管身份的运行环境可用。</Text>
        </>
      )}

      <Collapse>
        <Collapse.Panel header="Azure 高级传输选项" itemKey="azure-adv">
          <AuthSection>
            <div className="cs-grid-2">
              <AuthField label="分片大小 chunk_size" hint="1Mi–256Mi，默认 4Mi。">
                <Input
                  value={state.chunkSize}
                  onChange={(value) => patch({ chunkSize: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </AuthField>
              <AuthField label="分片并发 upload_concurrency" hint="1–64，默认 16。">
                <Input
                  value={state.uploadConcurrency}
                  onChange={(value) => patch({ uploadConcurrency: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </AuthField>
            </div>
            <div className="cs-grid-2">
              <AuthField label="复制分片阈值 copy_cutoff">
                <Input
                  value={state.copyCutoff}
                  onChange={(value) => patch({ copyCutoff: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </AuthField>
              <AuthField label="复制并发 copy_concurrency">
                <Input
                  value={state.copyConcurrency}
                  onChange={(value) => patch({ copyConcurrency: value })}
                  className="cs-mono"
                  disabled={disabled}
                />
              </AuthField>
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
          </AuthSection>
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
        <SavedSecretTag show={isEdit && state.hasKey}>已保存 Account Key</SavedSecretTag>
        <SavedSecretTag show={isEdit && state.hasSasUrl}>已保存 SAS</SavedSecretTag>
        <SavedSecretTag show={isEdit && state.hasConnectionString}>已保存连接串</SavedSecretTag>
      </Space>
      <VerifyResultCard result={verified} />
    </AuthSection>
  );
}

function SeafileFields({
  state,
  onChange,
  isEdit,
  existingConfig,
  proxyUrl,
  active,
  disabled,
}: {
  state: SeafileAuthState;
  onChange: (patch: Partial<SeafileAuthState>) => void;
  isEdit: boolean;
  existingConfig: Record<string, string>;
  proxyUrl: string;
  active: boolean;
  disabled?: boolean;
}) {
  const [authing, setAuthing] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [verified, setVerified] = useState<{ title: string; detail?: string } | null>(null);
  const { genRef, isCurrent } = useActiveRequestGuard(active);

  useEffect(() => {
    if (!active) {
      setAuthing(false);
      setVerifying(false);
      setVerified(null);
    }
  }, [active]);

  const patch = (next: Partial<SeafileAuthState>) => {
    genRef.current += 1;
    setAuthing(false);
    setVerifying(false);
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
    const gen = ++genRef.current;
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
      if (!isCurrent(gen)) return;
      if (result.requires_2fa) {
        onChange({ requires2FA: true, authToken: '', hasAuthToken: false });
        notify.info(result.message || '请输入两步验证码后重试');
        return;
      }
      if (!result.auth_token) {
        notify.error('Seafile 未返回 Auth Token');
        return;
      }
      onChange({
        authToken: result.auth_token,
        hasAuthToken: true,
        password: '',
        otp: '',
        requires2FA: false,
      });
      notify.success('Seafile Auth Token 获取成功');
    } catch (err) {
      if (isCurrent(gen)) {
        notify.error(err instanceof Error ? err.message : 'Seafile 认证失败');
      }
    } finally {
      if (isCurrent(gen)) {
        setAuthing(false);
      }
    }
  };

  const verify = async () => {
    const built = buildSeafileConfig(state, isEdit, existingConfig);
    if ('error' in built) {
      notify.warning(built.error);
      return;
    }
    const gen = ++genRef.current;
    setVerifying(true);
    try {
      const result = await api.verifySeafile({ config: built.config, proxy_url: proxyUrl.trim() || undefined });
      if (!isCurrent(gen)) return;
      setVerified({
        title: `Seafile 连接正常${result.library ? `：${result.library}` : ''}`,
        detail: result.url,
      });
      notify.success('Seafile 连接验证成功');
    } catch (err) {
      if (isCurrent(gen)) {
        notify.error(err instanceof Error ? err.message : 'Seafile 连接验证失败');
      }
    } finally {
      if (isCurrent(gen)) {
        setVerifying(false);
      }
    }
  };

  return (
    <AuthSection>
      <Banner
        type="info"
        description="OpenSync 会先用账号密码（可带 2FA）换取 auth_token，只保存 token，不保存密码。"
      />
      <AuthField label="Seafile 服务地址" required hint="例如 https://seafile.example.com/；支持子路径部署。">
        <Input
          value={state.url}
          onChange={(value) => patch({ url: value })}
          placeholder="https://seafile.example.com/"
          className="cs-mono"
          disabled={disabled}
        />
      </AuthField>
      <div className="cs-grid-2">
        <AuthField label="用户名" required>
          <Input
            value={state.user}
            onChange={(value) => patch({ user: value })}
            placeholder="user@example.com"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
        <AuthField label="密码" required>
          <Input
            mode="password"
            value={state.password}
            onChange={(value) => patch({ password: value })}
            placeholder="仅用于换取 Auth Token"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
      </div>
      {state.requires2FA ? (
        <AuthField label="两步验证码" hint="输入认证器 App 生成的 6 位动态验证码。">
          <Input
            value={state.otp}
            onChange={(value) => patch({ otp: value })}
            placeholder="123456"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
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
        <SavedSecretTag show={hasAnyToken}>已获取 Auth Token</SavedSecretTag>
      </Space>

      <Collapse>
        <Collapse.Panel header="手动导入 Auth Token（高级）" itemKey="seafile-token">
          <AuthField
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
          </AuthField>
        </Collapse.Panel>
      </Collapse>

      <div className="cs-grid-2">
        <AuthField label="资料库 Library" hint="留空表示 root 模式（仅非加密库）；加密库必须填写。">
          <Input
            value={state.library}
            onChange={(value) => patch({ library: value })}
            placeholder="My Library"
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
        <AuthField label="资料库密码 Library Key" hint="仅加密资料库需要；保存时使用 rclone obscure 混淆。">
          <Input
            mode="password"
            value={state.libraryKey}
            onChange={(value) => patch({ libraryKey: value })}
            placeholder={isEdit && state.hasLibraryKey ? '已保存；留空保持不变' : '加密资料库密码'}
            className="cs-mono"
            disabled={disabled}
          />
        </AuthField>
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
      <Text type="tertiary" size="small" style={AUTH_HINT_STYLE}>
        提示：Seafile 加密资料库会忽略 HTTP Range，断点下载会退化为整文件下载。仅支持账号 Auth Token，不支持资料库 API Token。
      </Text>
    </AuthSection>
  );
}

export default function RcloneStorageAuthFields({
  driver,
  state,
  onChange,
  isEdit = false,
  existingConfig = {},
  proxyUrl = '',
  active = true,
  disabled = false,
}: RcloneStorageAuthFieldsProps) {
  const stateRef = useRef(state);
  const onChangeRef = useRef(onChange);
  stateRef.current = state;
  onChangeRef.current = onChange;

  if (driver === 'box') {
    return (
      <BoxFields
        key="box"
        state={state.box}
        onChange={(patch) => onChangeRef.current({ box: { ...stateRef.current.box, ...patch } })}
        isEdit={isEdit}
        existingConfig={existingConfig}
        proxyUrl={proxyUrl}
        active={active}
        disabled={disabled}
      />
    );
  }
  if (driver === 'azureblob') {
    return (
      <AzureBlobFields
        key="azureblob"
        state={state.azureBlob}
        onChange={(patch) => onChangeRef.current({ azureBlob: { ...stateRef.current.azureBlob, ...patch } })}
        isEdit={isEdit}
        existingConfig={existingConfig}
        proxyUrl={proxyUrl}
        active={active}
        disabled={disabled}
      />
    );
  }
  return (
    <SeafileFields
      key="seafile"
      state={state.seafile}
      onChange={(patch) => onChangeRef.current({ seafile: { ...stateRef.current.seafile, ...patch } })}
      isEdit={isEdit}
      existingConfig={existingConfig}
      proxyUrl={proxyUrl}
      active={active}
      disabled={disabled}
    />
  );
}
