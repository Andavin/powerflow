import { readFileSync } from "node:fs";
import { isIP } from "node:net";
import mqtt from "mqtt";
import type { Circuit } from "../types";
import {
  applyMessage,
  buildSnapshot,
  emptyLiveState,
  isFlowReady,
  relayCommandTopic,
  type LiveState,
} from "./state";
import { ageExtCircuits } from "../transform";
import type { LiveSnapshot, LiveSource, MetaProvider } from "./types";

/** Host portion of an mqtt(s):// URL, or "" if it can't be parsed. */
function hostFromUrl(url: string): string {
  try {
    return new URL(url).hostname;
  } catch {
    return "";
  }
}

/**
 * True for an IPv4/IPv6 literal host (where SNI and hostname checks don't
 * apply). Uses net.isIP for correct validation — a naive regex would misclassify
 * a numeric-but-invalid hostname (e.g. "999.999.999.999") as an IP and wrongly
 * skip identity verification.
 */
function isIpLiteral(host: string): boolean {
  // URL.hostname wraps IPv6 in brackets ([::1]); net.isIP wants them stripped.
  return isIP(host.replace(/^\[|\]$/g, "")) !== 0;
}

export interface MqttSourceOptions {
  url: string; // e.g. mqtts://<panel-ip>:8883
  username?: string;
  password?: string;
  caFile?: string | null;
  rejectUnauthorized: boolean;
  clientId: string;
  topicPrefix: string;
  deviceId: string;
  /** Loads circuit metadata (id → Circuit) from QuestDB; refreshed occasionally. */
  loadMeta: MetaProvider;
  /**
   * Loads the extra circuits (loads outside SPAN, from QuestDB's ext_circuits).
   * They are not on the panel's MQTT feed, so they are polled every
   * extRefreshMs — one small LATEST ON query.
   */
  loadExt?: () => Promise<Circuit[]>;
  coalesceMs?: number;
  metaRefreshMs?: number;
  extRefreshMs?: number;
  log?: (level: "info" | "warn" | "error", msg: string, extra?: unknown) => void;
}

/**
 * Real-time source backed by the panel's MQTT feed. Subscribes only to the
 * topics the web app needs (power-flows, bess, per-circuit active_power),
 * folds them into in-memory state, and emits coalesced snapshots. Circuit
 * names come from QuestDB (looked up rarely), not the broker.
 */
export class MqttLiveSource implements LiveSource {
  private readonly opts: Required<
    Omit<MqttSourceOptions, "username" | "password" | "caFile" | "log" | "loadExt">
  > &
    Pick<MqttSourceOptions, "username" | "password" | "caFile" | "log" | "loadExt">;
  private state: LiveState = emptyLiveState();
  private meta = new Map<string, Circuit>();
  private ext: Circuit[] = [];
  private extFetchedAt = 0;
  private extInFlight = false;
  private latest: LiveSnapshot | null = null;
  private readonly listeners = new Set<(s: LiveSnapshot) => void>();
  private client: mqtt.MqttClient | null = null;
  private flushTimer: ReturnType<typeof setTimeout> | null = null;
  private dirty = false;
  private started = false;

  constructor(opts: MqttSourceOptions) {
    this.opts = { coalesceMs: 750, metaRefreshMs: 600_000, extRefreshMs: 5_000, ...opts };
  }

  ensureStarted(): void {
    if (this.started) return;
    this.started = true;

    void this.refreshMeta();
    setInterval(() => void this.refreshMeta(), this.opts.metaRefreshMs).unref?.();
    if (this.opts.loadExt) {
      void this.refreshExt();
      setInterval(() => void this.refreshExt(), this.opts.extRefreshMs).unref?.();
    }

    const ca = this.opts.caFile ? [readFileSync(this.opts.caFile)] : undefined;
    // Unique per-instance client id (stable for this process's lifetime).
    // Brokers allow one connection per client id, so a fixed id shared by two
    // instances (e.g. a deploy + a dev server) makes them kick each other in a
    // reconnect loop. The random suffix guarantees they never collide.
    const clientId = `${this.opts.clientId}-${Math.random().toString(36).slice(2, 8)}`;
    // The pinned CA always validates the chain. The cert-hostname check then
    // depends on how we reach the broker: with a DNS name we keep the default
    // identity check (a cert issued for a different host under the same CA is
    // rejected, and set the SNI name so the broker serves the right cert). Only
    // for a bare IP literal — where a hostname match is impossible — do we fall
    // back to chain-only trust.
    const host = hostFromUrl(this.opts.url);
    const byIp = isIpLiteral(host);
    const options = {
      clientId,
      username: this.opts.username,
      password: this.opts.password,
      reconnectPeriod: 5000,
      connectTimeout: 15_000,
      ca,
      rejectUnauthorized: this.opts.rejectUnauthorized,
      ...(host && !byIp ? { servername: host } : {}),
      ...(ca && byIp ? { checkServerIdentity: () => undefined } : {}),
    } as mqtt.IClientOptions;

    const client = mqtt.connect(this.opts.url, options);
    this.client = client;
    const { topicPrefix: p, deviceId: d } = this.opts;

    client.on("connect", () => {
      this.log("info", "MQTT connected", { url: this.opts.url, clientId });
      client.subscribe(
        [
          `${p}/${d}/power-flows/+`,
          `${p}/${d}/bess/+`,
          // Panel publishes circuit power hyphenated (active-power).
          `${p}/${d}/+/active-power`,
          `${p}/${d}/+/relay`,
          // Device description carries per-circuit settable flags (for control).
          `${p}/${d}/$description`,
          // Firmware r202633+ moved circuits, the BESS and the MID out of the
          // panel device and onto their own. Their $description is what carries
          // the device type and the relay settable flag, so without it every
          // breaker reads as uncontrollable and battery state never arrives.
          // Single-level wildcards only: `#` would also deliver command
          // sub-topics such as `switch/relay/set`.
          `${p}/+/$description`,
          `${p}/+/meter/active-power`,
          `${p}/+/switch/relay`,
          `${p}/+/switch/relay-controllable`,
          `${p}/+/soc/+`,
          `${p}/+/status/communication-state`,
          `${p}/+/grid/islanding-state`,
        ],
        { qos: 0 },
        (err) => err && this.log("error", "MQTT subscribe failed", err.message),
      );
    });

    client.on("message", (topic, payload) => {
      if (applyMessage(this.state, p, d, topic, payload.toString())) {
        this.dirty = true;
        this.scheduleFlush();
      }
    });

    client.on("error", (err) => this.log("error", "MQTT error", err.message));
    client.on("reconnect", () => this.log("warn", "MQTT reconnecting"));
  }

  private scheduleFlush(): void {
    if (this.flushTimer) return;
    this.flushTimer = setTimeout(() => {
      this.flushTimer = null;
      if (!this.dirty) return;
      this.dirty = false;
      if (!isFlowReady(this.state)) return;
      const now = Date.now();
      const snap = buildSnapshot(this.state, this.meta, now, ageExtCircuits(this.ext, this.extFetchedAt, now));
      this.latest = snap;
      for (const l of this.listeners) l(snap);
    }, this.opts.coalesceMs);
    this.flushTimer.unref?.();
  }

  private async refreshMeta(): Promise<void> {
    try {
      this.meta = await this.opts.loadMeta();
    } catch (err) {
      this.log("warn", "circuit metadata refresh failed", err instanceof Error ? err.message : err);
    }
  }

  private async refreshExt(): Promise<void> {
    // A slow QuestDB (the client allows 8 s, polls are every 5 s) must not
    // stack queries, or an older answer could land after a newer one.
    if (this.extInFlight) return;
    this.extInFlight = true;
    try {
      this.ext = (await this.opts.loadExt?.()) ?? [];
      this.extFetchedAt = Date.now();
    } catch (err) {
      // Keep the last good list; ageExtCircuits takes it offline once the last
      // good fetch is too old.
      this.log("warn", "extra circuits refresh failed", err instanceof Error ? err.message : err);
    } finally {
      this.extInFlight = false;
    }
    // Publish the change (or the ageing) even if the panel is quiet.
    this.dirty = true;
    this.scheduleFlush();
  }

  private log(level: "info" | "warn" | "error", msg: string, extra?: unknown): void {
    this.opts.log?.(level, msg, extra);
  }

  current(): LiveSnapshot | null {
    return this.latest;
  }

  subscribe(listener: (s: LiveSnapshot) => void): () => void {
    this.listeners.add(listener);
    return () => this.listeners.delete(listener);
  }

  /**
   * Publish a relay command to the panel via Homie's `<node>/<prop>/set` topic.
   * Guardrails (control enabled, auth, controllability) are enforced upstream in
   * the API route; this only speaks to the broker. The panel echoes the new
   * relay state on its own topic, which flows back through the normal snapshot.
   *
   * The topic depends on the firmware: r202633+ made each circuit its own
   * device with a `switch` node, so the command moved from
   * `<prefix>/<panel>/<circuit>/relay/set` to
   * `<prefix>/<circuit>/switch/relay/set`. Publishing to the old topic on new
   * firmware is silently accepted by the broker and does nothing at all, so
   * pick the form matching the device we actually learned this circuit from.
   */
  setRelay(circuitId: string, desired: "OPEN" | "CLOSED"): Promise<void> {
    const client = this.client;
    if (!client || !client.connected) {
      return Promise.reject(new Error("MQTT not connected"));
    }
    const { topicPrefix: p, deviceId: d } = this.opts;
    const topic = relayCommandTopic(this.state, p, d, circuitId);
    return new Promise((resolve, reject) => {
      client.publish(topic, desired, { qos: 1 }, (err) => {
        if (err) {
          this.log("error", "relay publish failed", { topic, err: err.message });
          reject(err);
        } else {
          this.log("info", "relay command published", { topic, desired });
          resolve();
        }
      });
    });
  }
}
