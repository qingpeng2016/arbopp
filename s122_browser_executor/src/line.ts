import fs from "node:fs";

export interface ResolvedLine {
  portal: string;
  webLine: string;
  origin: string;
  selectedAt: string;
}

const CHECK_OK = /code"\s*:\s*"ok"/;

/** 入口页把镜像列表包在 siteList 里：去掉前 18、后 32 个字符再 Base64。 */
export function decodeSiteList(raw: string): string[] {
  const trimmed = raw.trim().replace(/^['"]|['"]$/g, "");
  const cuts = [trimmed.slice(18, Math.max(18, trimmed.length - 32)), trimmed];
  for (const mid of cuts) {
    if (mid.length < 8) continue;
    const pad = "=".repeat((4 - (mid.length % 4)) % 4);
    try {
      const text = Buffer.from(mid + pad, "base64").toString("utf8");
      const parsed = JSON.parse(text) as unknown;
      if (Array.isArray(parsed) && parsed.every((x) => typeof x === "string" && x.startsWith("http"))) {
        return parsed as string[];
      }
    } catch {
      // try the next cut
    }
  }
  return [];
}

export function extractSiteList(html: string): string[] {
  const m = html.match(/siteList\s*=\s*'([^']+)'/) || html.match(/siteList\s*=\s*"([^"]+)"/);
  if (!m) return [];
  return decodeSiteList(m[1]);
}

function originOf(url: string): string {
  return new URL(url).origin;
}

async function getText(url: string, timeoutMs: number): Promise<{ url: string; body: string }> {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const resp = await fetch(url, {
      redirect: "follow",
      signal: ctrl.signal,
      headers: { "User-Agent": "Mozilla/5.0", Accept: "text/html,application/json,*/*" },
    });
    const body = await resp.text();
    return { url: resp.url || url, body };
  } finally {
    clearTimeout(timer);
  }
}

async function checkHost(pageURL: string, timeoutMs: number): Promise<boolean> {
  const check = originOf(pageURL) + "/check";
  try {
    const { body } = await getText(check, timeoutMs);
    return CHECK_OK.test(body);
  } catch {
    return false;
  }
}

function webHosts(body: string): string[] {
  try {
    const parsed = JSON.parse(body) as { data?: { webUrlList?: unknown } };
    const list = parsed.data?.webUrlList;
    if (!Array.isArray(list)) return [];
    return list.filter((x): x is string => typeof x === "string" && x.trim() !== "").map((x) => x.trim());
  } catch {
    return [];
  }
}

function asURL(hostOrURL: string): string {
  if (hostOrURL.startsWith("http://") || hostOrURL.startsWith("https://")) return hostOrURL;
  return "https://" + hostOrURL.replace(/^\/+/, "");
}

export async function resolveLine(entryURL: string, timeoutMs = 8000): Promise<ResolvedLine> {
  const seen = new Set<string>();
  const queue = [entryURL];
  let portal = "";
  const webLines: string[] = [];

  while (queue.length > 0 && seen.size < 24 && webLines.length === 0) {
    const current = queue.shift();
    if (!current || seen.has(current)) continue;
    seen.add(current);
    let page: { url: string; body: string };
    try {
      page = await getText(current, timeoutMs);
    } catch {
      continue;
    }
    const here = originOf(page.url);
    try {
      const data = await getText(here + "/aapi/cn258/data.json", timeoutMs);
      const hosts = webHosts(data.body);
      if (hosts.length > 0) {
        portal = here;
        webLines.push(...hosts);
        break;
      }
    } catch {
      // 这一跳还不是门户
    }
    for (const next of extractSiteList(page.body)) {
      if (await checkHost(next, Math.min(timeoutMs, 4000))) queue.push(next);
    }
  }
  if (webLines.length === 0) {
    throw new Error("没有走到带 webUrlList 的 122 门户");
  }

  for (const host of webLines) {
    const web = asURL(host);
    let page: { url: string; body: string };
    try {
      page = await getText(web.endsWith("/") ? web : web + "/", timeoutMs);
    } catch {
      continue;
    }
    const sites = extractSiteList(page.body);
    for (const site of sites) {
      if (!(await checkHost(site, Math.min(timeoutMs, 4000)))) continue;
      return {
        portal,
        webLine: host,
        origin: originOf(site),
        selectedAt: new Date().toISOString(),
      };
    }
  }
  throw new Error("网页线路没有解出可用源站");
}

export function readLineCache(file: string, maxAgeMs: number): ResolvedLine | null {
  try {
    const raw = fs.readFileSync(file, "utf8");
    const line = JSON.parse(raw) as ResolvedLine;
    if (!line.origin || !line.selectedAt) return null;
    if (Date.now() - Date.parse(line.selectedAt) > maxAgeMs) return null;
    return line;
  } catch {
    return null;
  }
}

export function writeLineCache(file: string, line: ResolvedLine): void {
  fs.writeFileSync(file, JSON.stringify(line, null, 2));
}
