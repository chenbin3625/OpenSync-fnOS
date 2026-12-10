import { Banner, Button, Card, Skeleton, Tag, Tooltip, Typography } from '@douyinfe/semi-ui';
import { IconRefresh } from '@douyinfe/semi-icons';
import { useQuery } from '@tanstack/react-query';
import { api, type CapabilityRecommendation, type RemoteItem, type SyncTaskItem } from '../lib/api';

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
