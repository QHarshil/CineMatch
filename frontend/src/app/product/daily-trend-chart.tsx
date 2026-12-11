"use client";

import { useEffect, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import { shortDay, type DayCount } from "@/lib/product-metrics";

const HEIGHT = 240;
const PAD = { top: 12, bottom: 28, left: 36 };
// Room for end labels; narrow screens drop them and rely on the legend.
const LABEL_ROOM = 104;
const NARROW = 520;
const MIN_LABEL_GAP = 16;

/** Rounds up to 1, 2 or 5 times a power of ten, so the top tick is a clean number. */
export function niceCeiling(value: number): number {
  if (value <= 1) return 1;
  const magnitude = 10 ** Math.floor(Math.log10(value));
  const step = [1, 2, 5, 10].find((multiple) => multiple * magnitude >= value) ?? 10;
  return step * magnitude;
}

/**
 * Visitors in gray for context and discoveries in the accent. Both count
 * people per day, so they share one axis. The crosshair snaps to the nearest
 * day, and arrow keys move it.
 */
export function DailyTrendChart({ days }: { days: DayCount[] }) {
  const frame = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(640);
  const [active, setActive] = useState<number | null>(null);

  useEffect(() => {
    const element = frame.current;
    if (!element) return;
    const observer = new ResizeObserver(([entry]) => setWidth(entry?.contentRect.width ?? 640));
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  const narrow = width < NARROW;
  const right = narrow ? 8 : LABEL_ROOM;
  const plotWidth = Math.max(1, width - PAD.left - right);
  const plotHeight = HEIGHT - PAD.top - PAD.bottom;
  // Discoveries count accounts, so a day can have more of them than visitors.
  const top = niceCeiling(Math.max(...days.flatMap((d) => [d.visitors, d.discoverers]), 0));
  const x = (index: number) => PAD.left + (days.length > 1 ? (index / (days.length - 1)) * plotWidth : plotWidth / 2);
  const y = (value: number) => PAD.top + plotHeight - (value / top) * plotHeight;
  const line = (key: "visitors" | "discoverers") =>
    days.map((d, i) => `${i === 0 ? "M" : "L"}${x(i).toFixed(1)},${y(d[key]).toFixed(1)}`).join("");
  const baseline = y(0);
  const wash = `${line("discoverers")}L${x(days.length - 1)},${baseline}L${x(0)},${baseline}Z`;
  const ticks = [0, top / 2, top];

  const last = days.at(-1);
  const lastIndex = days.length - 1;
  const endGap = last ? Math.abs(y(last.visitors) - y(last.discoverers)) : 0;
  const showEndLabels = !narrow && last !== undefined && endGap >= MIN_LABEL_GAP;

  function nearest(event: PointerEvent<SVGRectElement>) {
    const box = event.currentTarget.getBoundingClientRect();
    const ratio = (event.clientX - box.left) / Math.max(1, box.width);
    setActive(Math.min(lastIndex, Math.max(0, Math.round(ratio * lastIndex))));
  }

  function step(event: KeyboardEvent<SVGRectElement>) {
    if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
    event.preventDefault();
    const from = active ?? lastIndex;
    setActive(Math.min(lastIndex, Math.max(0, from + (event.key === "ArrowRight" ? 1 : -1))));
  }

  const hovered = active !== null ? days[active] : undefined;

  return (
    <div ref={frame} className="relative">
      <svg
        width={width}
        height={HEIGHT}
        role="img"
        aria-label={`Visitors and discoveries per day, ${days.length} days`}
      >
        {ticks.map((tick) => (
          <g key={tick}>
            <line
              x1={PAD.left}
              x2={PAD.left + plotWidth}
              y1={y(tick)}
              y2={y(tick)}
              className="stroke-border"
              strokeWidth={1}
            />
            <text
              x={PAD.left - 8}
              y={y(tick)}
              dy="0.32em"
              textAnchor="end"
              className="fill-muted-foreground text-[11px] tabular-nums"
            >
              {tick.toLocaleString("en-US")}
            </text>
          </g>
        ))}
        {days.length > 0 &&
          [0, Math.floor(lastIndex / 2), lastIndex].map((index) => (
            <text
              key={index}
              x={x(index)}
              y={HEIGHT - 8}
              textAnchor={index === 0 ? "start" : index === lastIndex ? "end" : "middle"}
              className="fill-muted-foreground text-[11px]"
            >
              {shortDay(days[index]?.day ?? "")}
            </text>
          ))}

        <path d={wash} className="fill-chart-accent" fillOpacity={0.12} />
        <path
          d={line("visitors")}
          fill="none"
          className="stroke-chart-context"
          strokeWidth={2}
          strokeLinejoin="round"
          strokeLinecap="round"
        />
        <path
          d={line("discoverers")}
          fill="none"
          className="stroke-chart-accent"
          strokeWidth={2}
          strokeLinejoin="round"
          strokeLinecap="round"
        />

        {last && (
          <>
            <circle
              cx={x(lastIndex)}
              cy={y(last.visitors)}
              r={4}
              className="fill-chart-context stroke-background"
              strokeWidth={2}
            />
            <circle
              cx={x(lastIndex)}
              cy={y(last.discoverers)}
              r={4}
              className="fill-chart-accent stroke-background"
              strokeWidth={2}
            />
          </>
        )}
        {showEndLabels && last && (
          <>
            <text x={x(lastIndex) + 10} y={y(last.visitors)} dy="0.32em" className="fill-muted-foreground text-xs">
              Visitors {last.visitors.toLocaleString("en-US")}
            </text>
            <text
              x={x(lastIndex) + 10}
              y={y(last.discoverers)}
              dy="0.32em"
              className="fill-foreground text-xs font-medium"
            >
              Discoveries {last.discoverers.toLocaleString("en-US")}
            </text>
          </>
        )}

        {hovered && active !== null && (
          <line
            x1={x(active)}
            x2={x(active)}
            y1={PAD.top}
            y2={baseline}
            className="stroke-foreground/40"
            strokeWidth={1}
          />
        )}
        <rect
          x={PAD.left}
          y={PAD.top}
          width={plotWidth}
          height={plotHeight}
          fill="transparent"
          tabIndex={0}
          aria-label="Move through the days with the arrow keys"
          className="cursor-crosshair outline-none focus-visible:stroke-ring"
          onPointerMove={nearest}
          onPointerLeave={() => setActive(null)}
          onFocus={() => setActive(lastIndex)}
          onBlur={() => setActive(null)}
          onKeyDown={step}
        />
      </svg>

      {hovered && active !== null && (
        <div
          role="status"
          className="pointer-events-none absolute top-2 z-10 min-w-36 border border-border bg-popover px-3 py-2 text-xs shadow-sm"
          style={{ left: Math.min(Math.max(x(active) - 72, 0), Math.max(0, width - 152)) }}
        >
          <p className="text-muted-foreground">{shortDay(hovered.day)}</p>
          <p className="mt-1 flex items-center gap-2">
            <span aria-hidden="true" className="h-0.5 w-3 bg-chart-accent" />
            <span className="font-semibold text-foreground">{hovered.discoverers.toLocaleString("en-US")}</span>
            <span className="text-muted-foreground">discoveries</span>
          </p>
          <p className="flex items-center gap-2">
            <span aria-hidden="true" className="h-0.5 w-3 bg-chart-context" />
            <span className="font-semibold text-foreground">{hovered.visitors.toLocaleString("en-US")}</span>
            <span className="text-muted-foreground">visitors</span>
          </p>
        </div>
      )}
    </div>
  );
}
