import { memo } from 'react';
import {
  Banner,
  Button,
  Card,
  Checkbox,
  Col,
  Input,
  InputGroup,
  Row,
  Space,
  Tag,
  Tree,
  Typography,
} from '@douyinfe/semi-ui';
import type { TreeNodeData, Value as TreeValue } from '@douyinfe/semi-ui/lib/es/tree';
import { IconLock, IconRefresh } from '@douyinfe/semi-icons';
import type { RemoteItem, SyncTaskItem } from '../../lib/api';
import {
  PERSONAL_VAULT_FOLDERS,
  formatLocalPathConflictMessage,
  type LocalPathConflict,
} from '../../lib/cloudsync';
import type { SyncModeKey } from '../../lib/format';
import FolderPickerModal from '../FolderPickerModal';
import { EmptyState, ListSkeleton } from '../SemiFeedback';

const { Text } = Typography;

export interface TaskFolderSectionProps {
  isEditing: boolean;
  mode: SyncModeKey;
  remote: RemoteItem | null;
  targetRemoteId?: string;
  excludeTaskId?: string;
  allTasks: SyncTaskItem[];
  localPath: string;
  remotePath: string;
  localPathConflict: LocalPathConflict | null;
  vaultFilterAvailable: boolean;
  vaultFilterUnknown: boolean;
  excludePersonalVault: boolean;
  excludedFolders: string[];
  orphanedExcludedFolders: string[];
  treeLoading: boolean;
  treeError: string;
  semiTreeData: TreeNodeData[];
  checkedTreeKeys: string[];
  expandedTreeKeys: string[];
  onLocalPathChange: (nextPath: string) => void;
  onRemotePathChange: (nextPath: string) => void;
  onOpenPicker: (mode: 'local' | 'remote') => void;
  onExcludePersonalVaultChange: (checked: boolean) => void;
  onReloadTree: () => void;
  onExpandTree: (keys: string[]) => void;
  onLoadTreeNode: (treeNode?: TreeNodeData) => Promise<void>;
  onTreeChange: (val?: TreeValue) => void;
  onRemoveOrphanedFolder: (folder: string) => void;
}

const TaskFolderSection = memo(function TaskFolderSection({
  isEditing,
  mode,
  remote,
  targetRemoteId,
  excludeTaskId,
  allTasks,
  localPath,
  remotePath,
  localPathConflict,
  vaultFilterAvailable,
  vaultFilterUnknown,
  excludePersonalVault,
  excludedFolders,
  orphanedExcludedFolders,
  treeLoading,
  treeError,
  semiTreeData,
  checkedTreeKeys,
  expandedTreeKeys,
  onLocalPathChange,
  onRemotePathChange,
  onOpenPicker,
  onExcludePersonalVaultChange,
  onReloadTree,
  onExpandTree,
  onLoadTreeNode,
  onTreeChange,
  onRemoveOrphanedFolder,
}: TaskFolderSectionProps) {
  const hasSelectedLocalPath = Boolean(localPath.trim());

  return (
    <>
      <Row gutter={[12, 12]}>
        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">
              {mode === 'mirror_download' ? '目标目录' : '源目录'}（本地 NAS 授权目录）*
            </label>
            {isEditing ? (
              <InputGroup style={{ display: 'flex', width: '100%' }}>
                <Input
                  value={localPath}
                  onChange={onLocalPathChange}
                  placeholder="请选择本地目录"
                  className="cs-mono"
                  style={{ flex: 1 }}
                />
                <Button theme="light" type="tertiary" onClick={() => onOpenPicker('local')}>
                  浏览
                </Button>
              </InputGroup>
            ) : (
              <>
                <Input
                  value={localPath}
                  onChange={onLocalPathChange}
                  placeholder="请选择本地目录"
                  className="cs-mono"
                />
                <FolderPickerModal
                  inline
                  visible
                  mode="local"
                  remoteId={targetRemoteId}
                  remoteName={remote?.name}
                  initialPath={localPath}
                  existingTasks={allTasks}
                  excludeTaskId={excludeTaskId}
                  onSelect={onLocalPathChange}
                />
              </>
            )}
          </div>
        </Col>

        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">
              {mode === 'mirror_upload' ? '目标目录' : mode === 'mirror_download' ? '源目录' : '远端路径'}（
              {remote?.name ?? '云盘'}）*
            </label>
            {isEditing ? (
              <InputGroup style={{ display: 'flex', width: '100%' }}>
                <Input
                  value={remotePath}
                  onChange={onRemotePathChange}
                  placeholder="/"
                  className="cs-mono"
                  style={{ flex: 1 }}
                />
                <Button
                  theme="light"
                  type="tertiary"
                  disabled={!remote}
                  onClick={() => onOpenPicker('remote')}
                >
                  浏览
                </Button>
              </InputGroup>
            ) : (
              <>
                <Input
                  value={remotePath}
                  onChange={onRemotePathChange}
                  placeholder="/"
                  className="cs-mono"
                />
                <FolderPickerModal
                  inline
                  visible
                  mode="remote"
                  remoteId={targetRemoteId}
                  remoteName={remote?.name}
                  initialPath={remotePath}
                  existingTasks={allTasks}
                  excludeTaskId={excludeTaskId}
                  onSelect={onRemotePathChange}
                />
              </>
            )}
          </div>
        </Col>
      </Row>

      {localPathConflict && (
        <Banner
          fullMode={false}
          type="warning"
          bordered
          closeIcon={null}
          description={formatLocalPathConflictMessage(localPathConflict, localPath)}
        />
      )}

      {vaultFilterUnknown && (
        <Text type="tertiary">未能识别 OneDrive 类型，可在文件过滤中手动排除个人保管库。</Text>
      )}
      {vaultFilterAvailable && (
        <Checkbox
          checked={excludePersonalVault}
          onChange={(e) => onExcludePersonalVaultChange(Boolean(e.target.checked))}
        >
          跳过个人保管库（按根目录名称匹配：{PERSONAL_VAULT_FOLDERS.join('、')}）
        </Checkbox>
      )}

      {/* Selective Sync Subdirectory Tree */}
      {hasSelectedLocalPath && (
        <div>
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              marginBottom: 6,
              gap: 8,
              flexWrap: 'wrap',
            }}
          >
            <label className="cs-field-label">选择性同步（勾选需要同步的子目录）</label>
            <Space spacing={6}>
              <Tag size="small" color="grey" type="light">
                已排除 {excludedFolders.length} 个子目录
              </Tag>
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconRefresh />}
                loading={treeLoading}
                onClick={onReloadTree}
                aria-label="刷新子目录"
              />
            </Space>
          </div>

          <Card
            bodyStyle={{
              padding: '8px 10px',
              minHeight: 120,
              maxHeight: 200,
              overflowY: 'auto',
            }}
          >
            {treeLoading ? (
              <ListSkeleton rows={4} compact />
            ) : treeError ? (
              <EmptyState
                variant="failure"
                layout="horizontal"
                compact
                title="读取子目录失败"
                description={treeError}
              >
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={<IconRefresh />}
                  onClick={onReloadTree}
                >
                  重试
                </Button>
              </EmptyState>
            ) : semiTreeData.length === 0 ? (
              <EmptyState
                variant="noContent"
                layout="horizontal"
                compact
                title="当前本地目录下无子文件夹"
                description="将同步该目录内的全部文件"
              />
            ) : (
              <Tree
                treeData={semiTreeData}
                multiple
                directory
                leafOnly
                checkRelation="related"
                value={checkedTreeKeys}
                expandedKeys={expandedTreeKeys}
                onExpand={(keys) => onExpandTree(keys.map(String))}
                loadData={onLoadTreeNode}
                onChange={onTreeChange}
              />
            )}
          </Card>

          <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 4 }}>
            取消勾选的子目录会自动以 <Text code size="small">/目录名/</Text> 写入忽略规则，同步时跳过该目录及其中文件。
          </Text>

          {orphanedExcludedFolders.length > 0 && (
            <div style={{ marginTop: 6, display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
              <Text size="small" type="tertiary">
                已保存的其他排除目录：
              </Text>
              {orphanedExcludedFolders.map((folder) => (
                <Tag
                  key={folder}
                  size="small"
                  color="grey"
                  type="light"
                  closable
                  onClose={() => onRemoveOrphanedFolder(folder)}
                >
                  <span className="cs-mono">/{folder}/</span>
                </Tag>
              ))}
            </div>
          )}
        </div>
      )}

      {remote?.crypt_enabled && (
        <Banner
          fullMode={false}
          type="info"
          bordered
          closeIcon={null}
          icon={<IconLock />}
          description={
            <Text type="secondary">
              此连接已启用 rclone crypt 端到端加密，本任务将自动继承加密配置（文件名模式：
              <Text code size="small">
                {remote.crypt_config?.filename_encryption || 'standard'}
              </Text>
              ）。
            </Text>
          }
        />
      )}
    </>
  );
});

export default TaskFolderSection;
