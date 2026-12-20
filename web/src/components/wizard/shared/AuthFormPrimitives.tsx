import type { CSSProperties, ReactNode } from 'react';
import { Card, Progress, Space, Tag, Typography } from '@douyinfe/semi-ui';
import { IconTickCircle } from '@douyinfe/semi-icons';
import { formatBytes } from '../../../lib/format';

const { Text } = Typography;

export const AUTH_SECTION_STYLE: CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

export const AUTH_FIELD_STYLE: CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
  minWidth: 0,
};

export const AUTH_FIELD_HEADER_STYLE: CSSProperties = {
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'space-between',
  gap: 8,
  flexWrap: 'wrap',
};

export const AUTH_LABEL_STYLE: CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
  display: 'inline-flex',
  alignItems: 'center',
  gap: 6,
};

export const AUTH_HINT_STYLE: CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

export const AUTH_ERROR_STYLE: CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-danger)',
  lineHeight: 1.5,
};

export const AUTH_GRID_STYLE: CSSProperties = {
  display: 'grid',
  gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))',
  gap: 12,
};

export function AuthSection({
  children,
  style,
  className,
}: {
  children: ReactNode;
  style?: CSSProperties;
  className?: string;
}): JSX.Element {
  return (
    <div className={className} style={style ? { ...AUTH_SECTION_STYLE, ...style } : AUTH_SECTION_STYLE}>
      {children}
    </div>
  );
}

export function AuthField({
  label,
  htmlFor,
  required = false,
  extra,
  hint,
  error,
  children,
}: {
  label: ReactNode;
  htmlFor?: string;
  required?: boolean;
  extra?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  children: ReactNode;
}): JSX.Element {
  const labelNode = (
    <label htmlFor={htmlFor} style={AUTH_LABEL_STYLE}>
      {label}
      {required ? <Text type="danger"> *</Text> : null}
    </label>
  );
  return (
    <div style={AUTH_FIELD_STYLE}>
      {extra ? (
        <div style={AUTH_FIELD_HEADER_STYLE}>
          {labelNode}
          {extra}
        </div>
      ) : (
        labelNode
      )}
      {children}
      {error ? (
        <div style={AUTH_ERROR_STYLE}>{error}</div>
      ) : hint ? (
        <div style={AUTH_HINT_STYLE}>{hint}</div>
      ) : null}
    </div>
  );
}

export function SavedSecretTag({
  show,
  children = '已配置',
}: {
  show: boolean;
  children?: ReactNode;
}): JSX.Element | null {
  if (!show) return null;
  return (
    <Tag size="small" color="grey" type="light">
      {children}
    </Tag>
  );
}

export function VerifyResultCard({
  result,
}: {
  result: { title: ReactNode; detail?: ReactNode; badge?: ReactNode } | null;
}): JSX.Element | null {
  if (!result) return null;
  return (
    <Card
      style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
      bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 4 }}
    >
      <div style={AUTH_FIELD_HEADER_STYLE}>
        <Space spacing={6} wrap>
          <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
          <Text strong>{result.title}</Text>
        </Space>
        {result.badge}
      </div>
      {result.detail ? (
        <Text type="tertiary" size="small" className="cs-mono" style={{ wordBreak: 'break-all' }}>
          {result.detail}
        </Text>
      ) : null}
    </Card>
  );
}

export function QuotaVerifyCard({
  title,
  badge,
  usedBytes,
  totalBytes,
  progressLabel,
  detail,
  footer,
}: {
  title: ReactNode;
  badge?: ReactNode;
  usedBytes: number;
  totalBytes: number;
  progressLabel: string;
  detail?: ReactNode;
  footer?: ReactNode;
}): JSX.Element {
  const percent = totalBytes > 0 ? Math.min(100, Math.round((usedBytes / totalBytes) * 100)) : 0;
  return (
    <Card
      style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
      bodyStyle={{ padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 6 }}
    >
      <div style={AUTH_FIELD_HEADER_STYLE}>
        <Space spacing={6} wrap>
          <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
          <Text strong>{title}</Text>
          {badge}
        </Space>
        {totalBytes > 0 && (
          <Text type="secondary" size="small" className="cs-mono">
            {formatBytes(usedBytes)} / {formatBytes(totalBytes)} ({percent}%)
          </Text>
        )}
      </div>
      {totalBytes > 0 && (
        <Progress
          percent={percent}
          size="small"
          stroke={percent > 90 ? 'var(--semi-color-danger)' : 'var(--semi-color-primary)'}
          aria-label={progressLabel}
        />
      )}
      {detail}
      {footer}
    </Card>
  );
}
