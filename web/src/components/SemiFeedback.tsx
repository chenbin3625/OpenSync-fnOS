import type { CSSProperties, ReactNode } from 'react';
import {
  Badge,
  Card,
  Col,
  Empty,
  Layout,
  Row,
  Skeleton,
  Space,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import type { BadgeType } from '@douyinfe/semi-ui/lib/es/badge';
import type { TagColor } from '@douyinfe/semi-ui/lib/es/tag';
import {
  IllustrationFailure,
  IllustrationFailureDark,
  IllustrationIdle,
  IllustrationIdleDark,
  IllustrationNoAccess,
  IllustrationNoAccessDark,
  IllustrationNoContent,
  IllustrationNoContentDark,
  IllustrationNoResult,
  IllustrationNoResultDark,
  IllustrationSuccess,
  IllustrationSuccessDark,
} from '@douyinfe/semi-illustrations';

const { Text } = Typography;

/* =====================================================================
   1. EmptyState — Semi Design Empty + Official Light/Dark Illustrations
   ===================================================================== */

export type EmptyVariant =
  | 'noContent'
  | 'noResult'
  | 'idle'
  | 'success'
  | 'failure'
  | 'noAccess';

export interface EmptyStateProps {
  variant?: EmptyVariant;
  title?: ReactNode;
  description?: ReactNode;
  layout?: 'vertical' | 'horizontal';
  compact?: boolean;
  style?: CSSProperties;
  children?: ReactNode;
}

function getIllustrationPair(variant: EmptyVariant, sizePx: number) {
  const svgStyle: CSSProperties = { width: sizePx, height: sizePx };
  switch (variant) {
    case 'noResult':
      return {
        image: <IllustrationNoResult style={svgStyle} />,
        darkModeImage: <IllustrationNoResultDark style={svgStyle} />,
      };
    case 'idle':
      return {
        image: <IllustrationIdle style={svgStyle} />,
        darkModeImage: <IllustrationIdleDark style={svgStyle} />,
      };
    case 'success':
      return {
        image: <IllustrationSuccess style={svgStyle} />,
        darkModeImage: <IllustrationSuccessDark style={svgStyle} />,
      };
    case 'failure':
      return {
        image: <IllustrationFailure style={svgStyle} />,
        darkModeImage: <IllustrationFailureDark style={svgStyle} />,
      };
    case 'noAccess':
      return {
        image: <IllustrationNoAccess style={svgStyle} />,
        darkModeImage: <IllustrationNoAccessDark style={svgStyle} />,
      };
    case 'noContent':
    default:
      return {
        image: <IllustrationNoContent style={svgStyle} />,
        darkModeImage: <IllustrationNoContentDark style={svgStyle} />,
      };
  }
}

export function EmptyState({
  variant = 'noContent',
  title,
  description,
  layout = 'vertical',
  compact = false,
  style,
  children,
}: EmptyStateProps) {
  const sizePx = compact ? (layout === 'horizontal' ? 68 : 88) : layout === 'horizontal' ? 92 : 120;
  const { image, darkModeImage } = getIllustrationPair(variant, sizePx);

  return (
    <Empty
      layout={layout}
      image={image}
      darkModeImage={darkModeImage}
      imageStyle={{ width: sizePx, height: sizePx }}
      title={title}
      description={description}
      style={{
        padding: compact ? '12px 8px' : '28px 16px',
        ...style,
      }}
    >
      {children}
    </Empty>
  );
}

/* =====================================================================
   2. StatusBadge — Semi Design Badge dot + Typography.Text
   ===================================================================== */

export type StatusTone = 'normal' | 'syncing' | 'warn' | 'error' | 'paused';

const STATUS_BADGE_TYPE: Record<StatusTone, BadgeType> = {
  normal: 'success',
  syncing: 'primary',
  warn: 'warning',
  error: 'danger',
  paused: 'tertiary',
};

export const STATUS_TONE_TAG_COLOR: Record<StatusTone, TagColor> = {
  normal: 'green',
  syncing: 'blue',
  warn: 'amber',
  error: 'red',
  paused: 'grey',
};

export function getBadgeTypeForStatus(tone: StatusTone): BadgeType {
  return STATUS_BADGE_TYPE[tone];
}

export interface StatusBadgeProps {
  tone: StatusTone;
  label?: ReactNode;
  size?: 'small' | 'normal';
  textType?: 'primary' | 'secondary' | 'tertiary' | 'danger' | 'warning' | 'success';
}

export function StatusBadge({
  tone,
  label,
  size = 'small',
  textType,
}: StatusBadgeProps) {
  const resolvedTextType =
    textType ??
    (tone === 'error'
      ? 'danger'
      : tone === 'warn'
        ? 'warning'
        : tone === 'paused'
          ? 'tertiary'
          : 'secondary');

  if (!label) {
    return <Badge dot type={STATUS_BADGE_TYPE[tone]} />;
  }

  return (
    <Space spacing={6} align="center" style={{ display: 'inline-flex' }}>
      <Badge dot type={STATUS_BADGE_TYPE[tone]} />
      <Text size={size} type={resolvedTextType}>
        {label}
      </Text>
    </Space>
  );
}

export interface StatusTagProps {
  label: ReactNode;
  color?: TagColor;
}

export function StatusTag({ label, color = 'grey' }: StatusTagProps) {
  return (
    <span
      title={typeof label === 'string' ? label : undefined}
      style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}
    >
      <Tag size="small" color={color} type="light" style={{ whiteSpace: 'nowrap' }}>
        {label}
      </Tag>
    </span>
  );
}

/* =====================================================================
   3. Semi Design Skeleton Presets
   ===================================================================== */

export function TableSkeleton({
  rows = 5,
  padding = '14px 16px',
}: {
  rows?: number;
  padding?: string;
}) {
  return (
    <div style={{ padding }}>
      <Skeleton
        active
        loading
        placeholder={
          <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            <Row gutter={12}>
              <Col span={4}>
                <Skeleton.Title style={{ width: '75%', height: 14 }} />
              </Col>
              <Col span={5}>
                <Skeleton.Title style={{ width: '65%', height: 14 }} />
              </Col>
              <Col span={9}>
                <Skeleton.Title style={{ width: '50%', height: 14 }} />
              </Col>
              <Col span={3}>
                <Skeleton.Title style={{ width: '70%', height: 14 }} />
              </Col>
              <Col span={3}>
                <Skeleton.Title style={{ width: '65%', height: 14 }} />
              </Col>
            </Row>
            {Array.from({ length: rows }, (_, idx) => (
              <Row key={idx} gutter={12} align="middle">
                <Col span={4}>
                  <Skeleton.Paragraph rows={1} style={{ width: '90%' }} />
                </Col>
                <Col span={5}>
                  <Skeleton.Paragraph rows={1} style={{ width: '80%' }} />
                </Col>
                <Col span={9}>
                  <Skeleton.Paragraph rows={1} style={{ width: idx % 2 === 0 ? '92%' : '76%' }} />
                </Col>
                <Col span={3}>
                  <Skeleton.Paragraph rows={1} style={{ width: '75%' }} />
                </Col>
                <Col span={3}>
                  <Skeleton.Paragraph rows={1} style={{ width: '60%' }} />
                </Col>
              </Row>
            ))}
          </div>
        }
      />
    </div>
  );
}

export function ListSkeleton({
  rows = 4,
  withAvatar = false,
  compact = false,
}: {
  rows?: number;
  withAvatar?: boolean;
  compact?: boolean;
}) {
  return (
    <Skeleton
      active
      loading
      placeholder={
        <div style={{ display: 'flex', flexDirection: 'column', gap: compact ? 8 : 12, padding: compact ? '6px 0' : '10px 12px' }}>
          {Array.from({ length: rows }, (_, idx) => (
            <div key={idx} style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              {withAvatar && (
                <Skeleton.Avatar
                  size={compact ? 'extra-small' : 'small'}
                  shape="square"
                  style={{ flexShrink: 0 }}
                />
              )}
              <div style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column', gap: 5 }}>
                <Skeleton.Title style={{ width: idx % 2 === 0 ? '58%' : '44%', height: compact ? 13 : 15 }} />
                {!compact && (
                  <Skeleton.Paragraph rows={1} style={{ width: idx % 2 === 0 ? '82%' : '68%' }} />
                )}
              </div>
            </div>
          ))}
        </div>
      }
    />
  );
}

export function FormSkeleton({ rows = 3 }: { rows?: number }) {
  return (
    <Skeleton
      active
      loading
      placeholder={
        <div style={{ display: 'flex', flexDirection: 'column', gap: 16, padding: '16px 0' }}>
          <Space spacing={16}>
            <Skeleton.Button style={{ width: 68, height: 24 }} />
            <Skeleton.Button style={{ width: 84, height: 24 }} />
            <Skeleton.Button style={{ width: 84, height: 24 }} />
          </Space>
          {Array.from({ length: rows }, (_, idx) => (
            <Row key={idx} gutter={[16, 12]}>
              <Col xs={24} sm={12}>
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <Skeleton.Title style={{ width: '45%', height: 14 }} />
                  <Skeleton.Button style={{ width: '100%', height: 32 }} />
                  <Skeleton.Paragraph rows={1} style={{ width: '80%' }} />
                </div>
              </Col>
              <Col xs={24} sm={12}>
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <Skeleton.Title style={{ width: '50%', height: 14 }} />
                  <Skeleton.Button style={{ width: '100%', height: 32 }} />
                  <Skeleton.Paragraph rows={1} style={{ width: '75%' }} />
                </div>
              </Col>
            </Row>
          ))}
        </div>
      }
    />
  );
}

export function QrCodeSkeleton() {
  return (
    <Skeleton
      active
      loading
      placeholder={
        <div style={{ display: 'flex', alignItems: 'center', gap: 16, padding: 8, flexWrap: 'wrap' }}>
          <Skeleton.Image style={{ width: 144, height: 144, borderRadius: 6, flexShrink: 0 }} />
          <div style={{ flex: 1, minWidth: 180, display: 'flex', flexDirection: 'column', gap: 10 }}>
            <Space spacing={8}>
              <Skeleton.Button style={{ width: 84, height: 24 }} />
              <Skeleton.Button style={{ width: 72, height: 24 }} />
            </Space>
            <Skeleton.Title style={{ width: '72%' }} />
            <Skeleton.Paragraph rows={2} />
          </div>
        </div>
      }
    />
  );
}

export function AppShellSkeleton() {
  return (
    <Layout hasSider className="cs-body">
      <Layout.Sider className="cs-sidebar" style={{ width: 'var(--cs-sidebar-width)' }}>
        <div className="cs-sidebar-head">
          <Skeleton active loading placeholder={<Skeleton.Title style={{ width: 96, height: 16 }} />} />
        </div>
        <div className="cs-sidebar-list">
          <ListSkeleton rows={4} withAvatar />
        </div>
        <div className="cs-sidebar-footer">
          <Skeleton
            active
            loading
            placeholder={
              <Space spacing={8}>
                <Skeleton.Button style={{ width: 28, height: 24 }} />
                <Skeleton.Button style={{ width: 28, height: 24 }} />
                <Skeleton.Button style={{ width: 56, height: 24 }} />
              </Space>
            }
          />
          <Skeleton
            active
            loading
            placeholder={
              <Space spacing={8}>
                <Skeleton.Button style={{ width: 28, height: 24 }} />
                <Skeleton.Button style={{ width: 28, height: 24 }} />
              </Space>
            }
          />
        </div>
      </Layout.Sider>

      <Layout.Content className="cs-main">
        <div className="cs-conn-header">
          <Skeleton
            active
            loading
            placeholder={
              <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                <Skeleton.Avatar size="small" shape="square" />
                <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                  <Skeleton.Title style={{ width: 160, height: 16 }} />
                  <Skeleton.Paragraph rows={1} style={{ width: 240 }} />
                </div>
              </div>
            }
          />
          <Skeleton
            active
            loading
            placeholder={
              <Space spacing={8}>
                <Skeleton.Button style={{ width: 84, height: 26 }} />
                <Skeleton.Button style={{ width: 84, height: 26 }} />
              </Space>
            }
          />
        </div>

        <div style={{ padding: '14px 20px', overflowY: 'auto', flex: 1 }}>
          <div className="cs-stack">
            <Skeleton
              active
              loading
              placeholder={
                <Space spacing={20} style={{ marginBottom: 4 }}>
                  <Skeleton.Title style={{ width: 42, height: 16 }} />
                  <Skeleton.Title style={{ width: 64, height: 16 }} />
                  <Skeleton.Title style={{ width: 42, height: 16 }} />
                  <Skeleton.Title style={{ width: 42, height: 16 }} />
                  <Skeleton.Title style={{ width: 64, height: 16 }} />
                </Space>
              }
            />

            <Row gutter={[12, 12]}>
              {Array.from({ length: 4 }, (_, idx) => (
                <Col key={idx} xs={12} sm={12} lg={6}>
                  <Card bodyStyle={{ padding: '14px 16px' }}>
                    <Skeleton
                      active
                      loading
                      placeholder={
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                          <Skeleton.Title style={{ width: '42%', height: 13 }} />
                          <Skeleton.Title style={{ width: '68%', height: 22 }} />
                          <Skeleton.Paragraph rows={1} style={{ width: '85%' }} />
                        </div>
                      }
                    />
                  </Card>
                </Col>
              ))}
            </Row>

            <Row gutter={[12, 12]}>
              <Col xs={24} lg={12}>
                <Card bodyStyle={{ padding: '14px 16px' }}>
                  <Skeleton
                    active
                    loading
                    placeholder={
                      <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
                        <Skeleton.Title style={{ width: 120, height: 16 }} />
                        <Skeleton.Image style={{ width: '100%', height: 128, borderRadius: 6 }} />
                      </div>
                    }
                  />
                </Card>
              </Col>
              <Col xs={24} lg={12}>
                <Card bodyStyle={{ padding: '14px 16px' }}>
                  <ListSkeleton rows={3} />
                </Card>
              </Col>
            </Row>

            <Card bodyStyle={{ padding: 0 }}>
              <TableSkeleton rows={4} />
            </Card>
          </div>
        </div>
      </Layout.Content>
    </Layout>
  );
}
