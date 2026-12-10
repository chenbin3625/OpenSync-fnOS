import { useState } from 'react';
import Markdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import {
  Banner,
  Button,
  Card,
  Collapsible,
  List,
  SideSheet,
  Space,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconChevronDown,
  IconChevronUp,
  IconDownload,
  IconExternalOpen,
  IconRefresh,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import { api, type ReleaseAsset, type UpdateCheckResult } from '../../lib/api';
import { formatBytes } from '../../lib/format';

const { Text, Title } = Typography;

export interface UpdateModalProps {
  visible: boolean;
  currentVersion?: string;
  githubRepo?: string;
  updateInfo?: UpdateCheckResult;
  checking: boolean;
  isDismissed: boolean;
  onCancel: () => void;
  onRecheck: () => void;
  onDismissVersion: (version: string) => void;
}

function formatPublishedAt(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  });
}

function triggerAssetDownload(asset: ReleaseAsset) {
  const url = api.updateAssetDownloadUrl(asset.name);
  const a = document.createElement('a');
  a.href = url;
  a.download = asset.name;
  a.rel = 'noopener noreferrer';
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
}

export default function UpdateModal({
  visible,
  currentVersion,
  githubRepo,
  updateInfo,
  checking,
  isDismissed,
  onCancel,
  onRecheck,
  onDismissVersion,
}: UpdateModalProps) {
  const [showAllAssets, setShowAllAssets] = useState(true);

  const hasUpdate = Boolean(updateInfo?.has_update);
  const latestVersion = updateInfo?.latest_version || '';
  const recommended = updateInfo?.recommended_asset;
  const assets = updateInfo?.assets ?? [];
  const publishedText = formatPublishedAt(updateInfo?.published_at);

  return (
    <SideSheet
      visible={visible}
      onCancel={onCancel}
      title={hasUpdate ? `发现新版本 v${latestVersion}` : '版本与更新'}
      placement="right"
      width="min(680px, 100vw)"
      className="cs-app-drawer"
      bodyStyle={{ paddingBottom: 12 }}
      footer={
        <div className="cs-modal-footer">
          <Space spacing={8} wrap>
            <Button
              theme="light"
              type="tertiary"
              icon={<IconRefresh />}
              loading={checking}
              onClick={onRecheck}
            >
              检查更新
            </Button>
            {hasUpdate && latestVersion && !isDismissed && (
              <Button
                theme="borderless"
                type="tertiary"
                onClick={() => {
                  onDismissVersion(latestVersion);
                  onCancel();
                }}
              >
                忽略此版本
              </Button>
            )}
            {updateInfo?.release_url && (
              <Button
                theme="light"
                type="tertiary"
                icon={<IconExternalOpen />}
                onClick={() =>
                  window.open(updateInfo.release_url, '_blank', 'noopener,noreferrer')
                }
              >
                GitHub Release
              </Button>
            )}
            {recommended ? (
              <Button
                theme="solid"
                type="primary"
                icon={<IconDownload />}
                onClick={() => triggerAssetDownload(recommended)}
              >
                下载更新包
              </Button>
            ) : (
              <Button theme="solid" type="primary" onClick={onCancel}>
                关闭
              </Button>
            )}
          </Space>
        </div>
      }
    >
      <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
        {updateInfo?.error && (
          <Banner
            type="warning"
            fullMode={false}
            closeIcon={null}
            description={updateInfo.error}
          />
        )}

        {/* Version Comparison Header */}
        <Card
          bodyStyle={{ padding: '12px 14px' }}
          style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
        >
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              flexWrap: 'wrap',
              gap: 10,
            }}
          >
            <Space spacing={8} wrap align="center">
              <Text type="secondary" size="small">
                当前版本
              </Text>
              <Tag size="small" color="grey" type="light">
                <span className="cs-mono">{currentVersion ? `v${currentVersion}` : '—'}</span>
              </Tag>
              {latestVersion && (
                <>
                  <Text type="tertiary" size="small">
                    →
                  </Text>
                  <Text type="secondary" size="small">
                    最新版本
                  </Text>
                  <Tag
                    size="small"
                    color={hasUpdate ? 'green' : 'blue'}
                    type="light"
                    prefixIcon={hasUpdate ? undefined : <IconTickCircle size="small" />}
                  >
                    <span className="cs-mono">v{latestVersion}</span>
                  </Tag>
                </>
              )}
            </Space>

            <Space spacing={8} wrap>
              {updateInfo?.os && updateInfo?.arch && (
                <Tag size="small" color="grey" type="ghost">
                  <span className="cs-mono">
                    {updateInfo.os}/{updateInfo.arch}
                  </span>
                </Tag>
              )}
              {publishedText && (
                <Text size="small" type="tertiary">
                  发布于 {publishedText}
                </Text>
              )}
            </Space>
          </div>

          {githubRepo && (
            <Space spacing={8} wrap align="center" style={{ marginTop: 8 }}>
              <Text type="secondary" size="small">GitHub 仓库</Text>
              <Text
                size="small"
                link={{ href: `https://github.com/${githubRepo}`, target: '_blank', rel: 'noopener noreferrer' }}
              >
                {githubRepo}
              </Text>
            </Space>
          )}

          {!hasUpdate && latestVersion && !updateInfo?.error && (
            <div style={{ marginTop: 8 }}>
              <Text size="small" type="success">
                当前已是最新版本，无需更新。
              </Text>
            </div>
          )}
          {!latestVersion && updateInfo?.checked_at && !updateInfo.error ? (
            <div style={{ marginTop: 8 }}>
              <Text size="small" type="secondary">未找到已发布的正式版本</Text>
            </div>
          ) : null}
        </Card>

        {/* Recommended Download Package */}
        {hasUpdate && recommended && (
          <Card
            bodyStyle={{ padding: '12px 14px' }}
            style={{ borderColor: 'var(--semi-color-primary-light-active)' }}
          >
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 12,
                flexWrap: 'wrap',
              }}
            >
              <div style={{ minWidth: 0, flex: '1 1 240px' }}>
                <Space spacing={6} align="center" wrap>
                  <Tag size="small" color="blue" type="light">
                    推荐安装包
                  </Tag>
                  <Text strong className="cs-mono" style={{ wordBreak: 'break-all' }}>
                    {recommended.name}
                  </Text>
                </Space>
                <div style={{ marginTop: 4 }}>
                  <Text size="small" type="tertiary">
                    文件大小：{formatBytes(recommended.size)} · 通过 NAS 服务端下载（自动复用已配置的全局代理）
                  </Text>
                </div>
              </div>
              <Button
                size="small"
                theme="light"
                type="primary"
                icon={<IconDownload />}
                onClick={() => triggerAssetDownload(recommended)}
              >
                立即下载
              </Button>
            </div>
            <div style={{ marginTop: 10 }}>
              <Text size="small" type="secondary">
                升级说明：下载 <span className="cs-mono">.fpk</span> 安装包后，在飞牛 fnOS「应用中心 → 手动安装」中上传覆盖安装即可，原有连接与同步任务数据会自动保留。
              </Text>
            </div>
          </Card>
        )}

        {/* Release Notes */}
        {updateInfo?.release_notes && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
            <Title heading={6} style={{ margin: 0 }}>
              更新日志（{updateInfo.release_name || updateInfo.tag_name}）
            </Title>
            <Card
              bodyStyle={{
                padding: '10px 14px',
                maxHeight: 220,
                overflowY: 'auto',
              }}
              style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
            >
              <div className="cs-update-release-notes">
                <Markdown
                  remarkPlugins={[remarkGfm]}
                  skipHtml
                  components={{
                    a: ({ node: _node, href, ...props }) => (
                      <a
                        {...props}
                        href={href || undefined}
                        target={href && !href.startsWith('#') ? '_blank' : undefined}
                        rel="noopener noreferrer"
                      />
                    ),
                    table: ({ node: _node, ...props }) => (
                      <div className="cs-update-release-notes-table">
                        <table {...props} />
                      </div>
                    ),
                  }}
                >
                  {updateInfo.release_notes}
                </Markdown>
              </div>
            </Card>
          </div>
        )}

        {/* All Release Assets (Collapsible) */}
        {assets.length > 0 && (
          <div>
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={showAllAssets ? <IconChevronUp /> : <IconChevronDown />}
              iconPosition="right"
              onClick={() => setShowAllAssets((prev) => !prev)}
              style={{ paddingLeft: 0 }}
            >
              全部发布文件（{assets.length}）
            </Button>
            <Collapsible isOpen={showAllAssets}>
              <Card bodyStyle={{ padding: 0 }} style={{ marginTop: 6 }}>
                <List
                  size="small"
                  split
                  dataSource={assets}
                  renderItem={(asset) => (
                    <List.Item
                      key={asset.name}
                      style={{ padding: '8px 12px' }}
                      main={
                        <div style={{ minWidth: 0 }}>
                          <Space spacing={6} wrap>
                            <Text size="small" className="cs-mono" style={{ wordBreak: 'break-all' }}>
                              {asset.name}
                            </Text>
                            {asset.recommended && (
                              <Tag size="small" color="blue" type="light">
                                推荐
                              </Tag>
                            )}
                          </Space>
                          <div>
                            <Text size="small" type="tertiary">
                              {formatBytes(asset.size)}
                            </Text>
                          </div>
                        </div>
                      }
                      extra={
                        <Space spacing={4}>
                          <Button
                            size="small"
                            theme="light"
                            type="tertiary"
                            icon={<IconDownload />}
                            onClick={() => triggerAssetDownload(asset)}
                          >
                            下载
                          </Button>
                          <Button
                            size="small"
                            theme="borderless"
                            type="tertiary"
                            icon={<IconExternalOpen />}
                            onClick={() =>
                              window.open(asset.download_url, '_blank', 'noopener,noreferrer')
                            }
                            aria-label={`在 GitHub 打开 ${asset.name}`}
                          />
                        </Space>
                      }
                    />
                  )}
                />
              </Card>
            </Collapsible>
          </div>
        )}
      </div>
    </SideSheet>
  );
}
