import type {
  Circuit,
  CircuitEnergy,
  EnergySeries,
  FlowSnapshot,
  StatSource,
} from "./types";
import type { TimeWindow } from "./time";
import type { QuestDbClient } from "./questdb";
import {
  circuitEnergySql,
  circuitSeriesSql,
  circuitsLatestSql,
  extCircuitEnergySql,
  extCircuitSeriesSql,
  extCircuitsLatestSql,
  flowSeriesSql,
  flowTotalsSql,
  latestBatterySql,
  latestDeviceSql,
  latestFlowSql,
  socSeriesSql,
} from "./sql";
import {
  batteryPercent,
  circuitEnergyFromRows,
  circuitSeriesFromRows,
  homeSourceMix,
  num,
  seriesFromFlowRows,
  toCircuits,
  toExtCircuit,
  toFlowSnapshot,
  type Row,
} from "./transform";
import { QuestDbError } from "./questdb";

export interface SocPoint {
  ts: string;
  soc: number | null;
}

/** Read model the API routes depend on. Mockable for tests / demo. */
export interface Repository {
  getFlow(): Promise<FlowSnapshot>;
  /** SPAN circuits' latest state (the live path's circuit metadata). */
  getCircuits(): Promise<Circuit[]>;
  /** Latest reading of each extra circuit (loads outside SPAN); [] if none. */
  getExtCircuits(): Promise<Circuit[]>;
  getEnergySeries(source: StatSource, window: TimeWindow): Promise<EnergySeries>;
  getSocSeries(window: TimeWindow): Promise<SocPoint[]>;
  getCircuitEnergy(window: TimeWindow): Promise<CircuitEnergy[]>;
  getCircuitSeries(circuitId: string, window: TimeWindow): Promise<EnergySeries>;
}

export interface QuestDbRepositoryOptions {
  deviceId?: string | null;
  timezone: string;
  now?: () => number;
}

export class QuestDbRepository implements Repository {
  private readonly client: QuestDbClient;
  private readonly timezone: string;
  private readonly now: () => number;
  private configuredDevice: string | null;
  private devicePromise: Promise<string | null> | null = null;

  constructor(client: QuestDbClient, opts: QuestDbRepositoryOptions) {
    this.client = client;
    this.timezone = opts.timezone;
    this.now = opts.now ?? Date.now;
    this.configuredDevice = opts.deviceId ?? null;
  }

  /** Resolve and cache the device id (configured, else most-recent). */
  private device(): Promise<string | null> {
    if (this.configuredDevice) return Promise.resolve(this.configuredDevice);
    if (!this.devicePromise) {
      this.devicePromise = this.client.query(latestDeviceSql()).then((rows) => {
        const id = rows[0]?.device_id;
        return id ? String(id) : null;
      });
      // Never cache a rejection: a transient QuestDB blip on the first lookup
      // would otherwise brick every future read (the singleton repository is
      // reused process-wide) until a restart. Drop it so the next call retries.
      this.devicePromise.catch(() => {
        this.devicePromise = null;
      });
    }
    return this.devicePromise;
  }

  async getFlow(): Promise<FlowSnapshot> {
    const device = await this.device();
    const [flowRows, batteryRows] = await Promise.all([
      this.client.query(latestFlowSql(device)),
      this.client.query(latestBatterySql(device)),
    ]);
    if (!flowRows[0]) {
      throw new Error("No power_flows data available");
    }
    return toFlowSnapshot(flowRows[0], batteryRows[0] ?? null);
  }

  async getCircuits(): Promise<Circuit[]> {
    const device = await this.device();
    const rows = await this.client.query(circuitsLatestSql(device));
    return toCircuits(rows).sort((a, b) => b.watts - a.watts);
  }

  async getExtCircuits(): Promise<Circuit[]> {
    const rows = await this.queryExt(extCircuitsLatestSql());
    const now = this.now();
    return rows.map((r) => toExtCircuit(r, now)).sort((a, b) => b.watts - a.watts);
  }

  /**
   * Query an ext_* table. Those tables exist only once the collector's `ext`
   * subcommand has run, so a missing table means "no extra circuits", not an
   * error. Every other failure still surfaces.
   */
  private async queryExt(sql: string): Promise<Row[]> {
    try {
      return await this.client.query(sql);
    } catch (err) {
      if (err instanceof QuestDbError && /table does not exist/i.test(err.message)) return [];
      throw err;
    }
  }

  async getEnergySeries(
    source: StatSource,
    window: TimeWindow,
  ): Promise<EnergySeries> {
    const device = await this.device();
    const rows = await this.client.query(flowSeriesSql(window, this.timezone, device));
    return seriesFromFlowRows(rows, window, source, this.now());
  }

  async getSocSeries(window: TimeWindow): Promise<SocPoint[]> {
    const device = await this.device();
    const rows = await this.client.query(socSeriesSql(window, this.timezone, device));
    return rows.map((r) => ({
      ts: String(r.ts),
      soc: batteryPercent(num(r.soe), num(r.soc)),
    }));
  }

  async getCircuitEnergy(window: TimeWindow): Promise<CircuitEnergy[]> {
    const device = await this.device();
    const [circuitRows, extRows, totalsRows] = await Promise.all([
      this.client.query(circuitEnergySql(window, device)),
      this.queryExt(extCircuitEnergySql(window)),
      this.client.query(flowTotalsSql(window, device)),
    ]);
    const mix = totalsRows[0]
      ? homeSourceMix(totalsRows[0])
      : { solar: 0, battery: 0, grid: 0 };
    // ext_power_usage mirrors power_usage, so both rank together.
    return circuitEnergyFromRows([...circuitRows, ...extRows], mix);
  }

  async getCircuitSeries(circuitId: string, window: TimeWindow): Promise<EnergySeries> {
    const device = await this.device();
    // A circuit id is either SPAN's or an extra circuit's, never both. Read
    // SPAN's table first and fall back to ext_power_usage only when it has no
    // rows, so a SPAN circuit's history never depends on the ext table.
    const spanRows = await this.client.query(
      circuitSeriesSql(circuitId, window, this.timezone, device),
    );
    if (spanRows.length > 0) return circuitSeriesFromRows(spanRows, window);
    const extRows = await this.queryExt(extCircuitSeriesSql(circuitId, window, this.timezone));
    return circuitSeriesFromRows(extRows, window);
  }
}
