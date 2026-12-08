import http from "node:http";
import { loadAppConfig } from "./config.js";
import { FBBrowserWorker } from "./fb_worker.js";
import type { FBPlaceBetReq, FBPrewarmReq, SniffRecord } from "./types.js";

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

    if (req.method === "POST" && pathname === "/v1/fb/place-bet") {
      const body = await readJsonBody<FBPlaceBetReq>(req);
      const out = await worker.placeBet(body);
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
  await worker.start();
  server.listen(cfg.port, cfg.host, () => {
    console.log(`[fb-server] listening on http://${cfg.host}:${cfg.port}`);
    console.log(
      `[fb-server] endpoints: GET /v1/fb/health | POST /v1/fb/go-home | POST /v1/fb/prewarm | POST /v1/fb/place-bet | GET /v1/fb/sniff | POST /v1/fb/reload-selectors`,
    );
  });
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
