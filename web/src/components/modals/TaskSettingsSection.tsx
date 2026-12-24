import { memo, type ReactNode } from 'react';
import {
  Banner,
  Button,
  Card,
  Col,
  Collapse,
  InputNumber,
  Radio,
  RadioGroup,
  Row,
  Select,
  Slider,
  Space,
  Switch,
  Typography,
} from '@douyinfe/semi-ui';
import type { RemoteItem, SyncTaskItem } from '../../lib/api';
import { SYNOLOGY_MODE_LABELS, formatSpeedLimitHint } from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DELETE_POLICY_LABELS,
  MIRROR_LOCAL_DELETE_OPTIONS,
  type SyncModeKey,
} from '../../lib/format';
import MirrorModeNotice from '../MirrorModeNotice';
import { CapabilityRecommendations } from '../ProviderCapabilities';
import { BACKUP_POLICY, TaskPolicyExamples } from '../TaskCreationOptions';

const { Text } = Typography;

export interface TaskSettingsSectionProps {
  templateControls: ReactNode;
  isEditing: boolean;
  mirrorMode: boolean;
  mirrorScope: string;
  requiresMirrorAck: boolean;
  mirrorAck: string;
  remote: RemoteItem | null;
  task: SyncTaskItem | null;
  localPath: string;
  remotePath: string;
  mode: SyncModeKey;
  mirrorDeletePolicy: string;
  deletePolicy: string;
  conflictPolicy: string;
  watchEnabled: boolean;
  enabled: boolean;
  scanIntervalSec: number;
  deltaIntervalSec: number;
  fullScanIntervalSec: number;
  hasCustomTaskOrder: boolean;
  priority: 'high' | 'medium' | 'low';
  driverConcurrency: number;
  concurrency: number;
  bwUpKbps: number;
  bwDownKbps: number;
  compressionEnabled: boolean;
  compressionMode: 'gzip' | 'zstd';
  compressionLevel: number;
  normalizeNFC: boolean;
  deleteGuardDisabled: boolean;
  massDeletePct: number;
  massDeleteMinCount: number;
  dirDeleteMinCount: number;
  onApplyBackupPreset: () => void;
  onModeChange: (mode: SyncModeKey) => void;
  onMirrorAckChange: (ack: string) => void;
  onMirrorDeletePolicyChange: (policy: string) => void;
  onDeletePolicyChange: (policy: string) => void;
  onConflictPolicyChange: (policy: string) => void;
  onWatchEnabledChange: (checked: boolean) => void;
  onEnabledChange: (checked: boolean) => void;
  onScanIntervalSecChange: (sec: number) => void;
  onDeltaIntervalSecChange: (sec: number) => void;
  onFullScanIntervalSecChange: (sec: number) => void;
  onPriorityChange: (priority: 'high' | 'medium' | 'low') => void;
  onConcurrencyChange: (value: number) => void;
  onBwUpKbpsChange: (value: number) => void;
  onBwDownKbpsChange: (value: number) => void;
  onCompressionEnabledChange: (checked: boolean) => void;
  onCompressionModeChange: (mode: 'gzip' | 'zstd') => void;
  onCompressionLevelChange: (level: number) => void;
  onNormalizeNFCChange: (checked: boolean) => void;
  onDeleteGuardDisabledChange: (disabled: boolean) => void;
  onMassDeletePctChange: (pct: number) => void;
  onMassDeleteMinCountChange: (count: number) => void;
  onDirDeleteMinCountChange: (count: number) => void;
}

const TaskSettingsSection = memo(function TaskSettingsSection({
  templateControls,
  isEditing,
  mirrorMode,
  mirrorScope,
  requiresMirrorAck,
  mirrorAck,
  remote,
  task,
  localPath,
  remotePath,
  mode,
  mirrorDeletePolicy,
  deletePolicy,
  conflictPolicy,
  watchEnabled,
  enabled,
  scanIntervalSec,
  deltaIntervalSec,
  fullScanIntervalSec,
  hasCustomTaskOrder,
  priority,
  driverConcurrency,
  concurrency,
  bwUpKbps,
  bwDownKbps,
  compressionEnabled,
  compressionMode,
  compressionLevel,
  normalizeNFC,
  deleteGuardDisabled,
  massDeletePct,
  massDeleteMinCount,
  dirDeleteMinCount,
  onApplyBackupPreset,
  onModeChange,
  onMirrorAckChange,
  onMirrorDeletePolicyChange,
  onDeletePolicyChange,
  onConflictPolicyChange,
  onWatchEnabledChange,
  onEnabledChange,
  onScanIntervalSecChange,
  onDeltaIntervalSecChange,
  onFullScanIntervalSecChange,
  onPriorityChange,
  onConcurrencyChange,
  onBwUpKbpsChange,
  onBwDownKbpsChange,
  onCompressionEnabledChange,
  onCompressionModeChange,
  onCompressionLevelChange,
  onNormalizeNFCChange,
  onDeleteGuardDisabledChange,
  onMassDeletePctChange,
  onMassDeleteMinCountChange,
  onDirDeleteMinCountChange,
}: TaskSettingsSectionProps) {
  return (
    <>
      {templateControls}
      {!isEditing && !mirrorMode && (
        <CapabilityRecommendations
          remote={remote}
          current={{ concurrency, conflict_policy: conflictPolicy }}
          onApply={(field, value) => {
            if (field === 'concurrency' && typeof value === 'number') {
              onConcurrencyChange(Math.max(1, Math.min(16, value)));
            } else if (field === 'conflict_policy' && typeof value === 'string') {
              onConflictPolicyChange(value);
            }
          }}
        />
      )}

      <div>
        <Button size="small" onClick={onApplyBackupPreset}>
          使用安全备份预设
        </Button>
      </div>

      <div className="cs-field">
        <label className="cs-field-label">同步方向</label>
        <RadioGroup
          type="pureCard"
          value={mode}
          onChange={(e) => {
            const selected = e.target.value as SyncModeKey;
            if (selected === 'upload_only' && mode !== selected) {
              onDeletePolicyChange(BACKUP_POLICY.delete_policy);
            }
            onModeChange(selected);
          }}
          className="cs-grid-3"
        >
          {(['download_only', 'upload_only', 'bidirectional', 'mirror_upload', 'mirror_download'] as const).map(
            (key) => (
              <Radio
                key={key}
                value={key}
                extra={SYNOLOGY_MODE_LABELS[key].desc}
                style={{ width: '100%' }}
              >
                {SYNOLOGY_MODE_LABELS[key].label}
              </Radio>
            ),
          )}
        </RadioGroup>
      </div>

      {mirrorMode && (
        <MirrorModeNotice
          upload={mode === 'mirror_upload'}
          localPath={localPath}
          remotePath={remotePath}
          checked={mirrorAck === mirrorScope}
          onChange={
            requiresMirrorAck ? (checked) => onMirrorAckChange(checked ? mirrorScope : '') : undefined
          }
        />
      )}
      {mode === 'mirror_download' && (
        <div className="cs-field">
          <label className="cs-field-label">多余文件处理方式</label>
          <Select
            value={mirrorDeletePolicy}
            onChange={(value) => onMirrorDeletePolicyChange(String(value ?? 'trash_local'))}
            optionList={MIRROR_LOCAL_DELETE_OPTIONS}
            style={{ width: '100%' }}
          />
        </div>
      )}
      {!mirrorMode && (
        <Row gutter={[12, 12]}>
          <Col xs={24} sm={12}>
            <div className="cs-field">
              <label className="cs-field-label">删除策略</label>
              <Select
                value={deletePolicy}
                onChange={(v) => onDeletePolicyChange(String(v ?? 'propagate'))}
                style={{ width: '100%' }}
                optionList={Object.entries(DELETE_POLICY_LABELS)
                  .filter(
                    ([key]) => mode !== 'upload_only' || key !== 'trash_local' || deletePolicy === key,
                  )
                  .map(([k, label]) => ({
                    value: k,
                    label,
                  }))}
              />
            </div>
          </Col>

          <Col xs={24} sm={12}>
            <div className="cs-field">
              <label className="cs-field-label">冲突处理</label>
              <Select
                value={conflictPolicy}
                onChange={(v) => onConflictPolicyChange(String(v ?? 'local_wins'))}
                style={{ width: '100%' }}
                optionList={Object.entries(CONFLICT_POLICY_LABELS).map(([k, label]) => ({
                  value: k,
                  label,
                }))}
              />
            </div>
          </Col>
        </Row>
      )}
      {mode === 'upload_only' && deletePolicy !== 'ignore_delete' && (
        <Banner
          type="warning"
          fullMode={false}
          closeIcon={null}
          description="删除 NAS 文件会同步删除云端副本。"
        />
      )}
      {isEditing && (
        <TaskPolicyExamples
          mode={mode}
          deletion={mode === 'mirror_download' ? mirrorDeletePolicy : deletePolicy}
          conflict={conflictPolicy}
        />
      )}

      <Card
        style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
        bodyStyle={{
          padding: '10px 12px',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 12,
          flexWrap: 'wrap',
        }}
      >
        <Space spacing={10}>
          <Switch size="small" checked={watchEnabled} onChange={onWatchEnabledChange} />
          <div>
            <Text strong style={{ display: 'block' }}>
              实时文件监控（fsnotify）
            </Text>
            <Text size="small" type="tertiary">
              本地文件变动时自动触发增量同步（含 3s 防抖）
            </Text>
          </div>
        </Space>

        {isEditing && (
          <Space spacing={8}>
            <Text size="small" type="tertiary">
              启用调度
            </Text>
            <Switch size="small" checked={enabled} onChange={onEnabledChange} />
          </Space>
        )}
      </Card>

      <Collapse>
        <Collapse.Panel header="高级设置：任务级轮询覆盖" itemKey="task-interval-overrides">
          <Text size="small" type="tertiary" style={{ display: 'block', marginBottom: 12 }}>
            定时与增量间隔为 0 时跟随所属连接的处理周期（当前 {remote?.polling_interval_sec ?? '—'} 秒）；
            全量校验间隔为 0 时跟随全局设置；只有特殊任务才需要单独覆盖。
          </Text>
          <Row gutter={[12, 12]}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">定时轮询间隔（秒）</label>
                <InputNumber
                  min={0}
                  max={86400}
                  step={60}
                  value={scanIntervalSec}
                  placeholder="0 = 跟随连接"
                  onChange={(v) => {
                    const next = Math.max(0, Number(v) || 0);
                    onScanIntervalSecChange(next > 0 && next < 10 ? 10 : next);
                  }}
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  支持 Delta 且未开启压缩/加密的任务不使用此项（见「增量轮询间隔」）；其他任务按此间隔周期检查：
                  双向、仅下载与镜像任务列举远端目录，本地监听关闭或不完整时执行本地全量扫描；仅上传且实时监听完整时不周期轮询。
                </Text>
              </div>
            </Col>

            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">增量轮询间隔（秒）</label>
                <InputNumber
                  min={0}
                  max={86400}
                  step={30}
                  value={deltaIntervalSec}
                  placeholder="0 = 跟随连接"
                  onChange={(v) => {
                    const next = Math.max(0, Number(v) || 0);
                    onDeltaIntervalSecChange(next > 0 && next < 10 ? 10 : next);
                  }}
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  支持 Delta 且未开启压缩/加密的任务（含镜像）按此间隔拉取远端增量变更；其他连接不适用。
                </Text>
              </div>
            </Col>

            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">全量校验间隔（秒）</label>
                <InputNumber
                  min={0}
                  max={2592000}
                  step={3600}
                  value={fullScanIntervalSec}
                  placeholder="0 = 跟随全局设置"
                  onChange={(v) => {
                    const next = Math.max(0, Number(v) || 0);
                    onFullScanIntervalSecChange(next > 0 && next < 10 ? 10 : next);
                  }}
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  所有模式（含镜像）每隔该周期强制执行一次完整的本地与远端目录树校验（忽略目录缓存与增量游标）；
                  0 表示跟随「全局设置」中的目录树全量重扫周期。
                </Text>
              </div>
            </Col>
          </Row>
        </Collapse.Panel>
      </Collapse>

      <div className="cs-field">
        <label className="cs-field-label">任务优先级</label>
        <RadioGroup
          type="button"
          buttonSize="small"
          disabled={hasCustomTaskOrder}
          value={priority}
          onChange={(e) => onPriorityChange(e.target.value as 'high' | 'medium' | 'low')}
        >
          <Radio value="high">高</Radio>
          <Radio value="medium">中</Radio>
          <Radio value="low">低</Radio>
        </RadioGroup>
        <Text size="small" type="tertiary">
          {hasCustomTaskOrder
            ? '此连接按任务列表中的拖拽顺序分配执行槽位，请在任务列表中调整同步顺序。'
            : '同一存储连接按高、中、低优先级分配执行槽位，同优先级先到先执行。'}
        </Text>
      </div>

      <Row gutter={[12, 12]}>
        <Col xs={24} sm={12}>
          <div className="cs-field">
            <label className="cs-field-label">并发传输数（1 ~ 16）</label>
            <InputNumber
              min={1}
              max={16}
              value={concurrency}
              onChange={(v) =>
                onConcurrencyChange(Math.max(1, Math.min(16, Number(v) || driverConcurrency)))
              }
              style={{ width: '100%' }}
            />
          </div>
        </Col>

        <Col xs={24} sm={12}>
          <div className="cs-field">
            <div className="cs-field-header">
              <label className="cs-field-label">任务上传 / 下载限速（KB/s）</label>
              <Text size="small" type="tertiary" className="cs-mono">
                ↑ {formatSpeedLimitHint(bwUpKbps)} · ↓ {formatSpeedLimitHint(bwDownKbps)}
              </Text>
            </div>
            <Row gutter={6}>
              <Col span={12}>
                <InputNumber
                  min={0}
                  step={256}
                  value={bwUpKbps}
                  onChange={(v) => onBwUpKbpsChange(Math.max(0, Number(v) || 0))}
                  placeholder="上传 KB/s"
                  style={{ width: '100%' }}
                />
              </Col>
              <Col span={12}>
                <InputNumber
                  min={0}
                  step={256}
                  value={bwDownKbps}
                  onChange={(v) => onBwDownKbpsChange(Math.max(0, Number(v) || 0))}
                  placeholder="下载 KB/s"
                  style={{ width: '100%' }}
                />
              </Col>
            </Row>
          </div>
        </Col>
      </Row>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">客户端压缩</label>
          <Switch
            size="small"
            checked={compressionEnabled}
            disabled={isEditing && Boolean(task?.last_sync_at)}
            onChange={onCompressionEnabledChange}
          />
        </div>
        <Text size="small" type="tertiary">
          使用上游 rclone compress 布局压缩上传内容，可与客户端加密叠加。任务首次同步后不能切换压缩布局或模式，只能调整压缩级别。
        </Text>
        {compressionEnabled && (
          <Row gutter={[12, 12]} style={{ marginTop: 10 }}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">压缩算法</label>
                <Select
                  style={{ width: '100%' }}
                  value={compressionMode}
                  disabled={isEditing && Boolean(task?.last_sync_at)}
                  optionList={[
                    { value: 'gzip', label: 'gzip（兼容性优先）' },
                    { value: 'zstd', label: 'zstd（速度与压缩率更均衡）' },
                  ]}
                  onChange={(value) => {
                    onCompressionModeChange(value === 'zstd' ? 'zstd' : 'gzip');
                    onCompressionLevelChange(0);
                  }}
                />
              </div>
            </Col>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">压缩级别</label>
                <InputNumber
                  style={{ width: '100%' }}
                  value={compressionLevel}
                  min={compressionMode === 'zstd' ? 0 : -2}
                  max={compressionMode === 'zstd' ? 4 : 9}
                  step={1}
                  onChange={(value) => {
                    const next = Number(value) || 0;
                    onCompressionLevelChange(
                      compressionMode === 'zstd'
                        ? Math.max(0, Math.min(4, next))
                        : Math.max(-2, Math.min(9, next)),
                    );
                  }}
                />
                <Text size="small" type="tertiary">
                  0 表示使用算法默认级别。gzip 可用 -2、-1、0–9；zstd 可用 0–4。
                </Text>
              </div>
            </Col>
          </Row>
        )}
      </div>

      {(remote?.crypt_enabled || compressionEnabled) && (
        <Banner
          fullMode={false}
          type="info"
          bordered
          closeIcon={null}
          description="大文件中断恢复：下载支持从已下载位置 Range 续传；加密上传在支持分片续传的驱动上可跨重启继续，否则中断后需整文件重传；压缩上传受流式压缩格式限制，中断后需整文件重传。"
        />
      )}

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">NFD 文件名规范化为 NFC</label>
          <Switch size="small" checked={normalizeNFC} onChange={onNormalizeNFCChange} />
        </div>
        <Text size="small" type="tertiary">
          将 macOS 等系统产生的 NFD 分解字符路径规范化为 NFC 逻辑路径用于比对、去重与新文件写入，同时保留现有本地/远端原始路径的读写兼容；若同目录同时存在仅 NFC/NFD 编码不同的同名文件将报错拦截。
        </Text>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">删除保护总开关</label>
          <Switch
            size="small"
            checked={!deleteGuardDisabled}
            onChange={(checked) => onDeleteGuardDisabledChange(!checked)}
          />
        </div>
        <Text size="small" type="tertiary">
          {deleteGuardDisabled
            ? '已关闭：批量删除熔断、整目录删除保护、首次镜像删除/覆盖确认、配置导入后首次删除确认及未验证空目录的远端删除确认全部停用，计划中的删除与覆盖会直接执行。'
            : '开启：统一启用批量删除熔断、整目录删除保护、首次镜像同步删除/覆盖确认、配置导入后首次删除确认及未验证空目录的远端删除确认。'}
        </Text>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">防误删熔断阈值（%）</label>
          <Text size="small" type="tertiary">
            {deleteGuardDisabled
              ? '总开关已关闭，以下阈值不生效'
              : massDeletePct === 0
                ? '0（将使用默认 50% 保护阈值）'
                : `计划删除至少 ${massDeleteMinCount} 个且超过 ${massDeletePct}% 文件时触发熔断拦截`}
          </Text>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
          <div style={{ flex: 1 }}>
            <Slider
              min={0}
              max={100}
              step={5}
              disabled={deleteGuardDisabled}
              value={massDeletePct}
              onChange={(v) => onMassDeletePctChange(Number(v) || 0)}
            />
          </div>
          <InputNumber
            size="small"
            min={0}
            max={100}
            step={5}
            disabled={deleteGuardDisabled}
            value={massDeletePct}
            onChange={(v) => onMassDeletePctChange(Math.max(0, Math.min(100, Number(v) || 0)))}
            style={{ width: 92 }}
            suffix="%"
          />
        </div>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">熔断最小删除数量</label>
          <InputNumber
            size="small"
            min={1}
            max={100000}
            step={10}
            disabled={deleteGuardDisabled}
            value={massDeleteMinCount}
            onChange={(v) => onMassDeleteMinCountChange(Math.max(1, Math.round(Number(v) || 50)))}
            style={{ width: 120 }}
            suffix="个"
          />
        </div>
        <Text size="small" type="tertiary">
          一次同步计划删除的文件数达到该数量且比例超过上方阈值时才触发熔断，默认 50。
        </Text>
      </div>

      <div className="cs-field">
        <div className="cs-field-header">
          <label className="cs-field-label">整目录删除保护（文件数）</label>
          <InputNumber
            size="small"
            min={1}
            max={100000}
            step={1}
            disabled={deleteGuardDisabled}
            value={dirDeleteMinCount}
            onChange={(v) => onDirDeleteMinCountChange(Math.max(1, Math.round(Number(v) || 10)))}
            style={{ width: 120 }}
            suffix="个"
          />
        </div>
        <Text size="small" type="tertiary">
          一次同步将删除某个子目录下的全部文件，且该目录文件数不少于此值时触发熔断，需确认后才执行，默认 10。
        </Text>
      </div>
    </>
  );
});

export default TaskSettingsSection;
