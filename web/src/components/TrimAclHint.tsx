import { Button, Typography } from '@douyinfe/semi-ui';
import { IconAlertTriangle, IconCopy } from '@douyinfe/semi-icons';
import { diagnoseTrimAclError } from '../lib/aclDiagnosis';
import { copyText } from '../lib/clipboard';
import { notify } from '../lib/notify';

const { Text } = Typography;

export interface TrimAclHintProps {
  /** Raw error message to diagnose; renders nothing unless it matches a permission/TrimACL error */
  error?: string | null;
  /** Authorized task/folder local path used to resolve relative paths or build inspect command */
  localPath?: string | null;
  /** Optional relative file path (e.g. from transfer logs) */
  relPath?: string | null;
  /** Compact layout for popovers & mobile cards */
  compact?: boolean;
  /** Force showing the hint even when error text is synthetic (e.g. folder marked unreadable) */
  force?: boolean;
}

export default function TrimAclHint({
  error,
  localPath,
  relPath,
  compact = false,
  force = false,
}: TrimAclHintProps) {
  const effectiveError = force && !error ? 'permission denied' : error;
  const diagnosis = diagnoseTrimAclError(effectiveError, { localPath, relPath });

  if (!diagnosis.isPermissionError) {
    return null;
  }

  const handleCopyCommand = async (cmd: string, label: string) => {
    const ok = await copyText(cmd);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('复制失败，请手动选中复制');
    }
  };

  const showSecondaryInspect =
    !compact &&
    Boolean(diagnosis.fixCommand) &&
    Boolean(diagnosis.rootPath) &&
    diagnosis.rootPath !== diagnosis.offendingPath;

  return (
    <div
      className={`cs-acl-hint${compact ? ' is-compact' : ''}`}
      onClick={(e) => e.stopPropagation()}
    >
      <div className="cs-acl-hint-head">
        <IconAlertTriangle
          size="small"
          style={{ color: 'var(--semi-color-warning)', flexShrink: 0, marginTop: 2 }}
        />
        <Text strong size="small">
          飞牛 TrimACL 权限继承中断排查建议
        </Text>
      </div>

      <div className="cs-acl-hint-body">
        <div className="cs-acl-hint-item">
          <Text size="small" type="secondary">
            <strong>常见原因：</strong>
            飞牛 TrimACL 卷内的子文件或目录曾被 <code>chmod</code> 写入{' '}
            <code>&lt;exclude inheritance permissions&gt;</code>，导致父目录权限继承中断。
          </Text>
        </div>

        <div className="cs-acl-hint-item">
          <Text size="small" type="secondary">
            <strong>方式 1（Web 界面）：</strong>
            在飞牛「文件管理」中对授权根目录重新保存权限，并勾选「应用到子文件夹和文件」。
          </Text>
        </div>

        <div className="cs-acl-hint-item">
          <div className="cs-acl-hint-cmd-head">
            <Text size="small" type="secondary">
              <strong>
                方式 2（SSH {diagnosis.primaryCommandKind === 'fix' ? '修复命令' : '排查命令'}）：
              </strong>
            </Text>
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconCopy />}
              onClick={() =>
                void handleCopyCommand(
                  diagnosis.primaryCommand,
                  diagnosis.primaryCommandKind === 'fix' ? 'TrimACL 修复命令' : 'TrimACL 排查命令',
                )
              }
            >
              复制命令
            </Button>
          </div>
          <pre className="cs-code cs-acl-hint-code">{diagnosis.primaryCommand}</pre>
        </div>

        {showSecondaryInspect && (
          <div className="cs-acl-hint-item">
            <div className="cs-acl-hint-cmd-head">
              <Text size="small" type="tertiary">
                递归排查同目录其余异常条目：
              </Text>
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconCopy />}
                onClick={() => void handleCopyCommand(diagnosis.inspectCommand, 'TrimACL 排查命令')}
              >
                复制
              </Button>
            </div>
            <pre className="cs-code cs-acl-hint-code">{diagnosis.inspectCommand}</pre>
          </div>
        )}
      </div>
    </div>
  );
}
