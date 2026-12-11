import { useEffect, useMemo, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Input,
  List,
  RadioGroup,
  Radio,
  SideSheet,
  Space,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCopy,
  IconDownload,
  IconKey,
  IconLock,
  IconShield,
  IconTerminal,
} from '@douyinfe/semi-icons';
import { api, type CryptExportMode, type CryptExportResult, type RemoteItem } from '../../lib/api';
import { copyText } from '../../lib/clipboard';
import { DRIVER_META, NUTSTORE_DAV_URL, isNutstoreWebDAV } from '../../lib/format';
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import ProviderIcon from '../ProviderIcon';
import DecryptDocSheet from './DecryptDocSheet';

const { Text } = Typography;

// Drivers official rclone can open directly; mirrors provider.OfficialRcloneSupports.
const OFFICIAL_RCLONE_DRIVERS = new Set([
  'webdav', 'sftp', 'smb', 's3', 'onedrive', 'gdrive', 'dropbox', 'mega', 'pcloud', 'iclouddrive',
]);

function downloadTextFile(filename: string, content: string) {
  const url = URL.createObjectURL(new Blob([content], { type: 'text/plain;charset=utf-8' }));
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export interface CryptGuideModalProps {
  visible: boolean;
  remote: RemoteItem | null;
  onCancel: () => void;
}

interface CryptGuideCommand {
  step: string;
  desc: string;
  cmd: string;
}

function isMaskedPlaceholder(value: string | undefined): boolean {
  if (!value) return true;
  const trimmed = value.trim();
  return trimmed === '' || /^\*+$/.test(trimmed) || trimmed === '******' || trimmed === '[REDACTED]';
}

function buildRcloneCryptGuide(rm: RemoteItem): {
  filenameEnc: string;
  dirNameEnc: string;
  hasSalt: boolean;
  rcloneConf: string;
  commands: CryptGuideCommand[];
} {
  const filenameEnc = rm.crypt_config?.filename_encryption || 'standard';
  const dirNameEnc = rm.crypt_config?.directory_name_encryption || 'true';
  const hasSalt = Boolean(rm.crypt_config?.password2);
  const cfg = rm.config ?? {};

  let baseSection: string;
  let cryptRemoteTarget: string;

  if (rm.driver === 'webdav') {
    const nutstore = isNutstoreWebDAV(rm.driver, cfg.vendor);
    const vendor =
      cfg.vendor === 'nextcloud' || cfg.vendor === 'owncloud' ? cfg.vendor : 'other';
    baseSection = [
      '[myremote]',
      'type = webdav',
      `url = ${cfg.url?.trim() || (nutstore ? NUTSTORE_DAV_URL : 'https://dav.example.com/')}`,
      `vendor = ${vendor}`,
      `user = ${cfg.user || '<你的 WebDAV 用户名>'}`,
      `pass = <用 rclone obscure 生成的 ${nutstore ? '坚果云第三方应用密码' : 'WebDAV 密码'}密文>`,
    ].join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'onedrive') {
    baseSection = [
      '[myremote]',
      'type = onedrive',
      `region = ${cfg.region === 'cn' ? 'cn' : 'global'}`,
      'token = <运行 rclone authorize "onedrive" 获取的 Token JSON>',
    ].join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'gdrive') {
    baseSection = [
      '[myremote]',
      'type = drive',
      'scope = drive',
      'token = <运行 rclone authorize "drive" 获取的 Token JSON>',
    ].join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'sftp') {
    const lines = [
      '[myremote]',
      'type = sftp',
      `host = ${cfg.host || 'sftp.example.com'}`,
      `port = ${cfg.port || '22'}`,
      `user = ${cfg.user || '<你的 SSH 用户名>'}`,
    ];
    if (cfg.key_pem) {
      lines.push('key_file = /path/to/your_private_key');
      if (cfg.key_file_pass) {
        lines.push('key_file_pass = <用 rclone obscure 生成的私钥口令>');
      }
      if (cfg.pass) {
        lines.push('pass = <用 rclone obscure 生成的 SSH 密码>');
      }
    } else {
      lines.push('pass = <用 rclone obscure 生成的 SSH 密码>');
      lines.push('# key_file = /path/to/your_private_key');
    }
    if (cfg.host_keys && !isMaskedPlaceholder(cfg.host_keys)) {
      lines.push(`host_keys = ${cfg.host_keys}`);
    }
    baseSection = lines.join('\n');
    cryptRemoteTarget = 'myremote:/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 'smb') {
    const lines = [
      '[myremote]',
      'type = smb',
      `host = ${cfg.host || '192.168.1.100'}`,
      `port = ${cfg.port || '445'}`,
      `user = ${cfg.user || '<你的 SMB 用户名>'}`,
      'pass = <用 rclone obscure 生成的 SMB 密码>',
      `domain = ${cfg.domain || 'WORKGROUP'}`,
    ];
    if (cfg.spn && !isMaskedPlaceholder(cfg.spn)) {
      lines.push(`spn = ${cfg.spn}`);
    }
    if (cfg.hide_special_share === 'false') {
      lines.push('hide_special_share = false');
    }
    if (cfg.case_insensitive === 'false') {
      lines.push('case_insensitive = false');
    }
    baseSection = lines.join('\n');
    cryptRemoteTarget = 'myremote:<共享名>/<你在同步任务中配置的远端目录>';
  } else if (rm.driver === 's3') {
    const accessKey =
      cfg.access_key_id && !isMaskedPlaceholder(cfg.access_key_id)
        ? cfg.access_key_id
        : '<你的 Access Key ID>';
    const lines = [
      '[myremote]',
      'type = s3',
      `provider = ${cfg.provider || 'Other'}`,
      `access_key_id = ${accessKey}`,
      'secret_access_key = <你的 Secret Access Key>',
      `region = ${cfg.region || 'us-east-1'}`,
    ];
    if (cfg.endpoint) {
      lines.push(`endpoint = ${cfg.endpoint}`);
    }
    if (cfg.force_path_style === 'true' || cfg.force_path_style === 'false') {
      lines.push(`force_path_style = ${cfg.force_path_style}`);
    }
    if (cfg.storage_class) {
      lines.push(`storage_class = ${cfg.storage_class}`);
    }
    if (cfg.server_side_encryption) {
      lines.push(`server_side_encryption = ${cfg.server_side_encryption}`);
    }
    baseSection = lines.join('\n');
    cryptRemoteTarget = `myremote:${cfg.bucket || '<你的存储桶名>'}/<你在同步任务中配置的远端目录>`;
  } else {
    const drvLabel = DRIVER_META[rm.driver]?.label ?? rm.driver;
    baseSection = [
      '[myremote]',
      `# 开源 rclone 暂未内置${drvLabel}驱动：可先将云端加密目录下载至本地 ./encrypted/ 再离线解密`,
      'type = local',
    ].join('\n');
    cryptRemoteTarget = 'myremote:./encrypted';
  }

  const password2Line = hasSalt
    ? 'password2 = <用 rclone obscure 生成的盐值密文（此连接已配置盐值）>'
    : '# password2 = <可选盐值密文，未配置请保持注释>';

  const cryptSection = [
    '[myremote-crypt]',
    'type = crypt',
    `remote = ${cryptRemoteTarget}`,
    `filename_encryption = ${filenameEnc}`,
    `directory_name_encryption = ${dirNameEnc}`,
    'password = <用 rclone obscure 生成的密文>',
    password2Line,
  ].join('\n');

  const commands: CryptGuideCommand[] = [
    {
      step: 'Step 1',
      desc: '将加密密码转换为 rclone.conf 所需的 obscure 密文（如配置了盐值 password2 请同样执行）',
      cmd: 'rclone obscure "你的密码"',
    },
    {
      step: 'Step 2',
      desc: '列出并核对解密后的远端目录与明文文件名',
      cmd: 'rclone ls myremote-crypt:/',
    },
    {
      step: 'Step 3',
      desc: '将云端密文完整解密并恢复到本地 ./decrypted/ 目录',
      cmd: 'rclone copy myremote-crypt:/ ./decrypted/ --progress',
    },
    {
      step: 'Step 4',
      desc: '可选：以只读方式挂载解密后的虚拟目录到本地 ./mnt 直接浏览文件',
      cmd: 'rclone mount myremote-crypt:/ ./mnt --read-only',
    },
  ];

  return {
    filenameEnc,
    dirNameEnc,
    hasSalt,
    rcloneConf: `${baseSection}\n\n${cryptSection}`,
    commands,
  };
}

export default function CryptGuideModal({ visible, remote, onCancel }: CryptGuideModalProps) {
  const { isMobile } = useViewport();
  const guide = useMemo(() => (remote ? buildRcloneCryptGuide(remote) : null), [remote]);
  const supportsOnline = Boolean(remote && OFFICIAL_RCLONE_DRIVERS.has(remote.driver));
  const [docOpen, setDocOpen] = useState(false);
  const [adminPassword, setAdminPassword] = useState('');
  const [exportMode, setExportMode] = useState<CryptExportMode>('remote');
  const [exporting, setExporting] = useState(false);
  const [exported, setExported] = useState<CryptExportResult | null>(null);

  useEffect(() => {
    setAdminPassword('');
    setExported(null);
    setExportMode(remote && OFFICIAL_RCLONE_DRIVERS.has(remote.driver) ? 'remote' : 'local');
  }, [remote, visible]);

  const handleExport = async () => {
    if (!remote) return;
    if (!adminPassword) {
      notify.warning('请输入 fnOS 管理员密码');
      return;
    }
    setExporting(true);
    try {
      const res = await api.exportRemoteCrypt(remote.id, {
        admin_password: adminPassword,
        mode: exportMode,
      });
      setExported(res);
      notify.success('已生成 rclone 配置，请妥善保管');
    } catch (err) {
      notify.error(`导出失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setAdminPassword('');
      setExporting(false);
    }
  };

  const handleCopy = async (value: string, label: string) => {
    const ok = await copyText(value);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('浏览器限制剪贴板写入，请手动选中复制');
    }
  };

  return (
    <SideSheet
      visible={visible && Boolean(remote)}
      title={
        remote ? (
          <Space spacing={8} wrap>
            <ProviderIcon
              driver={remote.driver}
              vendor={remote.config?.vendor}
              size="xs"
            />
            <span>rclone crypt 独立解密指南 — {remote.name}</span>
          </Space>
        ) : (
          'rclone crypt 独立解密指南'
        )
      }
      placement="right"
      width="min(760px, 100vw)"
      className="cs-app-drawer"
      onCancel={onCancel}
      bodyStyle={{ paddingTop: isMobile ? 8 : 10 }}
      footer={
        <div className="cs-modal-footer">
          <Text type="tertiary" size="small">
            出于安全考量，界面不回显明文加密密码，请使用个人备份口令
          </Text>
          <Button type="primary" theme="solid" onClick={onCancel}>
            我知道了
          </Button>
        </div>
      }
    >
      {remote && guide && (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <Banner
            fullMode={false}
            type="info"
            bordered
            closeIcon={null}
            description={
              <span>
                文件采用标准开源 rclone crypt 格式端到端加密。即便脱离本应用，您也可在任意电脑上使用官方 rclone CLI
                配合个人备份口令独立解密恢复全部数据。
                <Button
                  theme="borderless"
                  size="small"
                  style={{ padding: '0 4px', height: 'auto' }}
                  onClick={() => setDocOpen(true)}
                >
                  查看完整离线解密说明
                </Button>
              </span>
            }
          />
          {isNutstoreWebDAV(remote.driver, remote.config?.vendor) && (
            <Banner
              fullMode={false}
              type="warning"
              bordered
              closeIcon={null}
              description="官方 rclone 的通用 WebDAV 配置只读取坚果云目录的第一页，每页最多 750 项。恢复大型目录时，请先用坚果云客户端同步完整的加密目录，再使用 rclone 的 local 后端进行本地解密。"
            />
          )}

          <Card
            title={
              <Space spacing={6}>
                <IconKey style={{ color: 'var(--semi-color-warning)' }} />
                <span>导出 rclone 配置</span>
              </Space>
            }
            headerLine
            headerStyle={{ padding: '10px 14px' }}
            bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
          >
            <Text size="small" type="secondary">
              生成包含加密密码、盐值（rclone obscure 格式）、文件名加密参数、各同步任务远端目录与压缩层的完整
              rclone.conf 片段，可直接交给官方 rclone 使用。网盘账号凭证不会导出。
            </Text>
            <RadioGroup
              type="button"
              value={exportMode}
              onChange={(e) => setExportMode(e.target.value as CryptExportMode)}
            >
              <Radio value="remote" disabled={!supportsOnline}>
                在线直连网盘
              </Radio>
              <Radio value="local">离线解密已下载的密文</Radio>
            </RadioGroup>
            {!supportsOnline && (
              <Text size="small" type="tertiary">
                官方 rclone 未内置此网盘驱动，只能先下载加密目录再离线解密。
              </Text>
            )}
            <Space spacing={8} wrap style={{ width: '100%' }}>
              <Input
                mode="password"
                value={adminPassword}
                onChange={setAdminPassword}
                onEnterPress={() => void handleExport()}
                placeholder="再次输入 fnOS 管理员密码"
                autoComplete="current-password"
                style={{ width: isMobile ? '100%' : 260 }}
              />
              <Button
                type="warning"
                theme="solid"
                loading={exporting}
                disabled={!adminPassword}
                onClick={() => void handleExport()}
              >
                验证并导出
              </Button>
            </Space>
            {exported && (
              <>
                <Banner
                  fullMode={false}
                  type="warning"
                  bordered
                  closeIcon={null}
                  description="rclone obscure 只是可逆混淆，任何拿到此配置的人都能还原出加密密码。请像保管密码一样保管它，用完后删除。"
                />
                <pre className="cs-code" style={{ userSelect: 'all', maxHeight: 320, overflow: 'auto' }}>
                  {exported.config}
                </pre>
                <Space spacing={8} wrap>
                  <Button
                    size="small"
                    icon={<IconCopy />}
                    onClick={() => void handleCopy(exported.config, ' rclone 配置')}
                  >
                    复制
                  </Button>
                  <Button
                    size="small"
                    icon={<IconDownload />}
                    onClick={() => downloadTextFile('rclone.conf', exported.config)}
                  >
                    下载 rclone.conf
                  </Button>
                </Space>
                <List
                  size="small"
                  split
                  dataSource={exported.entries}
                  renderItem={(entry) => (
                    <List.Item
                      key={entry.remote}
                      style={{ padding: '6px 0' }}
                      main={
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
                          <Space spacing={6} wrap>
                            <Tag size="small" color="grey" type="light">
                              远端目录 {entry.remote_path}
                            </Tag>
                            {entry.compression_enabled && (
                              <Tag size="small" color="blue" type="light">
                                压缩 {entry.compression_mode}
                              </Tag>
                            )}
                          </Space>
                          <Text code size="small" copyable style={{ wordBreak: 'break-all' }}>
                            {`rclone --config ./rclone.conf copy ${entry.remote}: ./decrypted/ --progress`}
                          </Text>
                        </div>
                      }
                    />
                  )}
                />
              </>
            )}
          </Card>

          <Space wrap spacing={6}>
            <Tag size="small" color="grey" type="light">
              底层网盘: {DRIVER_META[remote.driver]?.label ?? remote.driver}
            </Tag>
            <Tag size="small" color="grey" type="light" prefixIcon={<IconLock size="small" />}>
              filename_encryption = {guide.filenameEnc}
            </Tag>
            <Tag size="small" color="grey" type="light">
              directory_name_encryption = {guide.dirNameEnc}
            </Tag>
            <Tag size="small" color="grey" type="light">
              {guide.hasSalt ? '已配置盐值 (password2)' : '未配置盐值'}
            </Tag>
          </Space>

          {/* Standard rclone.conf template */}
          <Card
            title={
              <Space spacing={6}>
                <IconShield style={{ color: 'var(--semi-color-primary)' }} />
                <span>rclone.conf 配置模板</span>
              </Space>
            }
            headerExtraContent={
              <Button
                size="small"
                type="tertiary"
                theme="light"
                icon={<IconCopy />}
                onClick={() => void handleCopy(guide.rcloneConf, 'rclone.conf 配置模板')}
              >
                复制模板
              </Button>
            }
            headerLine
            headerStyle={{ padding: '10px 14px' }}
            bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 8 }}
          >
            <pre className="cs-code" style={{ userSelect: 'all' }}>
              {guide.rcloneConf}
            </pre>
            <Text size="small" type="tertiary">
              写入 <Text code size="small">~/.config/rclone/rclone.conf</Text>，并将{' '}
              <Text code size="small">password</Text> / <Text code size="small">password2</Text>{' '}
              替换为 <Text code size="small">rclone obscure</Text> 生成的密文。
            </Text>
          </Card>

          {/* Step-by-step CLI commands */}
          <Card
            title={
              <Space spacing={6}>
                <IconTerminal style={{ color: 'var(--semi-color-text-1)' }} />
                <span>独立解密与挂载命令</span>
              </Space>
            }
            headerExtraContent={
              <Button
                size="small"
                type="tertiary"
                theme="light"
                icon={<IconCopy />}
                onClick={() =>
                  void handleCopy(
                    guide.commands.map((item) => item.cmd).join('\n'),
                    '全部解密命令',
                  )
                }
              >
                复制全部
              </Button>
            }
            headerLine
            headerStyle={{ padding: '10px 14px' }}
            bodyStyle={{ padding: 0 }}
          >
            <List
              size="small"
              split
              dataSource={guide.commands}
              renderItem={(item) => (
                <List.Item
                  key={item.step}
                  style={{ padding: '10px 14px' }}
                  main={
                    <div style={{ width: '100%', display: 'flex', flexDirection: 'column', gap: 6 }}>
                      <Space spacing={8} wrap>
                        <Tag size="small" color="grey" type="light">
                          {item.step}
                        </Tag>
                        <Text type="secondary">
                          {item.desc}
                        </Text>
                      </Space>
                      <Text
                        code
                        size="small"
                        copyable={{
                          content: item.cmd,
                          onCopy: () => notify.success(`已复制 ${item.step} 命令`),
                        }}
                        style={{ wordBreak: 'break-all' }}
                      >
                        {item.cmd}
                      </Text>
                    </div>
                  }
                />
              )}
            />
          </Card>
        </div>
      )}
      <DecryptDocSheet visible={docOpen} zIndex={1004} onClose={() => setDocOpen(false)} />
    </SideSheet>
  );
}
