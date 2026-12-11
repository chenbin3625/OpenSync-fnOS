import { useMemo, useState } from 'react';
import { Card, Col, Input, Radio, RadioGroup, Row, Typography } from '@douyinfe/semi-ui';
import { IconSearch } from '@douyinfe/semi-icons';
import ProviderIcon from '../ProviderIcon';
import { DriverCapabilityTip } from '../ProviderCapabilities';
import { EmptyState } from '../SemiFeedback';
import { DRIVER_ORDER, PROVIDER_CATEGORIES } from '../../lib/cloudsync';
import { DRIVER_META, type DriverKey } from '../../lib/format';

const { Text } = Typography;

export interface ProviderPickerWallProps {
  onSelectDriver: (driver: DriverKey) => void;
  selectedDriver?: DriverKey | null;
  title?: string;
  subtitle?: string;
  compact?: boolean;
}

export default function ProviderPickerWall({
  onSelectDriver,
  selectedDriver,
  title,
  subtitle,
  compact = false,
}: ProviderPickerWallProps) {
  const [cat, setCat] = useState<'all' | 'cloud' | 'protocol'>('all');
  const [search, setSearch] = useState('');

  const filteredDrivers = useMemo(() => {
    const q = search.trim().toLowerCase();
    return DRIVER_ORDER.filter((drv) => {
      if (cat !== 'all' && PROVIDER_CATEGORIES[drv] !== cat) return false;
      if (!q) return true;
      const meta = DRIVER_META[drv];
      return (
        drv.toLowerCase().includes(q) ||
        meta.label.toLowerCase().includes(q) ||
        meta.shortLabel.toLowerCase().includes(q) ||
        meta.subtitle.toLowerCase().includes(q)
      );
    });
  }, [cat, search]);

  const cloudDrivers = useMemo(
    () => filteredDrivers.filter((d) => PROVIDER_CATEGORIES[d] === 'cloud'),
    [filteredDrivers],
  );
  const protocolDrivers = useMemo(
    () => filteredDrivers.filter((d) => PROVIDER_CATEGORIES[d] === 'protocol'),
    [filteredDrivers],
  );

  const renderGrid = (drivers: DriverKey[]) => (
    <Row gutter={[compact ? 8 : 10, compact ? 8 : 10]}>
      {drivers.map((drv) => {
        const meta = DRIVER_META[drv];
        const isSelected = selectedDriver === drv;
        return (
          <Col key={drv} xs={24} sm={12} md={8} xl={compact ? 8 : 6}>
            <div
              role="button"
              tabIndex={0}
              style={{ cursor: 'pointer' }}
              onClick={() => onSelectDriver(drv)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' || e.key === ' ') {
                  e.preventDefault();
                  onSelectDriver(drv);
                }
              }}
            >
              <Card
                shadows="hover"
                bodyStyle={{ padding: compact ? '10px 12px' : '12px 14px' }}
                style={{
                  borderColor: isSelected ? 'var(--semi-color-primary)' : undefined,
                  backgroundColor: isSelected
                    ? 'var(--semi-color-primary-light-default)'
                    : 'var(--semi-color-bg-1)',
                }}
              >
                <Card.Meta
                  avatar={<ProviderIcon driver={drv} size="md" framed />}
                  title={
                    <span style={{ display: 'flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                      <Text
                        strong
                        ellipsis={{ showTooltip: true }}
                        style={{
                          display: 'block',
                          flex: 1,
                          minWidth: 0,
                          color: isSelected ? 'var(--semi-color-primary)' : 'var(--semi-color-text-0)',
                        }}
                      >
                        {meta.label}
                      </Text>
                      <DriverCapabilityTip driver={drv} />
                    </span>
                  }
                  description={
                    <Text size="small" type="tertiary" ellipsis={{ showTooltip: true }}>
                      {meta.subtitle}
                    </Text>
                  }
                />
              </Card>
            </div>
          </Col>
        );
      })}
    </Row>
  );

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: compact ? 12 : 16 }}>
      {(title || subtitle) && (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
          {title && (
            <Text strong className={compact ? 'cs-section-title' : 'cs-page-title'}>
              {title}
            </Text>
          )}
          {subtitle && (
            <Text size="small" type="secondary">
              {subtitle}
            </Text>
          )}
        </div>
      )}

      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 10,
          flexWrap: 'wrap',
        }}
      >
        <RadioGroup
          type="button"
          buttonSize="small"
          value={cat}
          onChange={(e) => setCat(e.target.value as 'all' | 'cloud' | 'protocol')}
        >
          <Radio value="all">全部 ({DRIVER_ORDER.length})</Radio>
          <Radio value="cloud">公有云盘</Radio>
          <Radio value="protocol">通用协议</Radio>
        </RadioGroup>
        <Input
          size="small"
          className="cs-search-input"
          prefix={<IconSearch />}
          placeholder="搜索云提供商或协议..."
          value={search}
          onChange={setSearch}
          showClear
        />
      </div>

      {filteredDrivers.length === 0 ? (
        <EmptyState
          variant="noResult"
          compact
          title="未找到匹配的云提供商"
          description="请尝试其他关键词或切换全部分类"
        />
      ) : cat === 'all' ? (
        <div style={{ display: 'flex', flexDirection: 'column', gap: compact ? 12 : 16 }}>
          {cloudDrivers.length > 0 && (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              <Text size="small" type="tertiary" strong>
                公有云盘
              </Text>
              {renderGrid(cloudDrivers)}
            </div>
          )}
          {protocolDrivers.length > 0 && (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              <Text size="small" type="tertiary" strong>
                通用协议与对象存储
              </Text>
              {renderGrid(protocolDrivers)}
            </div>
          )}
        </div>
      ) : (
        renderGrid(filteredDrivers)
      )}
    </div>
  );
}
