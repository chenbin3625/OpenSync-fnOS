import type { CSSProperties } from 'react';
import { Button, Popover, Tag, Tooltip, Typography } from '@douyinfe/semi-ui';
import type { PopoverProps } from '@douyinfe/semi-ui/lib/es/popover';
import { IconCopy, IconInfoCircle } from '@douyinfe/semi-icons';
import { isTrimAclPermissionError } from '../lib/aclDiagnosis';
import { copyTextWithToast } from '../lib/clipboard';
import TrimAclHint from './TrimAclHint';

const { Text } = Typography;

export interface ErrorDetailPopoverProps {
  title?: string;
  message: string;
  localPath?: string;
  relPath?: string;
  variant?: 'inline' | 'button' | 'tag' | 'icon';
  label?: string;
  position?: PopoverProps['position'];
  stopPropagation?: boolean;
  showAclHint?: boolean;
  iconTone?: 'danger' | 'muted';
  triggerStyle?: CSSProperties;
}

export default function ErrorDetailPopover({
  title = '原始错误',
  message,
  localPath,
  relPath,
  variant = 'inline',
  label,
  position = 'bottomLeft',
  stopPropagation = false,
  showAclHint = true,
  iconTone = 'danger',
  triggerStyle,
}: ErrorDetailPopoverProps) {
  const rawMessage = message.trim() || '未提供原始错误信息';
  const isAclErr = showAclHint && isTrimAclPermissionError(rawMessage);

  const content = (
    <div
      style={{
        maxWidth: 'min(520px, calc(100vw - 32px))',
        padding: variant === 'button' ? '2px 0' : '10px 12px',
        display: 'flex',
        flexDirection: 'column',
        gap: 8,
      }}
    >
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
        <Text strong type={variant === 'button' ? undefined : 'danger'} size="small">
          {title}
        </Text>
        <Button
          size="small"
          theme="light"
          type="tertiary"
          icon={<IconCopy />}
          onClick={() => void copyTextWithToast(rawMessage, '技术详情已复制', '复制失败，请手动选中复制')}
        >
          复制
        </Button>
      </div>
      <div
        className="cs-code"
        style={{
          maxHeight: 220,
          overflowY: 'auto',
          whiteSpace: 'pre-wrap',
          wordBreak: 'break-word',
          fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
          fontSize: 12,
          lineHeight: 1.6,
          color: variant === 'button' ? undefined : 'var(--semi-color-danger)',
        }}
      >
        {rawMessage}
      </div>
      {isAclErr && (
        <TrimAclHint
          error={rawMessage}
          localPath={localPath}
          relPath={relPath}
          compact
        />
      )}
    </div>
  );

  let trigger: JSX.Element;
  if (variant === 'button') {
    trigger = (
      <Button
        size="small"
        theme="borderless"
        type="tertiary"
        style={triggerStyle}
      >
        {label ?? '查看技术详情'}
      </Button>
    );
  } else if (variant === 'tag') {
    trigger = (
      <Tag
        size="small"
        color={isAclErr ? 'amber' : 'red'}
        type="light"
        style={{ cursor: 'pointer', flexShrink: 0, ...triggerStyle }}
      >
        {label ?? (isAclErr ? '权限排查' : '详情')}
      </Tag>
    );
  } else if (variant === 'icon') {
    trigger = (
      <span
        style={{ display: 'inline-flex', cursor: 'pointer', ...triggerStyle }}
        aria-label={label ?? '查看错误详情'}
      >
        <Tooltip
          content={
            <div style={{ maxWidth: 340, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
              {rawMessage}
            </div>
          }
        >
          <IconInfoCircle
            size="small"
            style={{
              color: iconTone === 'danger' ? 'var(--semi-color-danger)' : 'var(--semi-color-text-2)',
            }}
          />
        </Tooltip>
      </span>
    );
  } else {
    trigger = (
      <span
        style={{
          display: 'flex',
          alignItems: 'center',
          gap: 6,
          cursor: 'pointer',
          minWidth: 0,
          width: '100%',
          ...triggerStyle,
        }}
      >
        <Tooltip
          content={
            <div style={{ maxWidth: 420, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
              {rawMessage}
            </div>
          }
        >
          <Text
            type="danger"
            size="small"
            ellipsis={{ showTooltip: false }}
            style={{
              minWidth: 0,
              flex: '0 1 auto',
              overflow: 'hidden',
              textOverflow: 'ellipsis',
              whiteSpace: 'nowrap',
              textDecoration: 'underline',
              textDecorationStyle: 'dotted',
            }}
          >
            {rawMessage}
          </Text>
        </Tooltip>
        <Tag
          size="small"
          color={isAclErr ? 'amber' : 'red'}
          type="light"
          style={{ flexShrink: 0 }}
        >
          {label ?? (isAclErr ? '权限排查' : '详情')}
        </Tag>
      </span>
    );
  }

  return (
    <Popover
      trigger="click"
      position={position}
      stopPropagation={stopPropagation}
      content={content}
    >
      {trigger}
    </Popover>
  );
}
