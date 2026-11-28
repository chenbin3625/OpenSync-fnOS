import { Fragment, useEffect, useMemo, useState } from 'react';
import {
  Button,
  ButtonGroup,
  Card,
  Radio,
  RadioGroup,
  Space,
  Spin,
  Switch,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { api, type RemoteItem } from '../lib/api';
import {
  SCHEDULE_DAYS,
  countScheduledHours,
  makeScheduleGrid,
  normalizeScheduleGrid,
} from '../lib/cloudsync';
import { notify } from '../lib/notify';
import { useViewport } from '../lib/useViewport';

const { Text } = Typography;

export interface ScheduleGrid7x24Props {
  remote: RemoteItem;
  onSaved: () => void;
}

type BrushMode = 'run' | 'pause';
type SchedulePreset = 'all' | 'night' | 'workday' | 'none';

export default function ScheduleGrid7x24({ remote, onSaved }: ScheduleGrid7x24Props) {
  const { isMobile } = useViewport();
  const savedEnabled = Boolean(remote.schedule_enabled);
  const savedGrid = useMemo(
    () => normalizeScheduleGrid(remote.schedule_grid),
    [remote.schedule_grid],
  );

  const [draftEnabled, setDraftEnabled] = useState<boolean>(savedEnabled);
  const [draftGrid, setDraftGrid] = useState<boolean[][]>(() => savedGrid.map((row) => [...row]));
  const [brush, setBrush] = useState<BrushMode>('run');
  const [painting, setPainting] = useState<boolean>(false);
  const [saving, setSaving] = useState<boolean>(false);

  useEffect(() => {
    setDraftEnabled(savedEnabled);
    setDraftGrid(savedGrid.map((row) => [...row]));
  }, [remote.id, savedEnabled, savedGrid]);

  useEffect(() => {
    const handleMouseUp = () => setPainting(false);
    window.addEventListener('mouseup', handleMouseUp);
    return () => window.removeEventListener('mouseup', handleMouseUp);
  }, []);

  const isDirty = useMemo(() => {
    if (draftEnabled !== savedEnabled) return true;
    for (let d = 0; d < 7; d += 1) {
      for (let h = 0; h < 24; h += 1) {
        if (draftGrid[d]?.[h] !== savedGrid[d]?.[h]) return true;
      }
    }
    return false;
  }, [draftEnabled, draftGrid, savedEnabled, savedGrid]);

  const activeHours = useMemo(() => countScheduledHours(draftGrid), [draftGrid]);

  const paintCell = (dayIdx: number, hour: number) => {
    if (!draftEnabled) return;
    const nextVal = brush === 'run';
    setDraftGrid((prev) => {
      if (prev[dayIdx][hour] === nextVal) return prev;
      const next = prev.map((row) => [...row]);
      next[dayIdx][hour] = nextVal;
      return next;
    });
  };

  const toggleCell = (dayIdx: number, hour: number) => {
    if (!draftEnabled) return;
    setDraftGrid((prev) => {
      const next = prev.map((row) => [...row]);
      next[dayIdx][hour] = !prev[dayIdx][hour];
      return next;
    });
  };

  const toggleDay = (dayIdx: number) => {
    if (!draftEnabled) return;
    setDraftGrid((prev) => {
      const allActive = prev[dayIdx].every(Boolean);
      const next = prev.map((row) => [...row]);
      next[dayIdx] = next[dayIdx].map(() => !allActive);
      return next;
    });
  };

  const toggleHour = (hour: number) => {
    if (!draftEnabled) return;
    setDraftGrid((prev) => {
      const allActive = prev.every((row) => row[hour]);
      return prev.map((row) => {
        const copy = [...row];
        copy[hour] = !allActive;
        return copy;
      });
    });
  };

  const applyPreset = (preset: SchedulePreset) => {
    if (!draftEnabled) return;
    if (preset === 'all') {
      setDraftGrid(makeScheduleGrid(() => true));
    } else if (preset === 'night') {
      setDraftGrid(makeScheduleGrid((_d, h) => h >= 0 && h < 7));
    } else if (preset === 'workday') {
      setDraftGrid(makeScheduleGrid((_d, h) => h >= 9 && h < 18));
    } else {
      setDraftGrid(makeScheduleGrid(() => false));
    }
  };

  const handleReset = () => {
    setDraftEnabled(savedEnabled);
    setDraftGrid(savedGrid.map((row) => [...row]));
  };

  const handleSave = async () => {
    setSaving(true);
    try {
      await api.updateRemote(remote.id, {
        schedule_enabled: draftEnabled,
        schedule_grid: draftGrid,
      });
      notify.success(`已保存「${remote.name}」的同步计划`);
      onSaved();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '保存同步计划失败');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Spin spinning={saving} tip="正在保存同步计划…">
      <Card
        bodyStyle={{ padding: 0 }}
        footerLine
        footerStyle={{
          padding: '10px 16px',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 12,
          flexWrap: 'wrap',
        }}
        footer={
          <>
            <Space spacing={8}>
              {isDirty ? (
                <Tag size="small" color="amber" type="light">
                  有未保存的更改
                </Tag>
              ) : (
                <Text size="small" type="tertiary">
                  当前计划设置已生效
                </Text>
              )}
            </Space>
            <Space spacing={8}>
              <Button
                size="small"
                theme="light"
                type="tertiary"
                disabled={!isDirty || saving}
                onClick={handleReset}
              >
                重置
              </Button>
              <Button
                size="small"
                theme="solid"
                type="primary"
                disabled={!isDirty}
                loading={saving}
                onClick={() => void handleSave()}
              >
                应用
              </Button>
            </Space>
          </>
        }
      >
        <div style={{ padding: isMobile ? '12px 12px' : '16px 18px', display: 'flex', flexDirection: 'column', gap: 12 }}>
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              flexWrap: 'wrap',
              gap: 10,
            }}
          >
            <Space spacing={10} wrap>
              <Switch
                size="small"
                checked={draftEnabled}
                onChange={(checked) => setDraftEnabled(checked)}
              />
              <Text strong>启用计划同步</Text>
              <Text size="small" type="tertiary">
                {draftEnabled ? '按下方 7×24 时段自动运行或暂停' : '未启用时全天候运行'}
              </Text>
            </Space>

            {isMobile ? (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 8, width: '100%' }}>
                <Space spacing={12} align="center">
                  <Space spacing={6} align="center">
                    <span
                      style={{
                        display: 'inline-block',
                        width: 12,
                        height: 12,
                        borderRadius: 2,
                        backgroundColor: 'var(--semi-color-primary)',
                        opacity: 0.82,
                      }}
                    />
                    <Text size="small" type="secondary">
                      运行
                    </Text>
                  </Space>
                  <Space spacing={6} align="center">
                    <span
                      style={{
                        display: 'inline-block',
                        width: 12,
                        height: 12,
                        borderRadius: 2,
                        backgroundColor: 'var(--semi-color-fill-1)',
                        border: '1px solid var(--semi-color-border)',
                      }}
                    />
                    <Text size="small" type="secondary">
                      暂停
                    </Text>
                  </Space>
                </Space>

                <div className="cs-schedule-presets">
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    disabled={!draftEnabled}
                    onClick={() => applyPreset('all')}
                  >
                    全天运行
                  </Button>
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    disabled={!draftEnabled}
                    onClick={() => applyPreset('night')}
                  >
                    仅夜间 00–07
                  </Button>
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    disabled={!draftEnabled}
                    onClick={() => applyPreset('workday')}
                  >
                    工作时段 09–18
                  </Button>
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    disabled={!draftEnabled}
                    onClick={() => applyPreset('none')}
                  >
                    全部暂停
                  </Button>
                </div>
              </div>
            ) : (
              <Space wrap spacing={8}>
                <RadioGroup
                  type="button"
                  buttonSize="small"
                  value={brush}
                  onChange={(e) => setBrush(e.target.value as BrushMode)}
                  disabled={!draftEnabled}
                >
                  <Radio value="run">
                    <Space spacing={6} align="center">
                      <span
                        style={{
                          display: 'inline-block',
                          width: 10,
                          height: 10,
                          borderRadius: 2,
                          backgroundColor: 'var(--semi-color-primary)',
                          opacity: 0.82,
                        }}
                      />
                      <span>运行</span>
                    </Space>
                  </Radio>
                  <Radio value="pause">
                    <Space spacing={6} align="center">
                      <span
                        style={{
                          display: 'inline-block',
                          width: 10,
                          height: 10,
                          borderRadius: 2,
                          backgroundColor: 'var(--semi-color-fill-1)',
                          border: '1px solid var(--semi-color-border)',
                        }}
                      />
                      <span>暂停</span>
                    </Space>
                  </Radio>
                </RadioGroup>

                <ButtonGroup size="small" theme="light" type="tertiary" disabled={!draftEnabled}>
                  <Button onClick={() => applyPreset('all')}>全天运行</Button>
                  <Button onClick={() => applyPreset('night')}>仅夜间 00–07</Button>
                  <Button onClick={() => applyPreset('workday')}>工作时段 09–18</Button>
                  <Button onClick={() => applyPreset('none')}>全部暂停</Button>
                </ButtonGroup>
              </Space>
            )}
          </div>

          <div className={`cs-grid-shell ${!draftEnabled ? 'disabled' : ''}`}>
            <div className="cs-grid-7x24">
              <div className="cs-grid-corner" />
              {Array.from({ length: 24 }, (_, hour) => (
                <div
                  key={`hdr-${hour}`}
                  className="cs-grid-hdr cs-mono"
                  title={`点击整列切换 ${String(hour).padStart(2, '0')}:00`}
                  onClick={() => toggleHour(hour)}
                >
                  {String(hour).padStart(2, '0')}
                </div>
              ))}

              {SCHEDULE_DAYS.map((dayLabel, dayIdx) => (
                <Fragment key={dayLabel}>
                  <div
                    className="cs-grid-day"
                    title={`点击整行切换 ${dayLabel}`}
                    onClick={() => toggleDay(dayIdx)}
                  >
                    {dayLabel}
                  </div>
                  {Array.from({ length: 24 }, (_, hour) => {
                    const isActive = Boolean(draftGrid[dayIdx]?.[hour]);
                    return (
                      <div
                        key={`${dayIdx}-${hour}`}
                        className={`cs-grid-cell ${isActive ? 'run' : ''}`}
                        title={`${dayLabel} ${String(hour).padStart(2, '0')}:00 - ${String(
                          hour + 1,
                        ).padStart(2, '0')}:00（${isActive ? '运行' : '暂停'}）`}
                        onClick={
                          isMobile
                            ? () => toggleCell(dayIdx, hour)
                            : undefined
                        }
                        onMouseDown={
                          !isMobile
                            ? (e) => {
                                e.preventDefault();
                                setPainting(true);
                                paintCell(dayIdx, hour);
                              }
                            : undefined
                        }
                        onMouseEnter={
                          !isMobile
                            ? () => {
                                if (painting) paintCell(dayIdx, hour);
                              }
                            : undefined
                        }
                      />
                    );
                  })}
                </Fragment>
              ))}
            </div>
          </div>

          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              flexWrap: 'wrap',
              gap: 8,
            }}
          >
            <Text size="small" type="tertiary">
              {isMobile
                ? '点击单元格可切换运行/暂停，点击星期或小时表头可整行/整列切换，左右滑动查看 24 小时。'
                : '按住左键拖拽涂抹单元格，点击星期或小时表头可整行/整列切换；进入暂停时段后此连接下同步任务将自动暂停。'}
            </Text>
            <Tag size="small" color="grey" type="light">
              本周计划运行 {activeHours} / 168 小时
            </Tag>
          </div>
        </div>
      </Card>
    </Spin>
  );
}
