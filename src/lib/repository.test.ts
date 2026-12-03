import { describe, it, expect } from "vitest";
import { QuestDbRepository } from "./repository";
import { MockRepository } from "./mock";
import { QuestDbError, type QuestDbClient } from "./questdb";
import type { Row } from "./transform";
import type { TimeWindow } from "./time";

const TZ = "America/Denver";
const WINDOW: TimeWindow = {
  from: "2026-06-27T06:00:00.000Z",
  to: "2026-06-28T06:00:00.000Z",
  bucket: "hour",
};

/** A client that returns canned rows based on a matcher against the SQL. */
function fakeClient(handlers: Array<[RegExp, Row[]]>): {
  client: QuestDbClient;
  queries: string[];
} {
  const queries: string[] = [];
  const client: QuestDbClient = {
    async query(sql: string) {
      queries.push(sql);
      for (const [re, rows] of handlers) if (re.test(sql)) return rows;
      return [];
    },
  };
  return { client, queries };
}

describe("QuestDbRepository", () => {
  it("resolves device once and reuses it", async () => {
    const { client, queries } = fakeClient([
      [/LATEST ON ts PARTITION BY device_id/, [{ device_id: "dev-x" }]],
    ]);
    const repo = new QuestDbRepository(client, { timezone: TZ });
    await repo.getFlow();
    await repo.getFlow();
    const deviceLookups = queries.filter((q) => q.includes("FROM power_flows LATEST ON"));
    expect(deviceLookups).toHaveLength(1);
  });

  it("retries the device lookup after a transient failure instead of caching the rejection", async () => {
    let attempts = 0;
    const client: QuestDbClient = {
      async query(sql: string) {
        if (/FROM power_flows LATEST ON/.test(sql)) {
          attempts++;
          if (attempts === 1) throw new Error("transient");
          return [{ device_id: "dev-x" }];
        }
        if (/site, grid, pv, battery/.test(sql)) {
          return [{ ts: "x", site: 1, grid: 0, pv: 0, battery: 0 }];
        }
        return [];
      },
    };
    const repo = new QuestDbRepository(client, { timezone: TZ });
    // First read fails while resolving the device id...
    await expect(repo.getFlow()).rejects.toThrow("transient");
    // ...but the next read retries the lookup rather than replaying the failure.
    const snap = await repo.getFlow();
    expect(snap.homeW).toBe(1);
    expect(attempts).toBe(2);
  });

  it("getFlow normalises the latest reading", async () => {
    const { client } = fakeClient([
      [/FROM power_flows LATEST ON/, [{ device_id: "d" }]],
      [/site, grid, pv, battery/, [{ ts: "2026-06-28T02:10:00Z", site: 5274, grid: -7, pv: -2192, battery: -3075 }]],
      [/panel_bess/, [{ ts: "x", soc: 56, soe: 8.1, grid_state: "ON_GRID", connected: true }]],
    ]);
    const repo = new QuestDbRepository(client, { deviceId: "d", timezone: TZ });
    const snap = await repo.getFlow();
    expect(snap.solarW).toBe(2192);
    expect(snap.batteryW).toBe(3075);
    // Battery % is soe / usable (8.1 / 13.5 = 60%), the SPAN convention.
    expect(snap.batterySoc).toBe(60);
  });

  it("getEnergySeries integrates flow rows for the source", async () => {
    const rows: Row[] = [
      { ts: "2026-06-27T06:00:00.000Z", site_w: 1000, pv_w: -2000, grid_w: 0, battery_w: 1000, batt_charge_sum: 0, batt_discharge_sum: 0, grid_import_sum: 0, grid_export_sum: 0, n: 60 },
    ];
    const { client } = fakeClient([[/SAMPLE BY/, rows]]);
    const repo = new QuestDbRepository(client, {
      deviceId: "d",
      timezone: TZ,
      now: () => new Date("2026-06-27T07:00:00.000Z").getTime(),
    });
    const series = await repo.getEnergySeries("solar", WINDOW);
    expect(series.points[0].kWh).toBe(2);
  });
});

describe("QuestDbRepository extra circuits", () => {
  const now = () => Date.parse("2026-12-03T20:05:40Z");
  const missingTable = (table: string) =>
    new QuestDbError(`QuestDB 400: table does not exist [table=${table}]`, 400, "q");

  /** Like fakeClient, but a handler may throw (e.g. a table that doesn't exist). */
  function client(handlers: Array<[RegExp, Row[] | Error]>): QuestDbClient {
    return {
      async query(sql: string) {
        for (const [re, out] of handlers) {
          if (re.test(sql)) {
            if (out instanceof Error) throw out;
            return out;
          }
        }
        return [];
      },
    };
  }

  it("getExtCircuits returns the latest reading of each extra circuit", async () => {
    const repo = new QuestDbRepository(
      client([[/FROM ext_circuits/, [
        { ts: "2026-12-03T20:05:38Z", circuit_id: "tesla-wc-1", name: "Tesla Wall Connector", active_power: -11504.9, breaker_rating: 60 },
      ]]]),
      { timezone: TZ, deviceId: "dev1", now },
    );
    const ext = await repo.getExtCircuits();
    expect(ext).toHaveLength(1);
    expect(ext[0]).toMatchObject({ id: "tesla-wc-1", watts: 11505, external: true, offline: false });
  });

  it("treats a missing ext table as no extra circuits (ext collector not deployed)", async () => {
    const repo = new QuestDbRepository(
      client([
        [/FROM ext_circuits/, missingTable("ext_circuits")],
        [/FROM ext_power_usage/, missingTable("ext_power_usage")],
        [/FROM power_usage/, [{ node_id: "c1", name: "Heat Pump", imported_wh: 0, exported_wh: 4000 }]],
      ]),
      { timezone: TZ, deviceId: "dev1", now },
    );
    expect(await repo.getExtCircuits()).toEqual([]);
    const energy = await repo.getCircuitEnergy(WINDOW);
    expect(energy.map((c) => c.id)).toEqual(["c1"]);
  });

  it("still surfaces other QuestDB errors", async () => {
    const repo = new QuestDbRepository(
      client([[/FROM ext_circuits/, new QuestDbError("QuestDB query timed out after 5000ms")]]),
      { timezone: TZ, deviceId: "dev1", now },
    );
    await expect(repo.getExtCircuits()).rejects.toThrow("timed out");
  });

  it("getCircuitEnergy ranks extra circuits alongside SPAN circuits", async () => {
    const repo = new QuestDbRepository(
      client([
        [/FROM ext_power_usage/, [{ node_id: "tesla-wc-1", name: "Tesla Wall Connector", imported_wh: 0, exported_wh: 20768 }]],
        [/FROM power_usage/, [{ node_id: "c1", name: "Heat Pump", imported_wh: 0, exported_wh: 4000 }]],
      ]),
      { timezone: TZ, deviceId: "dev1", now },
    );
    const energy = await repo.getCircuitEnergy(WINDOW);
    expect(energy.map((c) => [c.id, c.kWh])).toEqual([
      ["tesla-wc-1", 20.768],
      ["c1", 4],
    ]);
  });

  it("getCircuitSeries never lets an ext-table failure break a SPAN circuit's history", async () => {
    const queries: string[] = [];
    const repo = new QuestDbRepository(
      {
        async query(sql: string) {
          queries.push(sql);
          if (/FROM ext_power_usage/.test(sql)) throw new QuestDbError("QuestDB query timed out after 8000ms");
          return [{ ts: "2026-06-27T06:00:00.000Z", wh: 4000 }];
        },
      },
      { timezone: TZ, deviceId: "dev1", now },
    );
    const series = await repo.getCircuitSeries("6fe91a5372bc4b28a5986df5c932d776", WINDOW);
    expect(series.totals.kWh).toBe(4);
    expect(queries.some((q) => q.includes("ext_power_usage"))).toBe(false);
  });

  it("getCircuitSeries reads an extra circuit's energy from ext_power_usage", async () => {
    const repo = new QuestDbRepository(
      client([
        [/FROM ext_power_usage/, [{ ts: "2026-06-27T06:00:00.000Z", wh: 11500 }, { ts: "2026-06-27T07:00:00.000Z", wh: 0 }]],
        [/FROM power_usage/, []],
      ]),
      { timezone: TZ, deviceId: "dev1", now },
    );
    const series = await repo.getCircuitSeries("tesla-wc-1", WINDOW);
    expect(series.points.map((p) => p.kWh)).toEqual([11.5, 0]);
    expect(series.totals.kWh).toBe(11.5);
  });
});

describe("MockRepository", () => {
  const repo = new MockRepository();

  it("flow snapshot keeps the home invariant", async () => {
    const f = await repo.getFlow();
    expect(f.solarW + f.gridW + f.batteryW).toBe(f.homeW);
  });

  it("produces a non-empty hourly solar series", async () => {
    const s = await repo.getEnergySeries("solar", WINDOW);
    expect(s.points.length).toBeGreaterThan(0);
    expect(s.totals.kWh).toBeGreaterThan(0);
  });

  it("battery series has charge and discharge totals", async () => {
    const s = await repo.getEnergySeries("battery", WINDOW);
    expect(s.totals.chargedKWh).toBeGreaterThan(0);
    expect(s.totals.dischargedKWh).toBeGreaterThan(0);
  });

  it("returns ranked circuits", async () => {
    const c = await repo.getCircuits();
    expect(c[0].watts).toBeGreaterThanOrEqual(c[1].watts);
  });
});
