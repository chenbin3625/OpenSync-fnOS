import {
  memo,
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type MouseEvent,
  type TouchEvent,
} from 'react';
import type { SpeedSample } from '../lib/ws';
import { formatShortTime, formatSpeed } from '../lib/format';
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

interface ChartPathPair {
  line: string;
  area: string;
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

function buildSmoothPaths(points: Point[], baselineY: number): ChartPathPair {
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

function displayShortTime(ts: number): string {
  return ts ? formatShortTime(ts) : '--:--:--';
}

const SpeedChartSvg = memo(function SpeedChartSvg({
  viewHeight,
  baselineY,
  midY,
  uploadGradId,
  downloadGradId,
  uploadPath,
  downloadPath,
  ariaLabel,
}: {
  viewHeight: number;
  baselineY: number;
  midY: number;
  uploadGradId: string;
  downloadGradId: string;
  uploadPath: ChartPathPair;
  downloadPath: ChartPathPair;
  ariaLabel: string;
}) {
  return (
    <svg
      className="fn-speed-chart-svg"
      style={{ height: `${viewHeight}px` }}
      viewBox={`0 0 ${VIEW_WIDTH} ${viewHeight}`}
      preserveAspectRatio="none"
      role="img"
      aria-label={ariaLabel}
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

      {downloadPath.area && (
        <path d={downloadPath.area} fill={`url(#${downloadGradId})`} />
      )}
      {uploadPath.area && (
        <path d={uploadPath.area} fill={`url(#${uploadGradId})`} />
      )}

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
  );
});

const SpeedChartOverlay = memo(function SpeedChartOverlay({
  sample,
  xPct,
  upYPct,
  downYPct,
}: {
  sample: SpeedSample;
  xPct: number;
  upYPct: number;
  downYPct: number;
}) {
  return (
    <div className="fn-speed-chart-overlay" aria-hidden="true">
      <div className="fn-speed-chart-crosshair" style={{ left: `${xPct}%` }} />
      <span
        className="fn-speed-chart-point download"
        style={{ left: `${xPct}%`, top: `${downYPct}%` }}
      />
      <span
        className="fn-speed-chart-point upload"
        style={{ left: `${xPct}%`, top: `${upYPct}%` }}
      />
      <div
        className={`fn-speed-chart-tooltip ${xPct > 55 ? 'is-left' : 'is-right'}`}
        style={{ left: `${xPct}%` }}
      >
        <div className="fn-speed-chart-tooltip-time fn-mono">
          {displayShortTime(sample.ts)}
        </div>
        <div className="fn-speed-chart-tooltip-row">
          <span className="fn-speed-chart-tooltip-label">
            <span className="fn-speed-chart-dot upload" />
            <span>上传</span>
          </span>
          <strong className="fn-mono">{formatSpeed(sample.upBps)}</strong>
        </div>
        <div className="fn-speed-chart-tooltip-row">
          <span className="fn-speed-chart-tooltip-label">
            <span className="fn-speed-chart-dot download" />
            <span>下载</span>
          </span>
          <strong className="fn-mono">{formatSpeed(sample.downBps)}</strong>
        </div>
        <div className="fn-speed-chart-tooltip-row fn-speed-chart-tooltip-total">
          <span className="fn-speed-chart-tooltip-label">合计</span>
          <strong className="fn-mono">
            {formatSpeed(sample.upBps + sample.downBps)}
          </strong>
        </div>
      </div>
    </div>
  );
});

export default memo(function SpeedChart({ samples, height = 104 }: SpeedChartProps) {
  const uid = useId().replace(/:/g, '');
  const uploadGradId = `fn-up-grad-${uid}`;
  const downloadGradId = `fn-down-grad-${uid}`;
  const [hoverIndex, setHoverIndex] = useState<number | null>(null);
  const rectRef = useRef<DOMRect | null>(null);

  const viewHeight = Math.max(76, height);
  const baselineY = viewHeight - PAD_BOTTOM;
  const plotHeight = baselineY - PAD_TOP;
  const midY = PAD_TOP + plotHeight / 2;

  useEffect(() => {
    const clearRect = () => {
      rectRef.current = null;
    };
    window.addEventListener('resize', clearRect);
    return () => window.removeEventListener('resize', clearRect);
  }, []);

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
    const normalizedSamples: SpeedSample[] =
      samples.length >= 2
        ? samples
        : [
            { ts: 0, upBps: 0, downBps: 0 },
            ...(samples.length === 1 ? samples : [{ ts: 0, upBps: 0, downBps: 0 }]),
          ];

    let maxVal = 0;
    for (const s of normalizedSamples) {
      if (s.upBps > maxVal) maxVal = s.upBps;
      if (s.downBps > maxVal) maxVal = s.downBps;
    }

    const ceiling = niceSpeedCeiling(maxVal);
    const stepX = VIEW_WIDTH / (normalizedSamples.length - 1);

    const nextUpPoints: Point[] = [];
    const nextDownPoints: Point[] = [];

    for (let i = 0; i < normalizedSamples.length; i += 1) {
      const s = normalizedSamples[i];
      const x = i * stepX;
      const upRatio = Math.min(1, Math.max(0, s.upBps / ceiling));
      const downRatio = Math.min(1, Math.max(0, s.downBps / ceiling));
      nextUpPoints.push({ x, y: baselineY - upRatio * plotHeight });
      nextDownPoints.push({ x, y: baselineY - downRatio * plotHeight });
    }

    return {
      latest: normalizedSamples[normalizedSamples.length - 1],
      peakBps: maxVal,
      yCeiling: ceiling,
      uploadPath: buildSmoothPaths(nextUpPoints, baselineY),
      downloadPath: buildSmoothPaths(nextDownPoints, baselineY),
      startTs: normalizedSamples[0]?.ts ?? 0,
      endTs: normalizedSamples[normalizedSamples.length - 1]?.ts ?? 0,
      safeSamples: normalizedSamples,
      upPoints: nextUpPoints,
      downPoints: nextDownPoints,
    };
  }, [samples, baselineY, plotHeight]);

  const updateHoverByClientX = useCallback(
    (clientX: number, el: HTMLDivElement, refreshRect = false) => {
      if (safeSamples.length === 0) return;
      if (refreshRect || !rectRef.current) {
        rectRef.current = el.getBoundingClientRect();
      }
      const rect = rectRef.current;
      if (rect.width <= 0) return;
      const ratio = Math.min(1, Math.max(0, (clientX - rect.left) / rect.width));
      const idx = Math.min(
        safeSamples.length - 1,
        Math.max(0, Math.round(ratio * (safeSamples.length - 1))),
      );
      setHoverIndex((prev) => (prev === idx ? prev : idx));
    },
    [safeSamples.length],
  );

  const handleMouseEnter = useCallback(
    (e: MouseEvent<HTMLDivElement>) => {
      updateHoverByClientX(e.clientX, e.currentTarget, true);
    },
    [updateHoverByClientX],
  );

  const handleMouseMove = useCallback(
    (e: MouseEvent<HTMLDivElement>) => {
      updateHoverByClientX(e.clientX, e.currentTarget);
    },
    [updateHoverByClientX],
  );

  const handlePointerLeave = useCallback(() => {
    rectRef.current = null;
    setHoverIndex(null);
  }, []);

  const handleTouchStart = useCallback(
    (e: TouchEvent<HTMLDivElement>) => {
      const touch = e.touches[0];
      if (!touch) return;
      updateHoverByClientX(touch.clientX, e.currentTarget, true);
    },
    [updateHoverByClientX],
  );

  const handleTouchMove = useCallback(
    (e: TouchEvent<HTMLDivElement>) => {
      const touch = e.touches[0];
      if (!touch) return;
      updateHoverByClientX(touch.clientX, e.currentTarget);
    },
    [updateHoverByClientX],
  );

  const hovered = useMemo(() => {
    if (hoverIndex === null || safeSamples.length === 0) return null;
    const idx = Math.min(safeSamples.length - 1, Math.max(0, hoverIndex));
    const sample = safeSamples[idx];
    const upPt = upPoints[idx];
    const downPt = downPoints[idx];
    if (!sample || !upPt || !downPt) return null;
    return {
      sample,
      xPct: (upPt.x / VIEW_WIDTH) * 100,
      upYPct: (upPt.y / viewHeight) * 100,
      downYPct: (downPt.y / viewHeight) * 100,
    };
  }, [hoverIndex, safeSamples, upPoints, downPoints, viewHeight]);

  const ariaLabel = useMemo(
    () => `实时传输速率折线图，当前上传 ${formatSpeed(latest.upBps)}，下载 ${formatSpeed(latest.downBps)}，峰值 ${formatSpeed(peakBps)}`,
    [latest.upBps, latest.downBps, peakBps],
  );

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
          onMouseEnter={handleMouseEnter}
          onMouseMove={handleMouseMove}
          onMouseLeave={handlePointerLeave}
          onTouchStart={handleTouchStart}
          onTouchMove={handleTouchMove}
          onTouchEnd={handlePointerLeave}
          onTouchCancel={handlePointerLeave}
        >
          <SpeedChartSvg
            viewHeight={viewHeight}
            baselineY={baselineY}
            midY={midY}
            uploadGradId={uploadGradId}
            downloadGradId={downloadGradId}
            uploadPath={uploadPath}
            downloadPath={downloadPath}
            ariaLabel={ariaLabel}
          />

          {hovered && (
            <SpeedChartOverlay
              sample={hovered.sample}
              xPct={hovered.xPct}
              upYPct={hovered.upYPct}
              downYPct={hovered.downYPct}
            />
          )}
        </div>
      </div>

      <div className="fn-speed-chart-footer fn-mono">
        <span>{displayShortTime(startTs)}</span>
        <span>实时 · {displayShortTime(endTs)}</span>
      </div>
    </div>
  );
});
