"use client";

import type { ReactNode } from "react";
import { todayStr } from "@/lib/client/tz";
import { SOURCE_COLOR } from "@/lib/palette";

export function Card({
  children,
  className = "",
  as: Tag = "section",
}: {
  children: ReactNode;
  className?: string;
  as?: "section" | "div" | "article";
}) {
  return (
    <Tag
      className={`rounded-2xl border border-border bg-surface ${className}`}
    >
      {children}
    </Tag>
  );
}

export interface SegmentedOption<T extends string> {
  value: T;
  label: string;
}

/** Pill-style segmented control (the Today/Week/Month/Year + source tabs). */
export function Segmented<T extends string>({
  options,
  value,
  onChange,
  size = "md",
  ariaLabel,
}: {
  options: SegmentedOption<T>[];
  value: T;
  onChange: (value: T) => void;
  size?: "sm" | "md";
  ariaLabel?: string;
}) {
  const pad = size === "sm" ? "px-3 py-1.5 text-sm" : "px-4 py-2";
  return (
    <div
      role="tablist"
      aria-label={ariaLabel}
      className="inline-flex w-full rounded-full bg-surface-2 p-1"
    >
      {options.map((opt) => {
        const active = opt.value === value;
        return (
          <button
            key={opt.value}
            role="tab"
            aria-selected={active}
            onClick={() => onChange(opt.value)}
            className={`flex-1 whitespace-nowrap rounded-full text-center font-medium transition ${pad} ${
              active
                ? "bg-surface-3 text-fg shadow"
                : "text-muted hover:text-fg"
            }`}
          >
            {opt.label}
          </button>
        );
      })}
    </div>
  );
}

export function StatNumber({
  value,
  unit,
  color,
  className = "",
}: {
  value: string;
  unit: string;
  color?: string;
  className?: string;
}) {
  return (
    <span className={`tabular-nums ${className}`} style={color ? { color } : undefined}>
      <span className="font-semibold tracking-tight">{value}</span>
      <span className="ml-0.5 text-[0.6em] font-medium text-muted">{unit}</span>
    </span>
  );
}

/** Labelled date picker for the custom-range controls. */
export function DateField({
  label,
  value,
  onChange,
  min,
  max,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  /** Lower bound (YYYY-MM-DD). Defaults to no lower bound. */
  min?: string;
  /** Upper bound (YYYY-MM-DD). Defaults to today. */
  max?: string;
}) {
  return (
    <label className="flex flex-1 flex-col gap-1 text-xs text-muted">
      {label}
      <input
        type="date"
        value={value}
        min={min}
        max={max ?? todayStr()}
        onChange={(e) => onChange(e.target.value)}
        className="rounded-lg border border-border bg-surface px-3 py-2 text-sm text-fg outline-none focus:border-battery focus-visible:border-battery focus-visible:ring-2 focus-visible:ring-battery/40"
      />
    </label>
  );
}

/**
 * Powerflow brand mark (gradient bar + wordmark). `lg` is the login variant:
 * larger, and rendered as an <h1> so the login page keeps its heading.
 */
export function Wordmark({ size = "sm" }: { size?: "sm" | "lg" }) {
  const lg = size === "lg";
  const Heading = lg ? "h1" : "span";
  return (
    <span className={`flex items-center ${lg ? "gap-3" : "gap-2"}`}>
      <span
        className={`inline-block rounded-full bg-gradient-to-b from-solar via-battery to-grid ${
          lg ? "h-7 w-3" : "h-5 w-2"
        }`}
      />
      <Heading className={`font-semibold tracking-tight${lg ? " text-2xl" : ""}`}>Powerflow</Heading>
    </span>
  );
}

/** Small On/Off status chip for a circuit relay. */
/**
 * On/Off pill. `offline` (an extra circuit whose source stopped reporting)
 * overrides it: its power is unknown, so neither On nor Off would be true.
 */
export function StatusPill({ on, offline = false }: { on: boolean; offline?: boolean }) {
  const active = on && !offline;
  return (
    <span
      className={`rounded-sm px-2 py-0.5 text-[10px] font-semibold uppercase tracking-wide ${
        active ? "bg-positive/15 text-positive" : "bg-surface-3 text-faint"
      }`}
    >
      {offline ? "Offline" : on ? "On" : "Off"}
    </span>
  );
}

export function Spinner({ className = "" }: { className?: string }) {
  return (
    <span
      role="status"
      aria-label="Loading"
      className={`inline-block h-6 w-6 animate-spin rounded-full border-2 border-surface-3 border-t-battery ${className}`}
    />
  );
}

/**
 * Live-connection status: a colored dot plus a polite "Live"/"Connecting…"
 * label. Renders a fragment so callers supply their own wrapper (and any
 * trailing content, e.g. the flow caption).
 */
export function LiveDot({ connected }: { connected: boolean }) {
  return (
    <>
      <span
        className={`inline-block h-1.5 w-1.5 rounded-full ${connected ? "bg-positive" : "bg-faint"}`}
        aria-hidden
      />
      <span aria-live="polite" aria-atomic="true">
        {connected ? "Live" : "Connecting…"}
      </span>
    </>
  );
}

/**
 * Period-over-period change badge: `↑/↓ NN%`, tinted teal when flat-or-down
 * (less energy) and amber when up. `children` appends an optional suffix such
 * as " vs last week" inside the same element.
 */
export function DeltaBadge({
  value,
  className = "",
  children,
}: {
  value: number;
  className?: string;
  children?: ReactNode;
}) {
  return (
    <span
      className={className}
      style={{ color: value <= 0 ? SOURCE_COLOR.battery : SOURCE_COLOR.solar }}
    >
      {value > 0 ? "↑" : "↓"} {Math.abs(value * 100).toFixed(0)}%{children}
    </span>
  );
}

export function ErrorNote({ message }: { message: string }) {
  return (
    <p role="alert" className="rounded-xl border border-negative/40 bg-negative/10 px-4 py-3 text-sm text-negative">
      {message}
    </p>
  );
}
