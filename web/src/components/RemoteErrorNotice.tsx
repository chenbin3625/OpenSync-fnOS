import { Banner, Button } from '@douyinfe/semi-ui';
import { describeRemoteError } from '../lib/remoteError';
import ErrorDetailPopover from './ErrorDetailPopover';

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
            <ErrorDetailPopover
              variant="button"
              title="原始错误"
              label="查看技术详情"
              message={rawMessage}
              showAclHint={false}
            />
          </div>
        </div>
      }
    />
  );
}
