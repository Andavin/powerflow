import { describe, it, expect } from "vitest";
import {
  escapeLiteral,
  latestDeviceSql,
  latestFlowSql,
  latestBatterySql,
  circuitsLatestSql,
  flowSeriesSql,
  socSeriesSql,
  circuitEnergySql,
  circuitSeriesSql,
  flowTotalsSql,
  freshnessSql,
  extCircuitsLatestSql,
  extCircuitEnergySql,
  extCircuitSeriesSql,
} from "./sql";
import type { TimeWindow } from "./time";

const TZ = "America/Denver";
const WINDOW: TimeWindow = {
  from: "2026-06-27T06:00:00.000Z",
  to: "2026-06-28T06:00:00.000Z",
  bucket: "hour",
};

describe("escapeLiteral", () => {
  it("doubles single quotes", () => {
    expect(escapeLiteral("a'b")).toBe("a''b");
  });
});

describe("latest queries", () => {
  it("latestDeviceSql uses LATEST ON", () => {
    expect(latestDeviceSql()).toContain("LATEST ON ts PARTITION BY device_id");
  });

  it("latestFlowSql selects the four raw channels", () => {
    const sql = latestFlowSql("dev1");
    expect(sql).toContain("site");
    expect(sql).toContain("grid");
    expect(sql).toContain("pv");
    expect(sql).toContain("battery");
    expect(sql).toContain("WHERE device_id = 'dev1'");
    expect(sql).toContain("LATEST ON ts PARTITION BY device_id");
  });

  it("omits the WHERE clause when no device id", () => {
    expect(latestFlowSql(null)).not.toContain("WHERE");
  });

  it("latestBatterySql reads soc/soe/grid_state", () => {
    const sql = latestBatterySql("dev1");
    expect(sql).toContain("soc");
    expect(sql).toContain("grid_state");
    expect(sql).toContain("connected");
  });

  it("latestBatterySql also reads the r202633+ battery columns", () => {
    // communication_state replaces `connected`, islanding_state replaces
    // grid_state. Both legacy columns stay selected for older firmware.
    const sql = latestBatterySql("dev1");
    expect(sql).toContain("communication_state");
    expect(sql).toContain("islanding_state");
  });
});

describe("circuitsLatestSql", () => {
  it("wraps LATEST ON in a subquery and orders by draw", () => {
    const sql = circuitsLatestSql("dev1");
    expect(sql).toContain("LATEST ON ts PARTITION BY circuit_id");
    expect(sql).toMatch(/SELECT \* FROM \([\s\S]*\) ORDER BY active_power ASC/);
  });
});

describe("flowSeriesSql", () => {
  const sql = flowSeriesSql(WINDOW, TZ, "dev1");
  it("filters by device and time window", () => {
    expect(sql).toContain("device_id = 'dev1'");
    expect(sql).toContain("ts >= '2026-06-27T06:00:00.000Z'");
    expect(sql).toContain("ts < '2026-06-28T06:00:00.000Z'");
  });
  it("samples hourly aligned to the panel timezone", () => {
    expect(sql).toContain("SAMPLE BY 1h");
    expect(sql).toContain("ALIGN TO CALENDAR TIME ZONE 'America/Denver'");
  });
  it("includes battery charge/discharge split and count", () => {
    expect(sql).toContain("batt_charge_sum");
    expect(sql).toContain("batt_discharge_sum");
    expect(sql).toContain("grid_import_sum");
    expect(sql).toContain("count() n");
  });
  it("uses the right unit for daily/monthly buckets", () => {
    expect(flowSeriesSql({ ...WINDOW, bucket: "day" }, TZ, null)).toContain(
      "SAMPLE BY 1d",
    );
    expect(flowSeriesSql({ ...WINDOW, bucket: "month" }, TZ, null)).toContain(
      "SAMPLE BY 1M",
    );
  });
});

describe("socSeriesSql", () => {
  it("reads soc from panel_bess with linear fill", () => {
    const sql = socSeriesSql(WINDOW, TZ, "dev1");
    expect(sql).toContain("avg(soc)");
    expect(sql).toContain("avg(soe)");
    expect(sql).toContain("panel_bess");
    expect(sql).toContain("FILL(LINEAR)");
  });
});

describe("circuitEnergySql", () => {
  it("sums per-circuit energy within the window", () => {
    const sql = circuitEnergySql(WINDOW, "dev1");
    expect(sql).toContain("node_type = 'circuit'");
    expect(sql).toContain("sum(imported_wh)");
    expect(sql).toContain("GROUP BY node_id, name");
  });
});

describe("circuitSeriesSql", () => {
  it("samples one circuit's energy, tz-aligned with zero fill", () => {
    const sql = circuitSeriesSql("abc123", WINDOW, TZ, "dev1");
    expect(sql).toContain("node_id = 'abc123'");
    expect(sql).toContain("node_type = 'circuit'");
    expect(sql).toContain("sum(exported_wh)");
    expect(sql).toContain("SAMPLE BY 1h FILL(0)");
    expect(sql).toContain("ALIGN TO CALENDAR TIME ZONE 'America/Denver'");
  });
  it("escapes the circuit id", () => {
    expect(circuitSeriesSql("a'b", WINDOW, TZ, null)).toContain("node_id = 'a''b'");
  });
});

describe("extra-circuit queries", () => {
  // Extra circuits come from devices outside SPAN, so they are never filtered
  // by the SPAN device id.
  it("reads the latest reading of every extra circuit, with its timestamp", () => {
    const sql = extCircuitsLatestSql();
    expect(sql).toContain("FROM ext_circuits LATEST ON ts PARTITION BY circuit_id");
    expect(sql).toMatch(/SELECT ts, circuit_id, name, active_power, breaker_rating/);
    expect(sql).not.toContain("device_id =");
  });
  it("sums extra-circuit energy from ext_power_usage within the window", () => {
    const sql = extCircuitEnergySql(WINDOW);
    expect(sql).toContain("FROM ext_power_usage");
    expect(sql).toContain("node_type = 'circuit'");
    expect(sql).toContain("GROUP BY node_id, name");
    expect(sql).toContain(`ts >= '${WINDOW.from}'`);
    expect(sql).not.toContain("device_id =");
  });
  it("samples one extra circuit's energy like a SPAN circuit's", () => {
    const sql = extCircuitSeriesSql("tesla-wc-E4A2'5", WINDOW, TZ);
    expect(sql).toContain("FROM ext_power_usage");
    expect(sql).toContain("node_id = 'tesla-wc-E4A2''5'");
    expect(sql).toContain("SAMPLE BY 1h FILL(0)");
    expect(sql).not.toContain("device_id =");
  });
});

describe("flowTotalsSql", () => {
  it("aggregates the whole window without SAMPLE BY", () => {
    const sql = flowTotalsSql(WINDOW, "dev1");
    expect(sql).not.toContain("SAMPLE BY");
    expect(sql).toContain("avg(site)");
    expect(sql).toContain("count() n");
  });
  it("reads the hourly rollup (weighted) for a long window", () => {
    const sql = flowTotalsSql(LONG, "dev1");
    expect(sql).toContain("FROM power_flows_1h");
    expect(sql).toContain("sum(site_w * n) / sum(n) site_w");
    expect(sql).toContain("sum(grid_import_sum) grid_import_sum");
    expect(sql).not.toContain("avg(site)");
    expect(sql).not.toContain("SAMPLE BY");
  });
});

// A window longer than ~26h reads the hourly rollup view (power_flows_1h);
// shorter ones stay on the raw table. See usesRollup() in sql.ts.
const LONG: TimeWindow = {
  from: "2026-01-01T07:00:00.000Z",
  to: "2026-07-01T06:00:00.000Z",
  bucket: "month",
};

describe("flowSeriesSql — hourly rollup routing", () => {
  it("reads the rollup with count-weighted averages for a long window", () => {
    const sql = flowSeriesSql(LONG, TZ, "dev1");
    expect(sql).toContain("FROM power_flows_1h");
    expect(sql).toContain("sum(site_w * n) / sum(n) site_w");
    expect(sql).toContain("sum(batt_charge_sum) batt_charge_sum");
    expect(sql).toContain("sum(n) n");
    expect(sql).toContain("SAMPLE BY 1M");
    expect(sql).not.toContain("avg(site)");
  });
  it("stays on the raw table for a same-day (<=26h) window", () => {
    const sql = flowSeriesSql(WINDOW, TZ, "dev1"); // 24h
    expect(sql).toContain("avg(site) site_w");
    expect(sql).not.toContain("power_flows_1h");
  });
  it("switches to the rollup just past the 26h threshold", () => {
    const from = "2026-06-01T06:00:00.000Z";
    const at26h: TimeWindow = { from, to: "2026-06-02T08:00:00.000Z", bucket: "day" }; // 26h
    const past26h: TimeWindow = { from, to: "2026-06-02T09:00:00.000Z", bucket: "day" }; // 27h
    expect(flowSeriesSql(at26h, TZ, null)).not.toContain("power_flows_1h");
    expect(flowSeriesSql(past26h, TZ, null)).toContain("FROM power_flows_1h");
  });
});

// The raw and rollup projections must expose the same output columns (the
// transform consumes them by name). This guards the two TS forms against drift;
// the collector's Go view definition mirrors the raw form and is verified
// against a live QuestDB separately (the integration probe run when authoring).
describe("flow projection contract (raw ↔ rollup drift guard)", () => {
  // Column aliases in a flow SELECT list (between "SELECT " and " FROM").
  const flowAliases = (sql: string): (string | undefined)[] =>
    sql
      .slice(sql.indexOf("SELECT ") + "SELECT ".length, sql.indexOf(" FROM "))
      .split(",")
      .map((part) => part.trim().split(/\s+/).pop());

  it("flowSeriesSql yields identical columns on the raw and rollup paths", () => {
    expect(flowAliases(flowSeriesSql(LONG, TZ, "dev1"))).toEqual(
      flowAliases(flowSeriesSql(WINDOW, TZ, "dev1")),
    );
  });
  it("flowTotalsSql yields identical columns on the raw and rollup paths", () => {
    expect(flowAliases(flowTotalsSql(LONG, "dev1"))).toEqual(
      flowAliases(flowTotalsSql(WINDOW, "dev1")),
    );
  });
});

describe("freshnessSql", () => {
  it("emits one max(ts) select per sentinel table, unioned", () => {
    const sql = freshnessSql(["power_usage", "circuits"]);
    expect(sql).toBe(
      "SELECT 'power_usage' tbl, max(ts) ts FROM power_usage UNION ALL SELECT 'circuits' tbl, max(ts) ts FROM circuits",
    );
  });
  it("defaults to the full sentinel set and excludes panel_bess", () => {
    const sql = freshnessSql();
    expect(sql).toContain("FROM power_usage");
    expect(sql).toContain("FROM circuits");
    expect(sql).toContain("FROM power_flows");
    expect(sql).not.toContain("panel_bess");
  });
});
