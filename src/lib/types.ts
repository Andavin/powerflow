/**
 * Powerflow domain model.
 *
 * Sign conventions (normalised away from QuestDB's raw `power_flows`):
 *   - solarW  >= 0           : instantaneous PV production
 *   - gridW   signed         : + importing from grid, - exporting to grid
 *   - batteryW signed        : + discharging to home, - charging from home
 *   - homeW   >= 0           : household load
 * Invariant: homeW = solarW + gridW + batteryW
 */

/** The four energy sources, in canonical display order. Single source of truth
 *  for both the `StatSource` union and any runtime iteration/validation. */
export const STAT_SOURCES = ["home", "solar", "battery", "grid"] as const;
export type StatSource = (typeof STAT_SOURCES)[number];
export type StatRange = "today" | "week" | "month" | "year";
export type Bucket = "hour" | "day" | "month";

export interface FlowSnapshot {
  ts: string;
  homeW: number;
  solarW: number;
  gridW: number;
  batteryW: number;
  batterySoc: number | null;
  gridState: string | null;
  batteryConnected: boolean | null;
}

export interface Circuit {
  id: string;
  name: string;
  watts: number;
  relayState: string;
  isOn: boolean;
  space: number | null;
  breakerRating: number | null;
  sheddable: boolean;
  alwaysOn: boolean;
  /**
   * Whether the app may toggle this circuit's relay. SPAN-authoritative and
   * default-deny: true only when the panel marks the relay settable AND the
   * circuit is not always-on. Never reflects the app's own control flag.
   */
  controllable: boolean;
  /** A load outside the SPAN panel (ext_circuits), e.g. a Tesla Wall Connector. */
  external?: boolean;
  /** External only: its source has stopped reporting (watts then reads 0). */
  offline?: boolean;
}

export interface TopConsumer {
  id: string;
  name: string;
  watts: number;
  /** Fraction of total home load, 0..1. */
  share: number;
}

/** A single time bucket in an energy series. */
export interface EnergyPoint {
  /** ISO timestamp marking the start of the bucket. */
  ts: string;
  /** Energy in this bucket, kWh. For battery this is net (see charge/discharge). */
  kWh: number;
  /** Battery only: energy charged (>=0). */
  chargedKWh?: number;
  /** Battery only: energy discharged (>=0). */
  dischargedKWh?: number;
  /** Grid only: energy imported from the grid (>=0). */
  importedKWh?: number;
  /** Grid only: energy exported to the grid (>=0). */
  exportedKWh?: number;
  /** Battery state-of-charge at bucket end, % (when available). */
  soc?: number | null;
}

export interface EnergySeries {
  source: StatSource;
  range: StatRange | "custom";
  bucket: Bucket;
  /** Inclusive ISO start of the window. */
  from: string;
  /** Exclusive ISO end of the window. */
  to: string;
  points: EnergyPoint[];
  /** Aggregate totals over the window, kWh. */
  totals: {
    kWh: number;
    chargedKWh?: number;
    dischargedKWh?: number;
    importedKWh?: number;
    exportedKWh?: number;
  };
}

/** Per-circuit energy with source attribution, for the Stats list. */
export interface CircuitEnergy {
  id: string;
  name: string;
  kWh: number;
  /** Source mix as fractions 0..1 (solar/battery/grid), best-effort. */
  mix: { solar: number; battery: number; grid: number };
}
