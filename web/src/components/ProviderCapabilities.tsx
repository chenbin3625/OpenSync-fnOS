import { useState } from 'react';
import { Banner, Button, Popover, Tag, Typography } from '@douyinfe/semi-ui';
import { IconInfoCircle } from '@douyinfe/semi-icons';
import { useQuery } from '@tanstack/react-query';
import { api, type CapabilityRecommendation, type RemoteItem } from '../lib/api';
import type { DriverKey } from '../lib/format';
import { useViewport } from '../lib/useViewport';

const { Text } = Typography;

/**
 * Loads the capability report of a saved connection. The query key includes
 * the connection revision so edits refresh it.
 */
function useRemoteCapabilities(
  remote: Pick<RemoteItem, 'id' | 'updated_at'> | null | undefined,
) {
  return useQuery({
    queryKey: ['remote-capabilities', remote?.id, remote?.updated_at],
    queryFn: ({ signal }) => api.getRemoteCapabilities(remote!.id, { signal }),
    enabled: Boolean(remote?.id),
    staleTime: 60_000,
    retry: false,
  });
}

/**
 * Hover/click hint shown while choosing a driver. The capability list comes
 * from the backend driver defaults; the saved connection re-probes the real backend.
 */
export function DriverCapabilityTip({ driver }: { driver: DriverKey }) {
  const { isMobile } = useViewport();
  const [visible, setVisible] = useState(false);
  const { data, isLoading, isError, error } = useQuery({
    queryKey: ['driver-capabilities', driver],
    queryFn: ({ signal }) => api.getDriverCapabilities(driver, signal),
    enabled: visible,
    staleTime: 5 * 60_000,
    retry: false,
  });

  return (
    <Popover
      position="right"
      trigger={isMobile ? 'click' : 'hover'}
      visible={visible}
      onVisibleChange={setVisible}
      showArrow
      guardFocus={false}
      content={
        <div className="cs-cap-tooltip">
          <div className="cs-cap-tooltip-head">
            <Text strong>云盘能力</Text>
            <Text size="small" type="tertiary">
              驱动默认
            </Text>
          </div>
          {isLoading ? (
            <Text size="small" type="tertiary">
              正在读取…
            </Text>
          ) : isError || !data ? (
            <Text size="small" type="danger">
              读取失败：{error instanceof Error ? error.message : '未知错误'}
            </Text>
          ) : (
            <>
              <div className="cs-cap-tooltip-grid">
                {data.items.map((item) => (
                  <div key={item.key} className="cs-cap-tooltip-item" title={item.impact}>
                    <Text size="small" type="secondary">
                      {item.label}
                    </Text>
                    <Tag size="small" type="light" color={item.supported ? 'green' : 'orange'}>
                      {item.value}
                    </Tag>
                  </div>
                ))}
              </div>
              <Text size="small" type="tertiary">
                添加连接后会根据账号与网络环境重新探测。
              </Text>
            </>
          )}
        </div>
      }
    >
      <Button
        className="cs-cap-tip-icon"
        style={{ width: 16, padding: 0 }}
        theme="borderless"
        type="tertiary"
        size="small"
        icon={<IconInfoCircle size="small" />}
        aria-label={`查看 ${driver} 云盘能力`}
        onClick={(event) => event.stopPropagation()}
      />
    </Popover>
  );
}

export interface CapabilityRecommendationsProps {
  remote: Pick<RemoteItem, 'id' | 'updated_at'> | null | undefined;
  /**
   * Current values of task fields the caller can apply, keyed by recommendation
   * field. Recommendations for fields the caller does not expose are hidden.
   */
  current?: Record<string, unknown>;
  onApply?: (field: string, value: CapabilityRecommendation['value']) => void;
  /** Extra caveat appended below the list, e.g. pending crypt changes not yet saved. */
  note?: string;
}

/** Task setting suggestions derived from the connection capabilities. */
export function CapabilityRecommendations({ remote, current, onApply, note }: CapabilityRecommendationsProps) {
  const { data } = useRemoteCapabilities(remote);
  const recs = (data?.recommendations ?? []).filter(
    (rec) => !rec.field || !current || rec.field in current,
  );
  if (recs.length === 0) return null;

  return (
    <Banner
      type="info"
      fullMode={false}
      bordered
      title="根据云盘能力的推荐设置"
      description={
        <div className="cs-cap-recs">
          {recs.map((rec) => {
            const applicable =
              rec.field !== undefined && rec.value !== undefined && onApply && current && rec.field in current;
            const applied = applicable && current[rec.field!] === rec.value;
            return (
              <div key={rec.key} className="cs-cap-rec">
                <div className="cs-cap-head">
                  <Text strong size="small">
                    {rec.title}
                  </Text>
                  {applicable &&
                    (applied ? (
                      <Tag size="small" type="light" color="green">
                        已采用
                      </Tag>
                    ) : (
                      <Button size="small" theme="borderless" onClick={() => onApply(rec.field!, rec.value)}>
                        采用
                      </Button>
                    ))}
                </div>
                <Text size="small" type="tertiary">
                  {rec.detail}
                </Text>
              </div>
            );
          })}
          {note && (
            <Text size="small" type="warning">
              {note}
            </Text>
          )}
        </div>
      }
    />
  );
}
