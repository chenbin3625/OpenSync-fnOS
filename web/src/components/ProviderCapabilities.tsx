import { useState } from 'react';
import { Banner, Button, Card, Popover, Skeleton, Tag, Tooltip, Typography } from '@douyinfe/semi-ui';
import { IconInfoCircle, IconRefresh } from '@douyinfe/semi-icons';
import { useQuery } from '@tanstack/react-query';
import { api, type CapabilityRecommendation, type RemoteItem, type SyncTaskItem } from '../lib/api';
import type { DriverKey } from '../lib/format';

const { Text } = Typography;

/**
 * Loads the capability report of a saved connection. The query key includes
 * the fields that change the report (connection revision and task intervals)
 * so edits refresh it.
 */
export function useRemoteCapabilities(
  remote: Pick<RemoteItem, 'id' | 'updated_at'> | null | undefined,
  tasks?: SyncTaskItem[],
) {
  const taskKey = (tasks ?? [])
    .map((t) => `${t.id}:${t.mode}:${t.scan_interval_sec}:${t.delta_interval_sec}:${t.compression_enabled ? 1 : 0}`)
    .join('|');
  return useQuery({
    queryKey: ['remote-capabilities', remote?.id, remote?.updated_at, taskKey],
    queryFn: ({ signal }) => api.getRemoteCapabilities(remote!.id, signal),
    enabled: Boolean(remote?.id),
    staleTime: 60_000,
    retry: false,
  });
}

/**
 * Connection capability list. Items come straight from the backend, so a new
 * driver shows its capabilities without frontend changes.
 */
export function ProviderCapabilitiesCard({ remote, tasks }: { remote: RemoteItem; tasks: SyncTaskItem[] }) {
  const { data, isLoading, isError, error, isFetching, refetch } = useRemoteCapabilities(remote, tasks);

  return (
    <Card
      title="云盘能力"
      headerExtraContent={
        <Tooltip content="重新读取云盘能力" position="left">
          <Button
            size="small"
            theme="borderless"
            type="tertiary"
            icon={<IconRefresh />}
            loading={isFetching}
            onClick={() => void refetch()}
            aria-label="重新读取云盘能力"
          />
        </Tooltip>
      }
      bodyStyle={{ padding: '8px 16px 12px' }}
    >
      {isLoading ? (
        <Skeleton loading active placeholder={<Skeleton.Paragraph rows={4} />} />
      ) : isError || !data ? (
        <Text type="danger" size="small">
          读取云盘能力失败：{error instanceof Error ? error.message : '未知错误'}
        </Text>
      ) : (
        <>
          {data.source === 'driver_default' && (
            <Banner
              type="info"
              fullMode={false}
              bordered
              style={{ marginBottom: 8 }}
              description={
                data.probe_error
                  ? `暂时无法连接云盘，以下为该驱动的默认能力（${data.probe_error}）`
                  : '以下为该驱动的默认能力'
              }
            />
          )}
          <div className="cs-cap-list">
            {data.items.map((item) => (
              <div key={item.key} className="cs-cap-row">
                <div className="cs-cap-head">
                  <Text strong size="small">
                    {item.label}
                  </Text>
                  <Tag size="small" type="light" color={item.supported ? 'green' : 'orange'}>
                    {item.value}
                  </Tag>
                </div>
                <Text size="small" type="tertiary" className="cs-cap-impact">
                  {item.impact}
                </Text>
              </div>
            ))}
          </div>
        </>
      )}
    </Card>
  );
}

/**
 * Hover hint shown while choosing a driver. The capability list comes from the
 * backend driver defaults; the saved connection re-probes the real backend.
 */
export function DriverCapabilityTip({ driver }: { driver: DriverKey }) {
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
      trigger="custom"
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
        onClick={(event) => {
          event.stopPropagation();
          setVisible((current) => !current);
        }}
        onMouseEnter={() => setVisible(true)}
        onMouseLeave={() => setVisible(false)}
        onFocus={() => setVisible(true)}
        onBlur={() => setVisible(false)}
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
