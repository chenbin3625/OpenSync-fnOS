/// <reference types="vite/client" />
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
import changelog from '../../../../CHANGELOG.md?raw';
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

function getChangelogNotes(version: string): string | undefined {
  const section = changelog.split(/^## /m).find((entry) => entry.startsWith(`[v${version}]`));
  if (!section) return undefined;

  const [, ...lines] = section.split('\n');
  return lines.join('\n').trim().replace(/(?:^|\n)---$/, '').trimEnd();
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
  const notesVersion = latestVersion || currentVersion;
  const releaseNotes = (notesVersion && getChangelogNotes(notesVersion)) || updateInfo?.release_notes;
  const releaseTitle = updateInfo?.release_name || updateInfo?.tag_name || (notesVersion && `v${notesVersion}`);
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
      className="cs-app-drawer cs-update-drawer"
      bodyStyle={{ paddingBottom: 12 }}
      footer={
        <div className="cs-modal-footer cs-update-footer">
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
      <div className="cs-update-drawer-content">
        {updateInfo?.error && (
          <Banner
            className="cs-update-status"
            type="warning"
            fullMode={false}
            closeIcon={null}
            description={updateInfo.error}
          />
        )}

        {/* Version Comparison Header */}
        <Card
          className="cs-update-summary"
          bodyStyle={{ padding: '14px' }}
        >
          <div className="cs-update-summary-row">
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

            <Space className="cs-update-summary-meta" spacing={8} wrap>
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
            <Space className="cs-update-repository" spacing={8} wrap align="center">
              <Text type="secondary" size="small">
                GitHub 仓库
              </Text>
              <Text
                size="small"
                link={{ href: `https://github.com/${githubRepo}`, target: '_blank', rel: 'noopener noreferrer' }}
              >
                {githubRepo}
              </Text>
            </Space>
          )}

          {!hasUpdate && latestVersion && !updateInfo?.error && (
            <div className="cs-update-summary-message">
              <Text size="small" type="success">
                当前已是最新版本，无需更新。
              </Text>
            </div>
          )}
          {!latestVersion && updateInfo?.checked_at && !updateInfo.error ? (
            <div className="cs-update-summary-message">
              <Text size="small" type="secondary">未找到已发布的正式版本</Text>
            </div>
          ) : null}
        </Card>

        {/* Recommended Download Package */}
        {hasUpdate && recommended && (
          <Card
            className="cs-update-download-card"
            bodyStyle={{ padding: '14px' }}
          >
            <div className="cs-update-download-row">
              <div className="cs-update-download-info">
                <Space spacing={6} align="center" wrap>
                  <Tag size="small" color="blue" type="light">
                    推荐安装包
                  </Tag>
                  <Text strong className="cs-mono" style={{ wordBreak: 'break-all' }}>
                    {recommended.name}
                  </Text>
                </Space>
                <div className="cs-update-helper">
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
            <div className="cs-update-download-note">
              <Text size="small" type="secondary">
                升级说明：下载 <span className="cs-mono">.fpk</span> 安装包后，在飞牛 fnOS「应用中心 → 手动安装」中上传覆盖安装即可，原有连接与同步任务数据会自动保留。
              </Text>
            </div>
          </Card>
        )}

        {/* Release Notes */}
        {releaseNotes && (
          <div className="cs-update-section">
            <Title heading={6} className="cs-update-section-title">
              {releaseTitle ? `更新日志（${releaseTitle}）` : '更新日志'}
            </Title>
            <Card
              className="cs-update-release-notes-card"
              bodyStyle={{
                padding: '10px 14px',
                maxHeight: 220,
                overflowY: 'auto',
              }}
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
                  {releaseNotes}
                </Markdown>
              </div>
            </Card>
          </div>
        )}

        {/* All Release Assets (Collapsible) */}
        {assets.length > 0 && (
          <div className="cs-update-section cs-update-assets">
            <Button
              className="cs-update-assets-toggle"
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
              <Card className="cs-update-assets-card" bodyStyle={{ padding: 0 }}>
                <List
                  size="small"
                  split
                  dataSource={assets}
                  renderItem={(asset) => (
                    <List.Item
                      key={asset.name}
                      className="cs-update-asset-item"
                      main={
                        <div style={{ minWidth: 0 }}>
                          <Space spacing={6} wrap>
                            <Text className="cs-mono" style={{ wordBreak: 'break-all' }}>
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
