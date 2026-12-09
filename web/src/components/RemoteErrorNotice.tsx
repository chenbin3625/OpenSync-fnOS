import { Banner, Button, Popover, Typography } from '@douyinfe/semi-ui';
import { IconCopy } from '@douyinfe/semi-icons';
import { copyText } from '../lib/clipboard';
import { notify } from '../lib/notify';
import { describeRemoteError } from '../lib/remoteError';

const { Text } = Typography;

export interface RemoteErrorNoticeProps {
  message?: string;
  status?: string;
  onEdit: () => void;
  onTest?: () => void;
  testing?: boolean;
}

export default function RemoteErrorNotice({
  message,
  status,
  onEdit,
  onTest,
  testing = false,
}: RemoteErrorNoticeProps) {
  const errorInfo = describeRemoteError(message, status);
  const rawMessage = message?.trim() || '未提供原始错误信息';

  const handleCopy = async () => {
    const copied = await copyText(rawMessage);
    if (copied) {
      notify.success('技术详情已复制');
    } else {
      notify.error('复制失败，请手动选择技术详情');
    }
  };

  return (
    <Banner
      fullMode={false}
      type="danger"
      bordered
      closeIcon={null}
      title={errorInfo.summary}
      description={
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8, minWidth: 0 }}>
          <span>{errorInfo.hint}</span>
          <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8 }}>
            <Button size="small" theme="solid" type="danger" onClick={onEdit}>
              {errorInfo.actionLabel}
            </Button>
            {onTest && (
              <Button
                size="small"
                theme="light"
                type="tertiary"
                loading={testing}
                disabled={testing}
                onClick={onTest}
              >
                测试连接
              </Button>
            )}
            <Popover
              trigger="click"
              position="bottomLeft"
              content={
                <div
                  style={{
                    maxWidth: 'min(520px, calc(100vw - 48px))',
                    display: 'flex',
                    flexDirection: 'column',
                    gap: 10,
                  }}
                >
                  <Text strong size="small">
                    原始错误
                  </Text>
                  <div
                    style={{
                      maxHeight: 220,
                      overflowY: 'auto',
                      whiteSpace: 'pre-wrap',
                      wordBreak: 'break-word',
                      fontFamily:
                        'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
                      fontSize: 12,
                      lineHeight: 1.6,
                    }}
                  >
                    {rawMessage}
                  </div>
                  <div style={{ display: 'flex', justifyContent: 'flex-end' }}>
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => void handleCopy()}
                    >
                      复制
                    </Button>
                  </div>
                </div>
              }
            >
              <Button size="small" theme="borderless" type="tertiary">
                查看技术详情
              </Button>
            </Popover>
          </div>
        </div>
      }
    />
  );
}
