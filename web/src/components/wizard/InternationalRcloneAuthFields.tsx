import type { ReactNode } from 'react';
import {
  Banner,
  Input,
  Select,
  Switch,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';

const { Text } = Typography;

export type InternationalRcloneDriver = 'dropbox' | 'mega' | 'pcloud' | 'iclouddrive';

export interface InternationalRcloneAuthState {
  dropboxToken: string;
  dropboxClientId: string;
  dropboxClientSecret: string;
  dropboxChunkSize: string;
  dropboxSharedFiles: boolean;
  dropboxSharedFolders: boolean;
  megaUser: string;
  megaPass: string;
  mega2FA: string;
  megaHardDelete: boolean;
  megaUseHTTPS: boolean;
  pcloudToken: string;
  pcloudUsername: string;
  pcloudPassword: string;
  pcloudHostname: 'api.pcloud.com' | 'eapi.pcloud.com';
  pcloudRootFolderId: string;
  icloudAppleId: string;
  icloudPassword: string;
  icloudTrustToken: string;
  icloudCookies: string;
  icloudClientId: string;
  icloudRegion: 'global' | 'china';
}

export interface InternationalRcloneAuthFieldsProps {
  driver: InternationalRcloneDriver;
  state: InternationalRcloneAuthState;
  onChange: (patch: Partial<InternationalRcloneAuthState>) => void;
  isEdit?: boolean;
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

export function defaultInternationalRcloneAuthState(): InternationalRcloneAuthState {
  return {
    dropboxToken: '',
    dropboxClientId: '',
    dropboxClientSecret: '',
    dropboxChunkSize: '48Mi',
    dropboxSharedFiles: false,
    dropboxSharedFolders: false,
    megaUser: '',
    megaPass: '',
    mega2FA: '',
    megaHardDelete: false,
    megaUseHTTPS: false,
    pcloudToken: '',
    pcloudUsername: '',
    pcloudPassword: '',
    pcloudHostname: 'api.pcloud.com',
    pcloudRootFolderId: 'd0',
    icloudAppleId: '',
    icloudPassword: '',
    icloudTrustToken: '',
    icloudCookies: '',
    icloudClientId: '',
    icloudRegion: 'global',
  };
}

function extractTokenJSON(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const start = trimmed.indexOf('{');
  const end = trimmed.lastIndexOf('}');
  if (start < 0 || end < start) return null;
  try {
    const parsed = JSON.parse(trimmed.slice(start, end + 1));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    if (!parsed.access_token && !parsed.refresh_token) return null;
    return JSON.stringify(parsed);
  } catch {
    return null;
  }
}

function normalizePCloudRoot(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return 'd0';
  if (/^\d+$/.test(trimmed)) return `d${trimmed}`;
  return trimmed;
}

export function buildInternationalRcloneConfig(
  driver: InternationalRcloneDriver,
  state: InternationalRcloneAuthState,
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  if (driver === 'dropbox') {
    const token = extractTokenJSON(state.dropboxToken) ?? (existingConfig.token || null);
    if (!token) return { error: '请粘贴 rclone authorize "dropbox" 输出的完整 token JSON' };
    if (state.dropboxSharedFiles && state.dropboxSharedFolders) {
      return { error: 'shared_files 与 shared_folders 不能同时启用' };
    }
    const chunkSize = state.dropboxChunkSize.trim() || '48Mi';
    if (!/^\d+(?:\.\d+)?(?:[KMGTP]i?)?$/i.test(chunkSize)) {
      return { error: '分片大小格式无效，例如 48Mi' };
    }
    const config: Record<string, string> = {
      chunk_size: chunkSize,
      shared_files: state.dropboxSharedFiles ? 'true' : 'false',
      shared_folders: state.dropboxSharedFolders ? 'true' : 'false',
    };
    if (state.dropboxToken.trim()) config.token = token;
    if (state.dropboxClientId.trim()) config.client_id = state.dropboxClientId.trim();
    if (state.dropboxClientSecret.trim()) config.client_secret = state.dropboxClientSecret.trim();
    return { config };
  }

  if (driver === 'mega') {
    const user = state.megaUser.trim() || existingConfig.user || '';
    const pass = state.megaPass;
    if (!user) return { error: '请填写 MEGA 账号邮箱' };
    if (!pass && !existingConfig.pass) return { error: '请填写 MEGA 账号密码' };
    const config: Record<string, string> = {
      user,
      hard_delete: state.megaHardDelete ? 'true' : 'false',
      use_https: state.megaUseHTTPS ? 'true' : 'false',
    };
    if (pass) config.pass = pass;
    if (state.mega2FA.trim()) config['2fa'] = state.mega2FA.trim();
    return { config };
  }

  if (driver === 'pcloud') {
    const username = state.pcloudUsername.trim() || existingConfig.username || '';
    const hasExistingToken = Boolean(existingConfig.token);
    if (Boolean(username) !== Boolean(state.pcloudPassword)) {
      if (!(username && existingConfig.password && !state.pcloudPassword)) {
        return { error: 'pCloud 用户名与密码需同时填写，或同时留空' };
      }
    }
    const token = state.pcloudToken.trim()
      ? extractTokenJSON(state.pcloudToken)
      : hasExistingToken
        ? existingConfig.token
        : null;
    if (state.pcloudToken.trim() && !token) {
      return { error: 'pCloud Token JSON 格式无效；也可以清空 token 并使用账号密码自动登录' };
    }
    if (!token && (!username || (!state.pcloudPassword && !existingConfig.password))) {
      return { error: '请填写 pCloud Token JSON，或同时填写账号与密码自动获取 token' };
    }
    const config: Record<string, string> = {
      hostname: state.pcloudHostname,
      root_folder_id: normalizePCloudRoot(state.pcloudRootFolderId),
    };
    if (state.pcloudToken.trim() && token) config.token = token;
    if (username) {
      config.username = username;
      if (state.pcloudPassword) config.password = state.pcloudPassword;
    }
    return { config };
  }

  const appleId = state.icloudAppleId.trim() || existingConfig.apple_id || '';
  if (!appleId) return { error: '请填写 Apple ID' };
  if (!state.icloudPassword && !existingConfig.password) return { error: '请填写 Apple ID 密码' };
  if (!state.icloudTrustToken.trim() && !existingConfig.trust_token) return { error: '请填写 iCloud trust_token' };
  const config: Record<string, string> = {
    service: 'drive',
    apple_id: appleId,
    region: state.icloudRegion,
  };
  if (state.icloudPassword) config.password = state.icloudPassword;
  if (state.icloudTrustToken.trim()) config.trust_token = state.icloudTrustToken.trim();
  if (state.icloudCookies.trim()) config.cookies = state.icloudCookies.trim();
  if (state.icloudClientId.trim()) config.client_id = state.icloudClientId.trim();
  return { config };
}

function Field({
  label,
  hint,
  required = false,
  children,
}: {
  label: string;
  hint?: string;
  required?: boolean;
  children: ReactNode;
}): JSX.Element {
  return (
    <div style={FIELD_STYLE}>
      <span style={LABEL_STYLE}>
        {label}
        {required ? <Text type="danger"> *</Text> : null}
      </span>
      {children}
      {hint ? <span style={HINT_STYLE}>{hint}</span> : null}
    </div>
  );
}

export default function InternationalRcloneAuthFields({
  driver,
  state,
  onChange,
  isEdit = false,
}: InternationalRcloneAuthFieldsProps): JSX.Element {
  if (driver === 'dropbox') {
    return (
      <div style={SECTION_STYLE}>
        <Banner
          type="info"
          title="Dropbox 使用 rclone 官方 OAuth Token"
          description='在可联网电脑执行 rclone authorize "dropbox"，把完整 JSON 粘贴到下方。Token 会原样交给 rclone，不做二次 obscure。'
        />
        <Field
          label="Token JSON"
          required
          hint={isEdit ? '留空表示沿用已保存凭据；修改时请粘贴完整新 token。' : '需要 access_token 或 refresh_token。'}
        >
          <TextArea
            rows={5}
            value={state.dropboxToken}
            placeholder='{"access_token":"...","token_type":"bearer","refresh_token":"...","expiry":"..."}'
            onChange={(value) => onChange({ dropboxToken: value })}
          />
        </Field>
        <Field
          label="分片大小"
          hint="Dropbox 大于该大小的文件会分片上传；rclone 默认 48Mi，最大建议不超过 150Mi。"
        >
          <Input
            value={state.dropboxChunkSize}
            placeholder="48Mi"
            onChange={(value) => onChange({ dropboxChunkSize: value })}
          />
        </Field>
        <Field label="BYOC Client ID" hint="可选。填写自己的 Dropbox App Key，留空使用 rclone 内置应用。">
          <Input
            value={state.dropboxClientId}
            autoComplete="off"
            onChange={(value) => onChange({ dropboxClientId: value })}
          />
        </Field>
        <Field label="BYOC Client Secret" hint="可选。该字段不是密码字段，rclone 需要明文 OAuth Secret。">
          <Input
            mode="password"
            value={state.dropboxClientSecret}
            autoComplete="new-password"
            onChange={(value) => onChange({ dropboxClientSecret: value })}
          />
        </Field>
        <Field label="共享模式" hint="共享模式仅适合浏览或单向读取，rclone 在该模式下限制写入、移动与删除。">
          <div style={{ display: 'flex', gap: 24, flexWrap: 'wrap' }}>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.dropboxSharedFiles}
                onChange={(checked) => onChange({ dropboxSharedFiles: checked })}
              />
              <Text>共享文件 shared_files</Text>
            </span>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.dropboxSharedFolders}
                onChange={(checked) => onChange({ dropboxSharedFolders: checked })}
              />
              <Text>共享文件夹 shared_folders</Text>
            </span>
          </div>
        </Field>
      </div>
    );
  }

  if (driver === 'mega') {
    return (
      <div style={SECTION_STYLE}>
        <Banner
          type="warning"
          title="MEGA 接口非官方"
          description="rclone 通过社区维护的 go-mega 客户端接入 MEGA，不是 MEGA 官方开放 API。协议变化、特殊密码字符或高频登录可能导致兼容问题，极端情况下账号会被临时拒绝登录。"
        />
        <Field label="账号邮箱" required>
          <Input
            value={state.megaUser}
            autoComplete="username"
            onChange={(value) => onChange({ megaUser: value })}
          />
        </Field>
        <Field label="密码" required hint="保存时会使用 rclone obscure 加密，后续不会以明文回传到前端。">
          <Input
            mode="password"
            value={state.megaPass}
            autoComplete="new-password"
            onChange={(value) => onChange({ megaPass: value })}
          />
        </Field>
        <Field label="两步验证码" hint="仅首次登录需要；如账号未启用 2FA 请留空。一次性验证码会随配置加密保存。">
          <Input
            value={state.mega2FA}
            autoComplete="one-time-code"
            maxLength={16}
            onChange={(value) => onChange({ mega2FA: value })}
          />
        </Field>
        <Field label="删除行为">
          <div style={{ display: 'flex', gap: 24, flexWrap: 'wrap' }}>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.megaHardDelete}
                onChange={(checked) => onChange({ megaHardDelete: checked })}
              />
              <Text>永久删除 hard_delete</Text>
            </span>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Switch
                checked={state.megaUseHTTPS}
                onChange={(checked) => onChange({ megaUseHTTPS: checked })}
              />
              <Text>传输使用 HTTPS</Text>
            </span>
          </div>
        </Field>
      </div>
    );
  }

  if (driver === 'pcloud') {
    return (
      <div style={SECTION_STYLE}>
        <Banner
          type="info"
          title="pCloud 需要对应区域的 Token 或账号密码"
          description="美国账号连接 api.pcloud.com，欧洲账号连接 eapi.pcloud.com。推荐粘贴 OAuth Token；留空 token 时后端会调用 pCloud userinfo?getauth=1 用账号密码换取 token 并保存。"
        />
        <Field
          label="Token JSON"
          hint="执行 rclone authorize pcloud 后粘贴完整 JSON。留空则使用下方账号密码自动登录；欧洲区域还需将 hostname 选为 eapi.pcloud.com。"
        >
          <TextArea
            rows={5}
            value={state.pcloudToken}
            placeholder='{"access_token":"...","token_type":"bearer","expiry":"..."}'
            onChange={(value) => onChange({ pcloudToken: value })}
          />
        </Field>
        <Field label="数据区域" required>
          <Select
            value={state.pcloudHostname}
            optionList={[
              { value: 'api.pcloud.com', label: '美国 / 全球（api.pcloud.com）' },
              { value: 'eapi.pcloud.com', label: '欧洲（eapi.pcloud.com）' },
            ]}
            onChange={(value) =>
              onChange({ pcloudHostname: value as InternationalRcloneAuthState['pcloudHostname'] })
            }
          />
        </Field>
        <Field label="根目录 ID" hint="默认 d0。填写数字时会自动补上 rclone 的 d 前缀。">
          <Input
            value={state.pcloudRootFolderId}
            placeholder="d0"
            onChange={(value) => onChange({ pcloudRootFolderId: value })}
          />
        </Field>
        <Field label="账号 / Cleanup 用户名" hint="Token 留空时必填，用于自动登录换取 token；填写 token 后仍可提供该账号用于 cleanup 清空回收站。">
          <Input
            value={state.pcloudUsername}
            autoComplete="username"
            onChange={(value) => onChange({ pcloudUsername: value })}
          />
        </Field>
        <Field label="账号密码 / Cleanup 密码">
          <Input
            mode="password"
            value={state.pcloudPassword}
            autoComplete="new-password"
            onChange={(value) => onChange({ pcloudPassword: value })}
          />
        </Field>
      </div>
    );
  }

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="warning"
        title="iCloud Drive 需要定期重新授权"
        description="rclone 使用 Apple 网页接口，不是公开的第三方 Drive API。trust token 通常约 30 天失效，届时必须重新完成 2FA 授权；本功能只接 iCloud Drive，不接 iCloud Photos，也不承诺长期无人值守双向同步。"
      />
      <Field label="Apple ID" required>
        <Input
          value={state.icloudAppleId}
          autoComplete="username"
          onChange={(value) => onChange({ icloudAppleId: value })}
        />
      </Field>
      <Field
        label="Apple ID 密码"
        required
        hint="必须使用 Apple ID 主密码，不能使用 App 专用密码。保存时使用 rclone obscure 加密。"
      >
        <Input
          mode="password"
          value={state.icloudPassword}
          autoComplete="new-password"
          onChange={(value) => onChange({ icloudPassword: value })}
        />
      </Field>
      <Field
        label="Trust Token"
        required
        hint="从 rclone config 生成的 iCloud 配置中获取；约 30 天后失效，需要重新 2FA。"
      >
        <TextArea
          rows={3}
          value={state.icloudTrustToken}
          onChange={(value) => onChange({ icloudTrustToken: value })}
        />
      </Field>
      <Field label="Cookies" hint="可选。从 rclone 配置复制完整 cookies，可减少首次请求的重新认证。">
        <TextArea
          rows={3}
          value={state.icloudCookies}
          onChange={(value) => onChange({ icloudCookies: value })}
        />
      </Field>
      <Field label="区域" hint="rclone v1.76 没有 region 配置项，当前仍使用内置 Apple 端点；中国区仅记录选择，真实账号兼容性需要实机验证。">
        <Select
          value={state.icloudRegion}
          optionList={[
            { value: 'global', label: '全球（Global）' },
            { value: 'china', label: '中国（China）' },
          ]}
          onChange={(value) =>
            onChange({ icloudRegion: value as InternationalRcloneAuthState['icloudRegion'] })
          }
        />
      </Field>
      <Field label="Client ID" hint="高级项，通常留空使用 rclone 默认值。">
        <Input
          value={state.icloudClientId}
          autoComplete="off"
          onChange={(value) => onChange({ icloudClientId: value })}
        />
      </Field>
    </div>
  );
}
