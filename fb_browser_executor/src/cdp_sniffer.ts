import fs from "node:fs";
import path from "node:path";
import type { Page, Response } from "patchright";
import type { SelectorConfig } from "./config.js";
import type { FBLiveQuoteSnap, SniffRecord } from "./types.js";

type Waiter = {
  category: SniffRecord["category"];
  predicate: (rec: SniffRecord) => boolean;
  resolve: (rec: SniffRecord) => void;
  reject: (err: Error) => void;
  timer: NodeJS.Timeout;
};

const MAX_RECORDS = 150;
const SENSITIVE_KEYS = new Set(["token", "authorization", "password", "passwd", "cookie", "secret", "session"]);

function redactObject(value: unknown, depth = 0): unknown {
  if (depth > 6 || value === null || value === undefined) return value;
  if (Array.isArray(value)) {
    return value.slice(0, 40).map((item) => redactObject(item, depth + 1));
  }
  if (typeof value === "object") {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value as Record<string, unknown>)) {
      if (SENSITIVE_KEYS.has(k.toLowerCase())) {
        out[k] = "***REDACTED***";
      } else {
        out[k] = redactObject(v, depth + 1);
      }
    }
    return out;
  }
  return value;
}

function safeParseJson(text: string): unknown {
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return text.slice(0, 400);
  }
}

export class CDPSniffer {
  private records: SniffRecord[] = [];
  private waiters: Set<Waiter> = new Set();
  private selectors: SelectorConfig;
  private verbose: boolean;
  /** 页面自己请求比赛详情时带上的登录头，供 Node 侧再查其他比赛。 */
  lastApiAuth = "";
  lastApiAuthHeader = "authorization";
  lastApiCookie = "";
  lastApiBase = "";
  private loggedDetailHeaderKeys = false;

  constructor(selectors: SelectorConfig, verbose = true) {
    this.selectors = selectors;
    this.verbose = verbose;
  }

  updateSelectors(selectors: SelectorConfig): void {
    this.selectors = selectors;
  }

  attach(page: Page): void {
    page.on("response", (resp) => {
      void this.handleResponse(resp);
    });
  }

  getRecent(limit = 50, category?: SniffRecord["category"]): SniffRecord[] {
    const filtered = category ? this.records.filter((r) => r.category === category) : this.records;
    return filtered.slice(-Math.max(1, Math.min(limit, MAX_RECORDS)));
  }

  waitFor(
    category: SniffRecord["category"],
    timeoutMs: number,
    predicate: (rec: SniffRecord) => boolean = () => true,
  ): Promise<SniffRecord> {
    return new Promise((resolve, reject) => {
      const waiter: Waiter = {
        category,
        predicate,
        resolve,
        reject,
        timer: setTimeout(() => {
          this.waiters.delete(waiter);
          reject(new Error(`timeout waiting for ${category} response (${timeoutMs}ms)`));
        }, timeoutMs),
      };
      this.waiters.add(waiter);
    });
  }

  private classifyUrl(url: string): SniffRecord["category"] | null {
    const lower = url.toLowerCase();
    const m = this.selectors.apiMatchers;
    if (m.quoteCheckPaths.some((p) => lower.includes(p.toLowerCase()))) return "quote";
    if (m.betSubmitPaths.some((p) => lower.includes(p.toLowerCase()))) return "bet";
    if (m.orderStatusPaths.some((p) => lower.includes(p.toLowerCase()))) return "order_status";
    if (m.matchDetailPaths.some((p) => lower.includes(p.toLowerCase()))) return "match_detail";
    if (lower.includes("/v1/match/getlist")) return "other";
    if (m.balancePaths.some((p) => lower.includes(p.toLowerCase()))) return "balance";
    if (lower.includes("/v1/order/") || lower.includes("/bet/") || lower.includes("order/")) return "other";
    return null;
  }

  private loggedSearch = false;

  /** 把页面自己发的下单请求原样落盘（Authorization 只留长度），用来还原协议，不进内存 records。 */
  private async captureOrderCall(resp: Response, respText: string): Promise<void> {
    try {
      const req = resp.request();
      const headers = req.allHeaders ? await req.allHeaders() : req.headers();
      const safeHeaders: Record<string, string> = {};
      for (const [k, v] of Object.entries(headers)) {
        const lk = k.toLowerCase();
        if (lk === "cookie") safeHeaders[k] = `<${String(v).length} chars>`;
        else if (/authorization|token/.test(lk)) safeHeaders[k] = `<${String(v).length} chars>`;
        else safeHeaders[k] = String(v);
      }
      const line = JSON.stringify({
        ts_ms: Date.now(),
        method: req.method(),
        url: resp.url(),
        status: resp.status(),
        request_headers: safeHeaders,
        request_body_raw: req.postData() || "",
        response_text: respText.slice(0, 6000),
      });
      const dir = path.resolve(process.cwd(), "log");
      fs.mkdirSync(dir, { recursive: true });
      fs.appendFileSync(path.join(dir, "fb_bet_capture.jsonl"), line + "\n");
      console.log(`[sniff] order call captured -> log/fb_bet_capture.jsonl ${resp.url()}`);
    } catch {
      // ignore capture failures
    }
  }

  private async handleResponse(resp: Response): Promise<void> {
    const url = resp.url();
    if (!this.loggedSearch && /queryMatch|Recommend|search/i.test(url)) {
      this.loggedSearch = true;
      const post = resp.request().postData() || "";
      console.log(`[sniff] search url=${url} body=${post.slice(0, 240)}`);
    }
    const category = this.classifyUrl(url);
    if (!category) return;

    const req = resp.request();
    if (/\/v1\//.test(url)) {
      const headerMap = req.allHeaders ? await req.allHeaders() : req.headers();
      if (category === "match_detail" && !this.loggedDetailHeaderKeys) {
        this.loggedDetailHeaderKeys = true;
        console.log(`[sniff] detail header keys=${Object.keys(headerMap).join(",")}`);
      }
      for (const [key, value] of Object.entries(headerMap)) {
        if (!value) continue;
        if (key.toLowerCase() === "cookie") this.lastApiCookie = value;
        if (/authorization|^token$|x-token|player-token/i.test(key)) {
          if (this.lastApiAuth !== value) {
            console.log(`[sniff] api auth captured header=${key} len=${value.length} url=${url.slice(0, 80)}`);
          }
          this.lastApiAuth = value;
          this.lastApiAuthHeader = key;
        }
      }
      try {
        this.lastApiBase = new URL(url).origin;
      } catch {
        // ignore malformed url
      }
    }
    const contentType = (resp.headers()["content-type"] || "").toLowerCase();
    if (contentType && !contentType.includes("json") && !contentType.includes("text")) {
      return;
    }

    let respBody: unknown;
    let respText = "";
    try {
      respText = await resp.text();
      respBody = redactObject(safeParseJson(respText));
    } catch {
      return;
    }

    if (/\/v1\/order\/(bet\/|getStakeOrderStatus|reserve\/bet)/i.test(url)) {
      void this.captureOrderCall(resp, respText);
    }

    let reqBody: unknown;
    const postData = req.postData();
    if (postData) {
      reqBody = redactObject(safeParseJson(postData));
    }

    const record: SniffRecord = {
      ts_ms: Date.now(),
      method: req.method(),
      url,
      status: resp.status(),
      category,
      request_body: reqBody,
      response_body: respBody,
    };

    this.records.push(record);
    if (this.records.length > MAX_RECORDS) {
      this.records.splice(0, this.records.length - MAX_RECORDS);
    }

    if (this.verbose && category !== "match_detail") {
      console.log(
        `[sniff:${category}] ${record.method} ${record.status} ${record.url}`,
      );
    }

    for (const waiter of Array.from(this.waiters)) {
      if (waiter.category === category && waiter.predicate(record)) {
        clearTimeout(waiter.timer);
        this.waiters.delete(waiter);
        waiter.resolve(record);
      }
    }
  }
}

/**
 * Parses FB's /v1/order/batchBetMatchMarketOfJumpLine response envelope:
 * { code: 0, success: true, data: { bms: [{ mid, ss, smin, smax, op: { ty, od } }] } }
 */
export function extractFBLiveQuote(
  rec: SniffRecord,
  marketId: number,
  selectionType: number,
): FBLiveQuoteSnap | null {
  const root = rec.response_body as Record<string, unknown> | undefined;
  if (!root || typeof root !== "object") return null;
  const data = (root.data ?? root) as Record<string, unknown> | undefined;
  if (!data || typeof data !== "object") return null;

  const list = Array.isArray(data.bms)
    ? data.bms
    : Array.isArray(data.list)
      ? data.list
      : Array.isArray(data)
        ? data
        : [];

  for (const item of list) {
    if (!item || typeof item !== "object") continue;
    const row = item as Record<string, unknown>;
    const mid = Number(row.mid ?? row.marketId ?? 0);
    const op = (row.op ?? row.option ?? {}) as Record<string, unknown>;
    const ty = Number(op.ty ?? row.optionType ?? row.selectionType ?? 0);

    if (marketId > 0 && mid > 0 && mid !== marketId) continue;
    if (selectionType > 0 && ty > 0 && ty !== selectionType) continue;

    const ss = Number(row.ss ?? row.saleStatus ?? 0);
    const odds = Number(op.od ?? row.od ?? row.odds ?? 0);
    const minStake = Number(row.smin ?? row.minStake ?? 0);
    const maxStake = Number(row.smax ?? row.maxStake ?? 0);

    if (odds > 0 || mid > 0) {
      return {
        market_id: mid,
        selection_type: ty,
        sale_status: ss,
        odds,
        min_stake: Number.isFinite(minStake) ? minStake : 0,
        max_stake: Number.isFinite(maxStake) ? maxStake : 0,
        raw_url: rec.url,
      };
    }
  }
  return null;
}

export interface ParsedBetResponse {
  status: "CONFIRMED" | "PENDING_CONFIRM" | "REJECTED_EXCHANGE" | "UNKNOWN";
  platformOrderId: string;
  acceptedOdds: number;
  acceptedStake: number;
  rejectCode: string;
  rejectReason: string;
}

/**
 * Parses FB bet placement response envelopes conservatively.
 * Unknown/ambiguous responses always default to UNKNOWN (fail-closed).
 */
export function parseFBBetSubmitResponse(
  rec: SniffRecord,
  fallbackStake: number,
  fallbackOdds: number,
): ParsedBetResponse {
  const root = rec.response_body as Record<string, unknown> | undefined;
  if (!root || typeof root !== "object") {
    return {
      status: "UNKNOWN",
      platformOrderId: "",
      acceptedOdds: 0,
      acceptedStake: 0,
      rejectCode: `HTTP_${rec.status}`,
      rejectReason: "non-JSON bet response",
    };
  }

  const code = root.code !== undefined ? Number(root.code) : NaN;
  const success = root.success;
  const msg = String(root.message ?? root.msg ?? "");

  if ((Number.isFinite(code) && code !== 0) || success === false) {
    return {
      status: "REJECTED_EXCHANGE",
      platformOrderId: "",
      acceptedOdds: 0,
      acceptedStake: 0,
      rejectCode: Number.isFinite(code) ? String(code) : `HTTP_${rec.status}`,
      rejectReason: msg || "FB API rejected bet",
    };
  }

  const data = root.data;
  const item = (Array.isArray(data) ? data[0] : data) as Record<string, unknown> | undefined;
  if (!item || typeof item !== "object") {
    return {
      status: "UNKNOWN",
      platformOrderId: "",
      acceptedOdds: 0,
      acceptedStake: 0,
      rejectCode: "EMPTY_DATA",
      rejectReason: "bet response missing data payload",
    };
  }

  const orderId = String(item.id ?? item.orderId ?? item.orderNo ?? item.ticketId ?? "").trim();
  const st = Number(item.st ?? item.orderStatus ?? item.status ?? -1);
  const ops = Array.isArray(item.ops) ? (item.ops[0] as Record<string, unknown> | undefined) : undefined;
  const acceptedOdds = Number(ops?.od ?? item.od ?? item.odds ?? item.acceptedOdds ?? fallbackOdds);
  const acceptedStake = Number(item.stAmount ?? item.stake ?? item.betAmount ?? fallbackStake);

  // FB Sports common order status codes:
  // 0=Created/Confirming, 1=Confirming(Live), 2=Rejected, 3=Canceled, 4=Confirmed, 5=Settled
  if (st === 4 || st === 5) {
    return {
      status: "CONFIRMED",
      platformOrderId: orderId,
      acceptedOdds: Number.isFinite(acceptedOdds) && acceptedOdds > 1 ? acceptedOdds : fallbackOdds,
      acceptedStake: Number.isFinite(acceptedStake) && acceptedStake > 0 ? acceptedStake : fallbackStake,
      rejectCode: "",
      rejectReason: "",
    };
  }
  if (st === 0 || st === 1) {
    return {
      status: "PENDING_CONFIRM",
      platformOrderId: orderId,
      acceptedOdds: Number.isFinite(acceptedOdds) && acceptedOdds > 1 ? acceptedOdds : fallbackOdds,
      acceptedStake: Number.isFinite(acceptedStake) && acceptedStake > 0 ? acceptedStake : fallbackStake,
      rejectCode: "",
      rejectReason: "order confirming on FB",
    };
  }
  if (st === 2 || st === 3) {
    return {
      status: "REJECTED_EXCHANGE",
      platformOrderId: orderId,
      acceptedOdds: 0,
      acceptedStake: 0,
      rejectCode: `ORDER_STATUS_${st}`,
      rejectReason: String(item.rjm ?? item.rejectReason ?? msg ?? "rejected by FB"),
    };
  }

  // If code==0 & orderId present without numeric st, treat as PENDING_CONFIRM so caller verifies instead of assuming loss
  if (orderId) {
    return {
      status: "PENDING_CONFIRM",
      platformOrderId: orderId,
      acceptedOdds: Number.isFinite(acceptedOdds) && acceptedOdds > 1 ? acceptedOdds : fallbackOdds,
      acceptedStake: Number.isFinite(acceptedStake) && acceptedStake > 0 ? acceptedStake : fallbackStake,
      rejectCode: "",
      rejectReason: "orderId received, status field uncalibrated",
    };
  }

  return {
    status: "UNKNOWN",
    platformOrderId: "",
    acceptedOdds: 0,
    acceptedStake: 0,
    rejectCode: "UNCALIBRATED",
    rejectReason: "unable to determine order status from FB response",
  };
}
