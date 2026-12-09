import http from "node:http";
import { loadAppConfig } from "./config.js";
import { listFBMatchIDsWithinHours, listRunningFBMatchIDs, logMysqlConfigHint, parseUpcomingHoursParam } from "./market_db.js";
import { FBBrowserWorker } from "./fb_worker.js";
import type { FBFavoriteMatchesReq, FBMarketLockReq, FBPlaceBetReq, FBPrewarmReq, FBTrioResp, SniffRecord } from "./types.js";

const cfg = loadAppConfig();
const worker = new FBBrowserWorker(cfg);

function sendJson(res: http.ServerResponse, status: number, body: unknown): void {
  const payload = JSON.stringify(body);
  res.writeHead(status, {
    "Content-Type": "application/json; charset=utf-8",
    "Content-Length": Buffer.byteLength(payload),
  });
  res.end(payload);
}

async function readJsonBody<T>(req: http.IncomingMessage): Promise<T> {
  const chunks: Buffer[] = [];
  let total = 0;
  for await (const chunk of req) {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    total += buf.length;
    if (total > 1024 * 1024) throw new Error("request body too large");
    chunks.push(buf);
  }
  const text = Buffer.concat(chunks).toString("utf-8").trim();
  if (!text) return {} as T;
  return JSON.parse(text) as T;
}

function authorized(req: http.IncomingMessage): boolean {
  if (!cfg.secret) return true;
  const header = String(req.headers["x-fb-secret"] || "").trim();
  return header === cfg.secret;
}

const server = http.createServer(async (req, res) => {
  try {
    if (!authorized(req)) {
      sendJson(res, 401, { error: "unauthorized: invalid X-FB-Secret" });
      return;
    }

    const urlObj = new URL(req.url || "/", `http://${cfg.host}:${cfg.port}`);
    const pathname = urlObj.pathname;

    if (req.method === "GET" && pathname === "/v1/fb/health") {
      sendJson(res, 200, worker.getHealth());
      return;
    }

    if (req.method === "GET" && pathname === "/v1/fb/sniff") {
      const limit = Number(urlObj.searchParams.get("limit") || "40");
      const cat = (urlObj.searchParams.get("category") || undefined) as SniffRecord["category"] | undefined;
      sendJson(res, 200, { records: worker.getSniffRecords(limit, cat) });
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/reload-selectors") {
      const selectors = worker.reloadSelectors();
      sendJson(res, 200, { ok: true, baseUrl: selectors.baseUrl });
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/go-home") {
      const out = await worker.goHome();
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/arm-trio") {
      const body = await readJsonBody<FBPrewarmReq>(req);
      const out: FBTrioResp = await worker.armTrio(body);
      if (!out.ok) {
        console.warn(`[fb-server] arm-trio failed match_id=${body.match_id}: ${out.reason ?? "unknown"}`);
      } else {
        console.log(
          `[fb-server] arm-trio ok match_id=${body.match_id} ${out.pages.map((p) => `${p.label}@${p.odds}`).join(" ")}`,
        );
      }
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/prewarm") {
      const body = await readJsonBody<FBPrewarmReq>(req);
      const out = await worker.prewarm(body);
      if (!out.ok) {
        console.warn(
          `[fb-server] prewarm failed match_id=${body.match_id} league_id=${body.league_id ?? 0}: ${out.reason ?? "unknown"}`,
        );
      } else {
        console.log(`[fb-server] prewarm ok match_id=${body.match_id} url=${out.url}`);
      }
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "GET" && pathname === "/v1/fb/upcoming-match-ids") {
      const parsed = parseUpcomingHoursParam(urlObj.searchParams.get("hours"));
      if ("error" in parsed) {
        sendJson(res, 400, { ok: false, reason: parsed.error });
        return;
      }
      try {
        const matchIds = await listFBMatchIDsWithinHours(parsed.hours);
        sendJson(res, 200, { ok: true, hours: parsed.hours, count: matchIds.length, match_ids: matchIds });
      } catch (err) {
        sendJson(res, 502, { ok: false, hours: parsed.hours, reason: String(err) });
      }
      return;
    }

    if (req.method === "GET" && pathname === "/v1/fb/favorite-ids") {
      const out = await worker.listFavoriteMatchIDs();
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/favorite-running") {
      let matchIDs: number[];
      try {
        matchIDs = await listRunningFBMatchIDs();
      } catch (err) {
        sendJson(res, 502, { ok: false, reason: String(err) });
        return;
      }
      if (!matchIDs.length) {
        sendJson(res, 409, { ok: false, match_ids: [], reason: "no running FB matches in stat_kv" });
        return;
      }
      const out = await worker.favoriteRunningMatches(matchIDs);
      for (const row of out.results) {
        console.log(
          `[fb-server] favorite-running id=${row.match_id} ok=${row.ok} on_page=${row.on_page} ${row.home ?? ""} vs ${row.away ?? ""} ${row.reason ?? ""}`,
        );
      }
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/favorite-match") {
      const body = await readJsonBody<{ match_id?: number }>(req);
      const matchID = Number(body.match_id || 0);
      if (!Number.isFinite(matchID) || matchID <= 0) {
        sendJson(res, 400, { ok: false, reason: "match_id required" });
        return;
      }
      const out = await worker.favoriteMatch(matchID);
      if (!out.ok) {
        console.warn(`[fb-server] favorite-match failed id=${matchID}: ${out.reason ?? "unknown"}`);
      } else {
        console.log(`[fb-server] favorite-match ok id=${matchID}`);
      }
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/favorite-matches") {
      const body = await readJsonBody<FBFavoriteMatchesReq>(req);
      const out = await worker.favoriteMatches(body);
      if (!out.ok) {
        console.warn(`[fb-server] favorite-matches failed: ${out.reason ?? "unknown"}`);
      } else {
        console.log(
          `[fb-server] favorite-matches ok n=${out.results.length} on_page=${out.favorites_page_count}`,
        );
      }
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/calibrate-favorites") {
      const body = await readJsonBody<{ match_ids?: number[] }>(req);
      const out = await worker.calibrateFavorites(body.match_ids);
      if (!out.ok) {
        console.warn(`[fb-server] calibrate-favorites failed: ${out.reason ?? "unknown"}`);
      } else {
        console.log(`[fb-server] calibrate-favorites ok cached=${out.cached_count}`);
      }
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/market-locked") {
      const body = await readJsonBody<FBMarketLockReq>(req);
      const out = await worker.checkMarketLocked(body);
      sendJson(res, out.ok ? 200 : 409, out);
      return;
    }

    if (req.method === "POST" && pathname === "/v1/fb/place-bet") {
      const body = await readJsonBody<FBPlaceBetReq>(req);
      // 触发只走快路径，未完成应在数秒内返回。
      const reqDeadline = Number(body.deadline_ms || 5000);
      const capMs = Math.min(15000, Math.max(4000, reqDeadline + 2500));
      let finished = false;
      const out = await Promise.race([
        worker.placeBet(body).then((resp) => {
          finished = true;
          return resp;
        }),
        new Promise((resolve) => {
          setTimeout(() => {
            if (finished) return;
            console.warn(`[fb-server] place-bet cap ${capMs}ms client=${body.client_order_id}`);
            resolve({
              client_order_id: body.client_order_id || "",
              status: "REJECTED_PRECHECK",
              platform_order_id: "",
              accepted_odds: 0,
              accepted_stake: 0,
              reject_code: "DEADLINE_EXCEEDED",
              reject_reason: "server cap: worker did not finish place-bet",
              potential_payout: 0,
              timing: {
                recv_ms: Date.now(),
                nav_done_ms: 0,
                quote_verified_ms: 0,
                submit_click_ms: 0,
                exchange_ms: 0,
                known_ms: Date.now(),
              },
            });
          }, capMs);
        }),
      ]);
      sendJson(res, 200, out);
      return;
    }

    if (req.method === "GET" && pathname.startsWith("/v1/fb/order/")) {
      const id = decodeURIComponent(pathname.slice("/v1/fb/order/".length)).trim();
      const status = worker.getOrderStatus(id);
      if (!status) {
        sendJson(res, 404, { error: "order not found", client_order_id: id });
        return;
      }
      sendJson(res, 200, status);
      return;
    }

    sendJson(res, 404, { error: "not found" });
  } catch (err) {
    sendJson(res, 500, { error: String(err) });
  }
});

async function main(): Promise<void> {
  logMysqlConfigHint();
  server.listen(cfg.port, cfg.host, () => {
    console.log(`[fb-server] listening on http://${cfg.host}:${cfg.port}`);
    console.log(
      `[fb-server] endpoints: GET /v1/fb/health | GET /v1/fb/favorite-ids | POST /v1/fb/favorite-running | POST /v1/fb/favorite-match | GET /v1/fb/upcoming-match-ids | POST /v1/fb/favorite-matches | POST /v1/fb/go-home | POST /v1/fb/calibrate-favorites | POST /v1/fb/arm-trio | POST /v1/fb/prewarm | POST /v1/fb/market-locked | POST /v1/fb/place-bet | GET /v1/fb/sniff | POST /v1/fb/reload-selectors`,
    );
  });
  await worker.start();
}

async function shutdown(sig: string): Promise<void> {
  console.log(`[fb-server] received ${sig}, shutting down...`);
  server.close();
  await worker.stop();
  process.exit(0);
}

process.on("SIGINT", () => void shutdown("SIGINT"));
process.on("SIGTERM", () => void shutdown("SIGTERM"));

main().catch((err) => {
  console.error("[fb-server] fatal:", err);
  process.exit(1);
});
