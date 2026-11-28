import { useCallback, useId, useMemo, useState, type MouseEvent, type TouchEvent } from 'react';
import type { SpeedSample } from '../lib/ws';
import { formatSpeed } from '../lib/format';
import './SpeedChart.css';

export interface SpeedChartProps {
  samples: SpeedSample[];
  height?: number;
}

const VIEW_WIDTH = 640;
const PAD_TOP = 8;
const PAD_BOTTOM = 6;
const DEFAULT_IDLE_CEILING_BPS = 1024 * 1024; // 1 MB/s visual baseline when completely idle

interface Point {
  x: number;
  y: number;
}

function niceSpeedCeiling(peakBps: number): number {
  if (!Number.isFinite(peakBps) || peakBps <= 0) {
    return DEFAULT_IDLE_CEILING_BPS;
  }
  const target = peakBps * 1.18;
  // Round up cleanly in binary byte units (B, KB, MB, GB)
  const units = [1, 1024, 1024 ** 2, 1024 ** 3];
  let unit = units[0];
  for (const u of units) {
    if (target >= u) {
      unit = u;
    }
  }
  const scaled = target / unit;
  const steps = [1, 2, 4, 5, 8, 10, 20, 25, 40, 50, 80, 100, 128, 200, 256, 512, 1024];
  for (const step of steps) {
    if (scaled <= step) {
      return step * unit;
    }
  }
  return Math.ceil(scaled) * unit;
}

function buildSmoothPaths(points: Point[], baselineY: number): { line: string; area: string } {
  if (points.length === 0) {
    return { line: '', area: '' };
  }
  if (points.length === 1) {
    const p = points[0];
    const line = `M 0 ${p.y.toFixed(2)} L ${VIEW_WIDTH} ${p.y.toFixed(2)}`;
    const area = `${line} L ${VIEW_WIDTH} ${baselineY.toFixed(2)} L 0 ${baselineY.toFixed(2)} Z`;
    return { line, area };
  }

  // Quadratic midpoint smoothing: smooth visual curve with zero vertical overshoot below baseline.
  const cmds: string[] = [`M ${points[0].x.toFixed(2)} ${points[0].y.toFixed(2)}`];
  for (let i = 1; i < points.length - 1; i += 1) {
    const curr = points[i];
    const next = points[i + 1];
    const midX = (curr.x + next.x) / 2;
    const midY = (curr.y + next.y) / 2;
    cmds.push(`Q ${curr.x.toFixed(2)} ${curr.y.toFixed(2)} ${midX.toFixed(2)} ${midY.toFixed(2)}`);
  }
  const last = points[points.length - 1];
  cmds.push(`L ${last.x.toFixed(2)} ${last.y.toFixed(2)}`);

  const line = cmds.join(' ');
  const first = points[0];
  const area = `${line} L ${last.x.toFixed(2)} ${baselineY.toFixed(2)} L ${first.x.toFixed(2)} ${baselineY.toFixed(2)} Z`;
  return { line, area };
}

function formatShortTime(ts: number): string {
  if (!ts) {
    return '--:--:--';
  }
  const d = new Date(ts < 1e12 ? ts * 1000 : ts);
  if (Number.isNaN(d.getTime())) {
    return '--:--:--';
  }
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export default function SpeedChart({ samples, height = 104 }: SpeedChartProps) {
  const uid = useId().replace(/:/g, '');
  const uploadGradId = `fn-up-grad-${uid}`;
  const downloadGradId = `fn-down-grad-${uid}`;
  const [hoverIndex, setHoverIndex] = useState<number | null>(null);

  const viewHeight = Math.max(76, height);
  const baselineY = viewHeight - PAD_BOTTOM;
  const plotHeight = baselineY - PAD_TOP;

  const {
    latest,
    peakBps,
    yCeiling,
    uploadPath,
    downloadPath,
    startTs,
    endTs,
    safeSamples,
    upPoints,
    downPoints,
  } = useMemo(() => {
    const safeSamples: SpeedSample[] =
      samples.length >= 2
        ? samples
        : [
            { ts: Date.now() - 2000, upBps: 0, downBps: 0 },
            ...(samples.length === 1 ? samples : [{ ts: Date.now(), upBps: 0, downBps: 0 }]),
          ];

    let maxVal = 0;
    for (const s of safeSamples) {
      if (s.upBps > maxVal) maxVal = s.upBps;
      if (s.downBps > maxVal) maxVal = s.downBps;
    }

    const ceiling = niceSpeedCeiling(maxVal);
    const stepX = VIEW_WIDTH / Math.max(1, safeSamples.length - 1);

    const upPoints: Point[] = [];
    const downPoints: Point[] = [];

    for (let i = 0; i < safeSamples.length; i += 1) {
      const s = safeSamples[i];
      const x = i * stepX;
      const upRatio = Math.min(1, Math.max(0, s.upBps / ceiling));
      const downRatio = Math.min(1, Math.max(0, s.downBps / ceiling));
      upPoints.push({ x, y: baselineY - upRatio * plotHeight });
      downPoints.push({ x, y: baselineY - downRatio * plotHeight });
    }

    return {
      latest: safeSamples[safeSamples.length - 1],
      peakBps: maxVal,
      yCeiling: ceiling,
      uploadPath: buildSmoothPaths(upPoints, baselineY),
      downloadPath: buildSmoothPaths(downPoints, baselineY),
      startTs: safeSamples[0]?.ts ?? 0,
      endTs: safeSamples[safeSamples.length - 1]?.ts ?? 0,
      safeSamples,
      upPoints,
      downPoints,
    };
  }, [samples, baselineY, plotHeight]);

  const updateHoverByClientX = useCallback(
    (clientX: number, el: HTMLDivElement) => {
      if (safeSamples.length === 0) {
        return;
      }
      const rect = el.getBoundingClientRect();
      if (rect.width <= 0) {
        return;
      }
      const ratio = Math.min(1, Math.max(0, (clientX - rect.left) / rect.width));
      const idx = Math.min(
        safeSamples.length - 1,
        Math.max(0, Math.round(ratio * (safeSamples.length - 1))),
      );
      setHoverIndex((prev) => (prev === idx ? prev : idx));
    },
    [safeSamples.length],
  );

  const handleMouseMove = useCallback(
    (e: MouseEvent<HTMLDivElement>) => {
      updateHoverByClientX(e.clientX, e.currentTarget);
    },
    [updateHoverByClientX],
  );

  const handleMouseLeave = useCallback(() => {
    setHoverIndex(null);
  }, []);

  const handleTouch = useCallback(
    (e: TouchEvent<HTMLDivElement>) => {
      const touch = e.touches[0];
      if (!touch) {
        return;
      }
      updateHoverByClientX(touch.clientX, e.currentTarget);
    },
    [updateHoverByClientX],
  );

  const hovered = useMemo(() => {
    if (hoverIndex === null || safeSamples.length === 0) {
      return null;
    }
    const idx = Math.min(safeSamples.length - 1, Math.max(0, hoverIndex));
    const sample = safeSamples[idx];
    const upPt = upPoints[idx];
    const downPt = downPoints[idx];
    if (!sample || !upPt || !downPt) {
      return null;
    }
    return {
      sample,
      xPct: (upPt.x / VIEW_WIDTH) * 100,
      upYPct: (upPt.y / viewHeight) * 100,
      downYPct: (downPt.y / viewHeight) * 100,
    };
  }, [hoverIndex, safeSamples, upPoints, downPoints, viewHeight]);

  const midY = PAD_TOP + plotHeight / 2;

  return (
    <div className="fn-speed-chart">
      <div className="fn-speed-chart-header">
        <div className="fn-speed-chart-legend">
          <span className="fn-speed-chart-badge">
            <span className="fn-speed-chart-dot upload" aria-hidden="true" />
            <span>上传</span>
            <strong className="fn-mono">{formatSpeed(latest.upBps)}</strong>
          </span>
          <span className="fn-speed-chart-badge">
            <span className="fn-speed-chart-dot download" aria-hidden="true" />
            <span>下载</span>
            <strong className="fn-mono">{formatSpeed(latest.downBps)}</strong>
          </span>
        </div>

        <div className="fn-speed-chart-meta fn-mono">
          <span>峰值 {formatSpeed(peakBps)}</span>
        </div>
      </div>

      <div className="fn-speed-chart-body">
        <div className="fn-speed-chart-yaxis fn-mono" aria-hidden="true">
          <span>{formatSpeed(yCeiling)}</span>
          <span>{formatSpeed(yCeiling / 2)}</span>
          <span>0 B/s</span>
        </div>

        <div
          className="fn-speed-chart-canvas"
          onMouseEnter={handleMouseMove}
          onMouseMove={handleMouseMove}
          onMouseLeave={handleMouseLeave}
          onTouchStart={handleTouch}
          onTouchMove={handleTouch}
          onTouchEnd={handleMouseLeave}
          onTouchCancel={handleMouseLeave}
        >
          <svg
            className="fn-speed-chart-svg"
            style={{ height: `${viewHeight}px` }}
            viewBox={`0 0 ${VIEW_WIDTH} ${viewHeight}`}
            preserveAspectRatio="none"
            role="img"
            aria-label={`实时传输速率折线图，当前上传 ${formatSpeed(latest.upBps)}，下载 ${formatSpeed(latest.downBps)}，峰值 ${formatSpeed(peakBps)}`}
          >
            <defs>
              <linearGradient id={uploadGradId} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0%" stopColor="var(--semi-color-primary)" stopOpacity="0.28" />
                <stop offset="100%" stopColor="var(--semi-color-primary)" stopOpacity="0.02" />
              </linearGradient>
              <linearGradient id={downloadGradId} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0%" stopColor="var(--semi-color-success)" stopOpacity="0.26" />
                <stop offset="100%" stopColor="var(--semi-color-success)" stopOpacity="0.02" />
              </linearGradient>
            </defs>

            {/* Horizontal gridlines */}
            <line
              x1={0}
              y1={PAD_TOP}
              x2={VIEW_WIDTH}
              y2={PAD_TOP}
              stroke="var(--semi-color-border)"
              strokeWidth={1}
              strokeDasharray="3 3"
              vectorEffect="non-scaling-stroke"
            />
            <line
              x1={0}
              y1={midY}
              x2={VIEW_WIDTH}
              y2={midY}
              stroke="var(--semi-color-border)"
              strokeWidth={1}
              strokeDasharray="3 3"
              vectorEffect="non-scaling-stroke"
            />
            <line
              x1={0}
              y1={baselineY}
              x2={VIEW_WIDTH}
              y2={baselineY}
              stroke="var(--semi-color-border)"
              strokeWidth={1}
              vectorEffect="non-scaling-stroke"
            />

            {/* Soft gradient area fills */}
            {downloadPath.area && (
              <path d={downloadPath.area} fill={`url(#${downloadGradId})`} />
            )}
            {uploadPath.area && (
              <path d={uploadPath.area} fill={`url(#${uploadGradId})`} />
            )}

            {/* Series curves */}
            {downloadPath.line && (
              <path
                d={downloadPath.line}
                fill="none"
                stroke="var(--semi-color-success)"
                strokeWidth={2}
                strokeLinecap="round"
                strokeLinejoin="round"
                vectorEffect="non-scaling-stroke"
              />
            )}
            {uploadPath.line && (
              <path
                d={uploadPath.line}
                fill="none"
                stroke="var(--semi-color-primary)"
                strokeWidth={2}
                strokeLinecap="round"
                strokeLinejoin="round"
                vectorEffect="non-scaling-stroke"
              />
            )}
          </svg>

          {hovered && (
            <div className="fn-speed-chart-overlay" aria-hidden="true">
              <div
                className="fn-speed-chart-crosshair"
                style={{ left: `${hovered.xPct}%` }}
              />
              <span
                className="fn-speed-chart-point download"
                style={{
                  left: `${hovered.xPct}%`,
                  top: `${hovered.downYPct}%`,
                }}
              />
              <span
                className="fn-speed-chart-point upload"
                style={{
                  left: `${hovered.xPct}%`,
                  top: `${hovered.upYPct}%`,
                }}
              />
              <div
                className={`fn-speed-chart-tooltip ${hovered.xPct > 55 ? 'is-left' : 'is-right'}`}
                style={{ left: `${hovered.xPct}%` }}
              >
                <div className="fn-speed-chart-tooltip-time fn-mono">
                  {formatShortTime(hovered.sample.ts)}
                </div>
                <div className="fn-speed-chart-tooltip-row">
                  <span className="fn-speed-chart-tooltip-label">
                    <span className="fn-speed-chart-dot upload" />
                    <span>上传</span>
                  </span>
                  <strong className="fn-mono">{formatSpeed(hovered.sample.upBps)}</strong>
                </div>
                <div className="fn-speed-chart-tooltip-row">
                  <span className="fn-speed-chart-tooltip-label">
                    <span className="fn-speed-chart-dot download" />
                    <span>下载</span>
                  </span>
                  <strong className="fn-mono">{formatSpeed(hovered.sample.downBps)}</strong>
                </div>
                <div className="fn-speed-chart-tooltip-row fn-speed-chart-tooltip-total">
                  <span className="fn-speed-chart-tooltip-label">合计</span>
                  <strong className="fn-mono">
                    {formatSpeed(hovered.sample.upBps + hovered.sample.downBps)}
                  </strong>
                </div>
              </div>
            </div>
          )}
        </div>
      </div>

      <div className="fn-speed-chart-footer fn-mono">
        <span>{formatShortTime(startTs)}</span>
        <span>实时 · {formatShortTime(endTs)}</span>
      </div>
    </div>
  );
}
