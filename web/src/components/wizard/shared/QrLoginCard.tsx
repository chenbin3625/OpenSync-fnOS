import type { ReactNode } from 'react';
import { Banner, Button, Card, Space, Spin, Tag, Typography } from '@douyinfe/semi-ui';
import { IconQrCode, IconRefresh, IconTickCircle } from '@douyinfe/semi-icons';
import { EmptyState, QrCodeSkeleton } from '../../SemiFeedback';
import { AUTH_FIELD_HEADER_STYLE } from './AuthFormPrimitives';
import type { QrSessionStatus } from './useQrAuthSession';

const { Text } = Typography;

export function formatCountdown(sec: number): string {
  const safe = Math.max(0, Math.floor(sec));
  const m = Math.floor(safe / 60);
  const s = safe % 60;
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
}

export interface QrLoginCardProps {
  title: ReactNode;
  titleExtra?: ReactNode;
  qrImage?: string | null;
  qrAlt: string;
  starting: boolean;
  disabled?: boolean;
  status: QrSessionStatus;
  message: string;
  remainingSec: number;
  idleTitle?: string;
  idleDescription: string;
  scanGuide: ReactNode;
  confirmedLabel?: string;
  confirmedSlot?: ReactNode;
  statusLabels?: Partial<Record<QrSessionStatus, string>>;
  startLabel?: string;
  refreshLabel?: string;
  restartLabel?: string;
  hideActionOnExpired?: boolean;
  errorPrefix?: string;
  headerAction?: ReactNode;
  onStart: () => void;
}

export default function QrLoginCard({
  title,
  titleExtra,
  qrImage,
  qrAlt,
  starting,
  disabled = false,
  status,
  message,
  remainingSec,
  idleTitle = '尚未生成登录二维码',
  idleDescription,
  scanGuide,
  confirmedLabel = '已登录',
  confirmedSlot,
  statusLabels,
  startLabel = '获取登录二维码',
  refreshLabel = '刷新二维码',
  restartLabel = '重新扫码',
  hideActionOnExpired = false,
  errorPrefix = '获取二维码失败：',
  headerAction,
  onStart,
}: QrLoginCardProps): JSX.Element {
  const isInactiveQr = status === 'expired' || status === 'denied';
  const defaultActionLabel =
    status === 'idle'
      ? startLabel
      : status === 'confirmed'
        ? restartLabel
        : refreshLabel;

  const statusTag = (() => {
    switch (status) {
      case 'confirmed':
        return (
          <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
            {statusLabels?.confirmed ?? confirmedLabel}
          </Tag>
        );
      case 'scanned':
        return (
          <Tag size="small" color="blue" type="light">
            {statusLabels?.scanned ?? '已扫码，请在手机上确认'}
          </Tag>
        );
      case 'waiting':
      case 'pending':
      case 'slow_down':
        return (
          <>
            <Spin size="small" />
            <Tag size="small" color="blue" type="light">
              {statusLabels?.[status] ?? '等待扫码确认'}
            </Tag>
            <Tag size="small" color="grey" type="light" className="cs-mono">
              剩余 {formatCountdown(remainingSec)}
            </Tag>
          </>
        );
      case 'expired':
        return (
          <Tag size="small" color="red" type="light">
            {statusLabels?.expired ?? '二维码已过期'}
          </Tag>
        );
      case 'denied':
        return (
          <Tag size="small" color="red" type="light">
            {statusLabels?.denied ?? '已拒绝授权'}
          </Tag>
        );
      case 'error':
        return (
          <Tag size="small" color="red" type="light">
            {statusLabels?.error ?? '出错'}
          </Tag>
        );
      default:
        return null;
    }
  })();

  return (
    <Card
      style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
      bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}
    >
      <div style={AUTH_FIELD_HEADER_STYLE}>
        <Space spacing={6} wrap>
          <IconQrCode style={{ color: 'var(--semi-color-primary)' }} />
          <Text strong>{title}</Text>
          {titleExtra}
        </Space>
        <Space spacing={6} wrap>
          {headerAction}
          {!headerAction && !(hideActionOnExpired && status === 'expired') && (
            <Button
              size="small"
              type={status === 'idle' || status === 'error' ? 'primary' : 'tertiary'}
              theme={status === 'idle' || status === 'error' ? 'solid' : 'light'}
              icon={qrImage || status === 'error' ? <IconRefresh /> : <IconQrCode />}
              loading={starting}
              disabled={disabled}
              onClick={onStart}
            >
              {defaultActionLabel}
            </Button>
          )}
        </Space>
      </div>

      {starting ? (
        <QrCodeSkeleton />
      ) : status === 'confirmed' && confirmedSlot ? (
        confirmedSlot
      ) : qrImage ? (
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 16,
            padding: 12,
            borderRadius: 6,
            border: '1px dashed var(--semi-color-border)',
            backgroundColor: 'var(--semi-color-bg-1)',
            flexWrap: 'wrap',
          }}
        >
          <div
            style={{
              position: 'relative',
              display: 'inline-flex',
              padding: 8,
              borderRadius: 6,
              backgroundColor: '#ffffff',
              border: '1px solid var(--semi-color-border)',
              flexShrink: 0,
            }}
          >
            <img
              src={qrImage}
              alt={qrAlt}
              style={{
                display: 'block',
                width: 144,
                height: 144,
                objectFit: 'contain',
                opacity: isInactiveQr ? 0.25 : 1,
              }}
            />
            {isInactiveQr && (
              <div
                style={{
                  position: 'absolute',
                  inset: 0,
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'center',
                }}
              >
                <Button
                  size="small"
                  type="primary"
                  theme="solid"
                  icon={<IconRefresh />}
                  disabled={disabled}
                  onClick={onStart}
                >
                  {refreshLabel}
                </Button>
              </div>
            )}
          </div>
          <div
            style={{
              flex: '1 1 180px',
              minWidth: 0,
              display: 'flex',
              flexDirection: 'column',
              gap: 8,
            }}
          >
            <Space spacing={6} wrap>
              {statusTag}
            </Space>
            {message && (
              <Text size="small" strong={status === 'waiting' || status === 'scanned'}>
                {message}
              </Text>
            )}
            <Text size="small" type="tertiary">
              {scanGuide}
            </Text>
          </div>
        </div>
      ) : status === 'error' ? (
        <Banner
          fullMode={false}
          type="danger"
          bordered
          closeIcon={null}
          description={`${errorPrefix}${message || '请检查网络连接或代理配置后重试'}`}
        />
      ) : (
        <EmptyState
          variant="idle"
          layout="horizontal"
          compact
          title={idleTitle}
          description={idleDescription}
        />
      )}
    </Card>
  );
}
