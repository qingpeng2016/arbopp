import http from "node:http";
import { loadAppConfig } from "./config.js";
import type { OpenMarketReq } from "./types.js";
import { S122Worker } from "./worker.js";

const cfg = loadAppConfig();
const worker = new S122Worker(cfg);

function send(res: http.ServerResponse, status: number, body: unknown): void {
  const payload = JSON.stringify(body);
  res.writeHead(status, {
    "Content-Type": "application/json; charset=utf-8",
    "Content-Length": Buffer.byteLength(payload),
  });
  res.end(payload);
}

async function readJSON<T>(req: http.IncomingMessage): Promise<T> {
  const chunks: Buffer[] = [];
  let total = 0;
  for await (const chunk of req) {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    total += buf.length;
    if (total > 1024 * 1024) throw new Error("request body too large");
    chunks.push(buf);
  }
  const text = Buffer.concat(chunks).toString("utf8").trim();
  if (!text) return {} as T;
  return JSON.parse(text) as T;
}

const server = http.createServer(async (req, res) => {
  try {
    const url = new URL(req.url || "/", `http://${cfg.host}:${cfg.port}`);
    if (req.method === "GET" && url.pathname === "/v1/s122/health") {
      send(res, 200, worker.health());
      return;
    }
    if (req.method === "POST" && url.pathname === "/v1/s122/resolve") {
      const line = await worker.resolve(true);
      send(res, 200, line);
      return;
    }
    if (req.method === "POST" && url.pathname === "/v1/s122/open") {
      const body = await readJSON<OpenMarketReq>(req);
      const out = await worker.openMarket(body);
      send(res, 200, out);
      return;
    }
    send(res, 404, { error: "not found" });
  } catch (err) {
    send(res, 500, { error: String(err) });
  }
});

server.listen(cfg.port, cfg.host, () => {
  console.log(`[s122] listening on http://${cfg.host}:${cfg.port}`);
  console.log("[s122] 正在打开浏览器，登录后会进入 FB体育首页，然后停在那里等指令。");
  void worker.boot();
});
