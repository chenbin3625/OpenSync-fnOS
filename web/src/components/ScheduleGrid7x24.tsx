import {
  Fragment,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
} from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Banner,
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

interface ConnectionScheduleGridProps {
  remote: RemoteItem;
  onSaved: () => void;
  onDirtyChange?: (dirty: boolean) => void;
  bandwidthGrid?: undefined;
}

type ScheduleGrid7x24Props = ConnectionScheduleGridProps | {
  remote?: undefined;
  onSaved?: undefined;
  onDirtyChange?: undefined;
  bandwidthGrid: { grid: boolean[][]; onChange: (grid: boolean[][]) => void };
};

type BrushMode = 'run' | 'pause';
type SchedulePreset = 'all' | 'night' | 'workday' | 'none';

function gridsEqual(a: boolean[][], b: boolean[][]): boolean {
  for (let d = 0; d < 7; d += 1) {
    for (let h = 0; h < 24; h += 1) {
      if (Boolean(a[d]?.[h]) !== Boolean(b[d]?.[h])) return false;
    }
  }
  return true;
}

export default function ScheduleGrid7x24({
  remote,
  onSaved,
  onDirtyChange,
  bandwidthGrid,
}: ScheduleGrid7x24Props) {
  const queryClient = useQueryClient();
  const { isMobile, isWide } = useViewport();
  const savedEnabled = Boolean(remote?.schedule_enabled);
  const savedGrid = useMemo(
    () => normalizeScheduleGrid(remote?.schedule_grid),
    [remote?.schedule_grid],
  );

  const [draftEnabledOverride, setDraftEnabledOverride] = useState<boolean | null>(null);
  const [draftGridOverride, setDraftGridOverride] = useState<boolean[][] | null>(null);
  const draftEnabled = bandwidthGrid ? true : (draftEnabledOverride ?? savedEnabled);
  const draftGrid = bandwidthGrid?.grid ?? (draftGridOverride ?? savedGrid);
  const selectedLabel = bandwidthGrid ? '分时限速' : '运行';
  const unselectedLabel = bandwidthGrid ? '基础限速' : '暂停';
  const setDraftEnabled = (checked: boolean) => {
    setDraftEnabledOverride(checked === savedEnabled ? null : checked);
  };
  const setDraftGrid = (value: boolean[][] | ((previous: boolean[][]) => boolean[][])) => {
    if (bandwidthGrid) {
      bandwidthGrid.onChange(typeof value === 'function' ? value(bandwidthGrid.grid) : value);
    } else {
      setDraftGridOverride((prev) => {
        const base = prev ?? savedGrid;
        const next = typeof value === 'function' ? value(base) : value;
        return gridsEqual(next, savedGrid) ? null : next;
      });
    }
  };
  const [brush, setBrush] = useState<BrushMode>('run');
  const [painting, setPainting] = useState<boolean>(false);
  const [saving, setSaving] = useState<boolean>(false);
  const [focusCell, setFocusCell] = useState<{ day: number; hour: number }>({ day: 0, hour: 0 });
  const cellRefs = useRef<Map<string, HTMLDivElement>>(new Map());
  const onDirtyChangeRef = useRef(onDirtyChange);
  onDirtyChangeRef.current = onDirtyChange;

  useEffect(() => {
    setDraftEnabledOverride(null);
    setDraftGridOverride(null);
  }, [remote?.id]);

  useEffect(() => {
    if (draftEnabledOverride !== null && draftEnabledOverride === savedEnabled) {
      setDraftEnabledOverride(null);
    }
  }, [draftEnabledOverride, savedEnabled]);

  useEffect(() => {
    if (draftGridOverride !== null && gridsEqual(draftGridOverride, savedGrid)) {
      setDraftGridOverride(null);
    }
  }, [draftGridOverride, savedGrid]);

  useEffect(() => {
    const handleMouseUp = () => setPainting(false);
    window.addEventListener('mouseup', handleMouseUp);
    return () => window.removeEventListener('mouseup', handleMouseUp);
  }, []);

  const isDirty = useMemo(() => {
    if (bandwidthGrid) return false;
    if (draftEnabled !== savedEnabled) return true;
    return !gridsEqual(draftGrid, savedGrid);
  }, [bandwidthGrid, draftEnabled, draftGrid, savedEnabled, savedGrid]);

  const activeHours = useMemo(() => countScheduledHours(draftGrid), [draftGrid]);

  useEffect(() => {
    onDirtyChangeRef.current?.(isDirty);
  }, [isDirty]);

  useEffect(
    () => () => {
      onDirtyChangeRef.current?.(false);
    },
    [],
  );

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

  const focusCellAt = (dayIdx: number, hour: number) => {
    const nextDay = Math.min(6, Math.max(0, dayIdx));
    const nextHour = Math.min(23, Math.max(0, hour));
    setFocusCell({ day: nextDay, hour: nextHour });
    cellRefs.current.get(`${nextDay}-${nextHour}`)?.focus();
  };

  const handleCellKeyDown = (
    event: ReactKeyboardEvent<HTMLDivElement>,
    dayIdx: number,
    hour: number,
  ) => {
    switch (event.key) {
      case 'ArrowLeft':
        event.preventDefault();
        focusCellAt(dayIdx, hour - 1);
        break;
      case 'ArrowRight':
        event.preventDefault();
        focusCellAt(dayIdx, hour + 1);
        break;
      case 'ArrowUp':
        event.preventDefault();
        focusCellAt(dayIdx - 1, hour);
        break;
      case 'ArrowDown':
        event.preventDefault();
        focusCellAt(dayIdx + 1, hour);
        break;
      case 'Home':
        event.preventDefault();
        focusCellAt(dayIdx, 0);
        break;
      case 'End':
        event.preventDefault();
        focusCellAt(dayIdx, 23);
        break;
      case 'Enter':
      case ' ':
        event.preventDefault();
        toggleCell(dayIdx, hour);
        break;
      default:
        break;
    }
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
    setDraftEnabledOverride(null);
    setDraftGridOverride(null);
  };

  const handleSave = async () => {
    if (!remote) return;
    const submittedEnabled = draftEnabledOverride;
    const submittedGrid = draftGridOverride;
    const nextEnabled = draftEnabled;
    const nextGrid = draftGrid.map((row) => [...row]);
    setSaving(true);
    try {
      const saved = await api.updateRemote(remote.id, {
        schedule_enabled: nextEnabled,
        schedule_grid: nextGrid,
      });
      await queryClient.cancelQueries({ queryKey: ['remotes'], exact: true });
      queryClient.setQueryData<RemoteItem[]>(['remotes'], (items) =>
        items?.map((item) => (item.id === saved.id ? saved : item)),
      );
      setDraftEnabledOverride((current) => (current === submittedEnabled ? null : current));
      setDraftGridOverride((current) => (current === submittedGrid ? null : current));
      notify.success(`已保存「${remote.name}」的同步计划`);
      onSaved?.();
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
          padding: isMobile ? '10px 12px' : isWide ? '12px 22px' : '10px 16px',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 12,
          flexWrap: 'wrap',
        }}
        footer={!bandwidthGrid &&
          <>
            <Space spacing={8}>
              {isDirty ? (
                <Tag size="small" color="amber" type="light">
                  有未保存的更改
                </Tag>
              ) : (
                <Text size="small" type="tertiary">
                  {draftEnabled ? '当前计划设置已生效' : '计划未启用 · 当前全天候运行'}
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
        <div
          style={{
            padding: isMobile ? '12px 12px' : isWide ? '20px 22px' : '16px 18px',
            display: 'flex',
            flexDirection: 'column',
            gap: isWide ? 16 : 12,
          }}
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
            {!bandwidthGrid && <Space spacing={10} wrap>
              <Switch
                size="small"
                checked={draftEnabled}
                onChange={(checked) => setDraftEnabled(checked)}
              />
              <Text strong>启用计划同步</Text>
              <Text size="small" type="tertiary">
                {draftEnabled ? '按下方 7×24 时段自动运行或暂停' : '未启用时全天候运行'}
              </Text>
            </Space>}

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
                      {selectedLabel}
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
                      {unselectedLabel}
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
                    {bandwidthGrid ? '全周分时限速' : '全天运行'}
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
                    {bandwidthGrid ? '全周基础限速' : '全部暂停'}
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
                    <span>{selectedLabel}</span>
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
                    <span>{unselectedLabel}</span>
                    </Space>
                  </Radio>
                </RadioGroup>

                <ButtonGroup size="small" theme="light" type="tertiary" disabled={!draftEnabled}>
                  <Button onClick={() => applyPreset('all')}>{bandwidthGrid ? '全周分时限速' : '全天运行'}</Button>
                  <Button onClick={() => applyPreset('night')}>仅夜间 00–07</Button>
                  <Button onClick={() => applyPreset('workday')}>工作时段 09–18</Button>
                  <Button onClick={() => applyPreset('none')}>{bandwidthGrid ? '全周基础限速' : '全部暂停'}</Button>
                </ButtonGroup>
              </Space>
            )}
          </div>

          {!draftEnabled && (
            <Banner
              fullMode={false}
              type="info"
              bordered
              closeIcon={null}
              description="同步计划未启用，当前全天候运行；开启后才能设置暂停时段。"
            />
          )}

          <div className={`cs-grid-shell ${!draftEnabled ? 'disabled' : ''}`}>
            <div
              className="cs-grid-7x24"
              role="grid"
              aria-label={
                bandwidthGrid ? '7×24 小时分时限速' : draftEnabled
                  ? '7×24 小时同步计划'
                  : '7×24 小时同步计划，计划未启用，当前全天候运行'
              }
              aria-disabled={!draftEnabled}
            >
              <div className="cs-grid-corner" aria-hidden="true" />
              {Array.from({ length: 24 }, (_, hour) => (
                <div
                  key={`hdr-${hour}`}
                  className="cs-grid-hdr cs-mono"
                  role="columnheader"
                  tabIndex={0}
                  aria-label={`切换 ${String(hour).padStart(2, '0')}:00 整列时段`}
                  aria-disabled={!draftEnabled}
                  title={`点击整列切换 ${String(hour).padStart(2, '0')}:00`}
                  onClick={() => toggleHour(hour)}
                  onKeyDown={(event) => {
                    if (event.key === 'Enter' || event.key === ' ') {
                      event.preventDefault();
                      toggleHour(hour);
                    }
                  }}
                >
                  {String(hour).padStart(2, '0')}
                </div>
              ))}

              {SCHEDULE_DAYS.map((dayLabel, dayIdx) => (
                <Fragment key={dayLabel}>
                  <div
                    className="cs-grid-day"
                    role="rowheader"
                    tabIndex={0}
                    aria-label={`切换 ${dayLabel} 整行时段`}
                    aria-disabled={!draftEnabled}
                    title={`点击整行切换 ${dayLabel}`}
                    onClick={() => toggleDay(dayIdx)}
                    onKeyDown={(event) => {
                      if (event.key === 'Enter' || event.key === ' ') {
                        event.preventDefault();
                        toggleDay(dayIdx);
                      }
                    }}
                  >
                    {dayLabel}
                  </div>
                  {Array.from({ length: 24 }, (_, hour) => {
                    const isActive = Boolean(draftGrid[dayIdx]?.[hour]);
                    const hourLabel = `${String(hour).padStart(2, '0')}:00 - ${String(
                      hour + 1,
                    ).padStart(2, '0')}:00`;
                    return (
                      <div
                        key={`${dayIdx}-${hour}`}
                        className={`cs-grid-cell ${isActive ? 'run' : ''}`}
                        role="gridcell"
                        tabIndex={
                          focusCell.day === dayIdx && focusCell.hour === hour ? 0 : -1
                        }
                        aria-selected={isActive}
                        aria-disabled={!draftEnabled}
                        aria-label={`${dayLabel} ${hourLabel}，${isActive ? selectedLabel : unselectedLabel}`}
                        title={`${dayLabel} ${hourLabel}（${isActive ? selectedLabel : unselectedLabel}）`}
                        ref={(el) => {
                          if (el) {
                            cellRefs.current.set(`${dayIdx}-${hour}`, el);
                          } else {
                            cellRefs.current.delete(`${dayIdx}-${hour}`);
                          }
                        }}
                        onFocus={() => setFocusCell({ day: dayIdx, hour })}
                        onKeyDown={(event) => handleCellKeyDown(event, dayIdx, hour)}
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
              {bandwidthGrid ? '选中的时段应用分时速率。可点击星期或小时表头切换整行或整列。' : isMobile
                ? '点击单元格可切换运行/暂停，点击星期或小时表头可整行/整列切换，左右滑动查看 24 小时。'
                : '按住左键拖拽涂抹单元格，点击星期或小时表头可整行/整列切换；进入暂停时段后此连接下同步任务将自动暂停。'}
            </Text>
            <Tag size="small" color="grey" type="light">
              {draftEnabled ? `本周${selectedLabel} ${activeHours} / 168 小时` : '计划未启用'}
            </Tag>
          </div>
        </div>
      </Card>
    </Spin>
  );
}
