import { useMemo } from 'react';
import {
  Banner,
  Button,
  Card,
  Modal,
  Space,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCopy,
  IconLock,
  IconShield,
  IconTerminal,
} from '@douyinfe/semi-icons';
import type { RemoteItem } from '../../lib/api';
import { copyText } from '../../lib/clipboard';
import { DRIVER_META } from '../../lib/format';
import { notify } from '../../lib/notify';
import ProviderIcon from '../ProviderIcon';

const { Text } = Typography;

const MONO_FONT =
  "ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, 'Liberation Mono', monospace";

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
    const vendor =
      cfg.vendor === 'nextcloud' || cfg.vendor === 'owncloud' ? cfg.vendor : 'other';
    baseSection = [
      '[myremote]',
      'type = webdav',
      `url = ${cfg.url || 'https://dav.example.com/'}`,
      `vendor = ${vendor}`,
      `user = ${cfg.user || '<你的 WebDAV 用户名>'}`,
      'pass = <用 rclone obscure 生成的 WebDAV 密码>',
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
  const guide = useMemo(() => (remote ? buildRcloneCryptGuide(remote) : null), [remote]);

  const handleCopy = async (value: string, label: string) => {
    const ok = await copyText(value);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('浏览器限制剪贴板写入，请手动选中复制');
    }
  };

  return (
    <Modal
      visible={visible && Boolean(remote)}
      title={
        remote ? (
          <Space spacing={8}>
            <ProviderIcon driver={remote.driver} size="xs" />
            <span>rclone crypt 独立解密指南 — {remote.name}</span>
          </Space>
        ) : (
          'rclone crypt 独立解密指南'
        )
      }
      width="min(700px, 94vw)"
      centered
      onCancel={onCancel}
      bodyStyle={{ maxHeight: '74vh', overflowY: 'auto', paddingTop: 10 }}
      footer={
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            gap: 10,
            flexWrap: 'wrap',
          }}
        >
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
            description="文件采用标准开源 rclone crypt 格式端到端加密。即便脱离本应用，您也可在任意电脑上使用官方 rclone CLI 配合个人备份口令独立解密恢复全部数据。"
          />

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
            style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
            bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 8 }}
          >
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Space spacing={6}>
                <IconShield style={{ color: 'var(--semi-color-primary)' }} />
                <Text strong>rclone.conf 配置模板</Text>
              </Space>
              <Button
                size="small"
                type="tertiary"
                theme="light"
                icon={<IconCopy />}
                onClick={() => void handleCopy(guide.rcloneConf, 'rclone.conf 配置模板')}
              >
                复制模板
              </Button>
            </div>
            <pre
              className="cs-mono"
              style={{
                fontFamily: MONO_FONT,
                fontSize: 12,
                lineHeight: 1.55,
                margin: 0,
                padding: '10px 12px',
                borderRadius: 6,
                border: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-bg-1)',
                overflowX: 'auto',
                whiteSpace: 'pre',
                userSelect: 'all',
              }}
            >
              {guide.rcloneConf}
            </pre>
            <Text size="small" type="tertiary">
              写入 <span style={{ fontFamily: MONO_FONT }}>~/.config/rclone/rclone.conf</span>，并将{' '}
              <span style={{ fontFamily: MONO_FONT }}>password</span> /{' '}
              <span style={{ fontFamily: MONO_FONT }}>password2</span> 替换为{' '}
              <span style={{ fontFamily: MONO_FONT }}>rclone obscure</span> 生成的密文。
            </Text>
          </Card>

          {/* Step-by-step CLI commands */}
          <Card
            style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
            bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
          >
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Space spacing={6}>
                <IconTerminal style={{ color: 'var(--semi-color-text-1)' }} />
                <Text strong>独立解密与挂载命令</Text>
              </Space>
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
            </div>

            {guide.commands.map((item) => (
              <div
                key={item.step}
                style={{
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 6,
                  padding: '9px 11px',
                  borderRadius: 6,
                  border: '1px solid var(--semi-color-border)',
                  backgroundColor: 'var(--semi-color-bg-1)',
                }}
              >
                <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                  <Tag size="small" color="grey" type="light">
                    {item.step}
                  </Tag>
                  <Text size="small" type="secondary">
                    {item.desc}
                  </Text>
                </div>
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 8,
                    flexWrap: 'wrap',
                  }}
                >
                  <span
                    className="cs-mono"
                    style={{
                      flex: 1,
                      minWidth: 200,
                      fontFamily: MONO_FONT,
                      fontSize: 12,
                      padding: '4px 8px',
                      borderRadius: 4,
                      border: '1px solid var(--semi-color-border)',
                      backgroundColor: 'var(--semi-color-fill-0)',
                      wordBreak: 'break-all',
                      userSelect: 'all',
                    }}
                  >
                    {item.cmd}
                  </span>
                  <Button
                    size="small"
                    type="tertiary"
                    theme="light"
                    icon={<IconCopy />}
                    onClick={() => void handleCopy(item.cmd, `${item.step} 命令`)}
                  >
                    复制
                  </Button>
                </div>
              </div>
            ))}
          </Card>
        </div>
      )}
    </Modal>
  );
}
