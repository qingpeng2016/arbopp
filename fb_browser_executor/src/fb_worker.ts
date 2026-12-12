import fs from "node:fs";
import { listFBMatchIDsWithinHours } from "./market_db.js";
import type { BrowserContext, Frame, Locator, Page } from "patchright";
import { chromium } from "patchright";
import { loadSelectorConfig, type AppConfig, type SelectorConfig } from "./config.js";
import { CDPSniffer, extractFBLiveQuote, parseFBBetSubmitResponse } from "./cdp_sniffer.js";
import { ForensicsStore } from "./forensics.js";
import type {
  FBBetSlipVerify,
  FBHealthResp,
  FBLiveQuoteSnap,
  FBOrderStatusResp,
  FBPlaceBetReq,
  FBPlaceBetResp,
  FBPlaceBetTiming,
  FBCalibrateFavoritesResp,
  FBFavoriteCalibMatch,
  FBFavoriteCalibSlot,
  FBFavoriteMatchResult,
  FBFavoriteMatchesReq,
  FBFavoriteMatchesResp,
  FBMarketLockReq,
  FBMarketLockResp,
  FBPrewarmReq,
  FBTrioPage,
  FBTrioResp,
  SniffRecord,
  WorkerState,
} from "./types.js";

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

function wlog(msg: string): void {
  const line = `[fb-worker] ${msg}`;
  console.log(line);
  try {
    fs.appendFileSync("/tmp/fb-worker.log", `${Date.now()} ${line}\n`);
  } catch {
    // ignore
  }
}

function fbBoardLabel(req: { match_id: number; match_name?: string; outcome_name?: string; market_id: number; market_type: number; selection_type: number }, odds: number): string {
  const sel = req.selection_type === 1 ? "主" : req.selection_type === 2 ? "客" : req.selection_type === 3 ? "和" : `sel=${req.selection_type}`;
  const market = req.market_type === 1005 ? "胜平负" : `mty=${req.market_type}`;
  const match = (req.match_name || "").trim() || `match=${req.match_id}`;
  const outcome = (req.outcome_name || "").trim();
  const who = outcome && outcome !== sel ? `${sel} ${outcome}` : sel;
  const odd = odds > 1 ? ` @ ${odds}` : "";
  return `比赛 ${match} 盘口 ${market} ${who} market=${req.market_id}${odd}`;
}

function jitter(minMs: number, maxMs: number): number {
  return Math.floor(minMs + Math.random() * (maxMs - minMs + 1));
}

function splitMatchTeams(matchName?: string): [string, string] {
  if (!matchName) return ["", ""];
  const parts = matchName.split(/\s+vs\.?\s+/i).map((s) => s.trim()).filter(Boolean);
  if (parts.length >= 2) return [parts[0], parts[1]];
  return [matchName.trim(), ""];
}

function hasCJK(text: string): boolean {
  return /[\u4e00-\u9fff]/.test(text);
}

/** FB 页面上队名经常是 DB 全名的前缀或缩写。 */
function teamNameInText(team: string, haystack: string): boolean {
  const t = team.trim();
  if (!t || !haystack) return false;
  if (haystack.includes(t)) return true;
  const firstTok = t.split(/\s+/)[0];
  if (firstTok.length >= 3 && haystack.includes(firstTok)) return true;
  for (const part of t.split(/\s+/)) {
    if (part.length >= 4 && haystack.includes(part)) return true;
  }
  return false;
}

function leagueNamesCompatible(want: string, got: string): boolean {
  const a = want.trim();
  const b = got.trim();
  if (!a || !b) return true;
  if (b.includes(a) || a.includes(b)) return true;
  if (hasCJK(a)) {
    const chars = new Set(a.replace(/\s/g, ""));
    let overlap = 0;
    for (const ch of b) {
      if (chars.has(ch)) overlap++;
    }
    if (overlap >= 2) return true;
  }
  return false;
}

function expectedOptionKeywords(selectionType: number): string[] {
  if (selectionType === 1) return ["主", "Home", "1"];
  if (selectionType === 2) return ["客", "Away", "2"];
  if (selectionType === 3) return ["和", "平", "Draw", "X"];
  return [];
}

export class FBBrowserWorker {
  private cfg: AppConfig;
  private selectors: SelectorConfig;
  private context: BrowserContext | null = null;
  private page: Page | null = null;
  /** 真正带 user-token 的体育页。fb.vip 外壳经常没有这个 token。 */
  private apiPage: Page | null = null;
  private sniffer: CDPSniffer;
  private forensics: ForensicsStore;

  private state: WorkerState = "BOOTING";
  private busy = false;
  /** 串行化 prewarm / place-bet，避免多场比赛同时操作同一 Chrome profile。 */
  private opTail: Promise<void> = Promise.resolve();

  private runSerialized<T>(fn: () => Promise<T>): Promise<T> {
    const run = this.opTail.then(async () => {
      await this.useFocusedPage();
      return fn();
    });
    this.opTail = run.then(
      () => undefined,
      () => undefined,
    );
    return run;
  }
  private loggedIn = false;
  private accountName = "";
  private balanceText = "";
  private activeMatchId = 0;
  private lastError = "";
  private updatedAtMs = Date.now();
  private watchdogTimer: NodeJS.Timeout | null = null;

  private idempotencyMap = new Map<string, FBPlaceBetResp>();
  /** matchId -> 页面上的中文主客队名。英文队名对不上列表。 */
  private jumpTeamNames = new Map<number, [string, string]>();
  private jumpLeagueNames = new Map<number, string>();
  private jumpBeginAt = new Map<number, number>();
  /** prewarm 已点好 1X2、左侧注单就绪，触发时亚秒提交 */
  private slipPinned: { matchId: number; selection: number; atMs: number } | null = null;
  /** 同一场的三页：1=主/YES，2=客/NO，3=和。各页注单独立。 */
  private trio: { matchId: number; slots: Map<number, Page> } | null = null;
  /** arm 打开的页面。点选失败也留着，避免刚打开就被关掉。 */
  private heldPages: Page[] = [];
  private boundPages = new WeakSet<Page>();
  /** 「我的关注」校准：match_id → 独赢三格位置（viewport 中心，下单时先滚到行再点）。 */
  private favoritesCalib = new Map<number, FBFavoriteCalibMatch>();
  private favoritesCalibAtMs = 0;

  constructor(cfg: AppConfig) {
    this.cfg = cfg;
    this.selectors = loadSelectorConfig(cfg.selectorsPath);
    this.sniffer = new CDPSniffer(this.selectors, true);
    this.forensics = new ForensicsStore(cfg.forensicsDir, cfg.forensicsMaxMB, cfg.forensicsMaxDays);
  }

  reloadSelectors(): SelectorConfig {
    this.selectors = loadSelectorConfig(this.cfg.selectorsPath);
    this.sniffer.updateSelectors(this.selectors);
    void this.refreshSessionState();
    return this.selectors;
  }

  getSniffRecords(limit?: number, category?: SniffRecord["category"]): SniffRecord[] {
    return this.sniffer.getRecent(limit, category);
  }

  getOrderStatus(clientOrderId: string): FBOrderStatusResp | null {
    const rec = this.idempotencyMap.get(clientOrderId);
    if (!rec) return null;
    return {
      client_order_id: rec.client_order_id,
      platform_order_id: rec.platform_order_id,
      status: rec.status,
      accepted_odds: rec.accepted_odds,
      accepted_stake: rec.accepted_stake,
      reject_reason: rec.reject_reason,
      updated_at_ms: rec.timing.known_ms,
    };
  }

  getHealth(): FBHealthResp {
    return {
      ok: this.state === "READY" || this.state === "BUSY",
      state: this.state,
      logged_in: this.loggedIn,
      account_name: this.accountName,
      balance_text: this.balanceText,
      current_url: this.page?.url() || "",
      active_match_id: this.activeMatchId,
      match_tabs: this.context?.pages().filter((p) => !p.isClosed()).length ?? 0,
      match_tab_ids: this.activeMatchId > 0 ? [this.activeMatchId] : [],
      busy: this.busy,
      idempotency_size: this.idempotencyMap.size,
      recent_sniff_count: this.sniffer.getRecent(150).length,
      last_error: this.lastError || undefined,
      updated_at_ms: this.updatedAtMs,
    };
  }

  async start(): Promise<void> {
    this.state = "BOOTING";
    fs.mkdirSync(this.cfg.profileDir, { recursive: true });

    const launchArgs = [
      "--disable-blink-features=AutomationControlled",
      "--no-first-run",
      "--no-default-browser-check",
      "--disable-session-crashed-bubble",
      "--disable-restore-session-state",
      "--disable-features=Translate,TranslateUI",
      "--disable-translate",
    ];
    if (process.env.FB_DEBUG_PORT) {
      launchArgs.push(`--remote-debugging-port=${process.env.FB_DEBUG_PORT}`);
    }
    if (process.platform === "linux") {
      launchArgs.push("--disable-dev-shm-usage", "--disable-gpu", "--disable-gpu-compositing");
      if (process.getuid?.() === 0 || process.env.FB_NO_SANDBOX === "true") {
        launchArgs.push("--no-sandbox", "--disable-setuid-sandbox");
      }
    }

    const launchOptions: Parameters<typeof chromium.launchPersistentContext>[1] = {
      headless: this.cfg.headless,
      viewport: { width: 1440, height: 900 },
      locale: "zh-CN",
      args: launchArgs,
    };

    if (this.cfg.chromeExecutablePath) {
      launchOptions.executablePath = this.cfg.chromeExecutablePath;
    } else if (this.cfg.chromeChannel) {
      launchOptions.channel = this.cfg.chromeChannel;
    }
    if (this.cfg.proxyServer) {
      launchOptions.proxy = { server: this.cfg.proxyServer };
    }

    this.context = await chromium.launchPersistentContext(this.cfg.profileDir, launchOptions);
    this.page = this.context.pages().find((p) => !p.isClosed()) || (await this.context.newPage());
    this.context.on("page", (p) => {
      void this.bindPageRoutes(p);
    });
    await this.closeExtraPages();
    await this.bindPageRoutes(this.page);

    const startUrl = (process.env.FB_START_URL || "").trim();
    if (startUrl) {
      console.log(`[fb-worker] navigating to ${startUrl}`);
      await Promise.race([
        this.page.goto(startUrl, { waitUntil: "domcontentloaded", timeout: 30000 }).catch((err) => {
          console.warn(`[fb-worker] start url failed: ${String(err)}`);
        }),
        sleep(32000),
      ]);
      await this.page.bringToFront().catch(() => {});
    } else {
      console.log("[fb-worker] navigating to about:blank");
      await this.page.goto("about:blank").catch((err) => {
        console.warn(`[fb-worker] blank page failed: ${String(err)}`);
      });
    }
    await Promise.race([
      this.page.locator(".menu-user").first().waitFor({ state: "visible", timeout: 20000 }).catch(() => {}),
      sleep(20000),
    ]);
    await sleep(400);
    await Promise.race([this.closeExtraPages(), sleep(2000)]);
    await Promise.race([this.refreshSessionState(), sleep(2500)]);
    if (!this.loggedIn) {
      await Promise.race([
        this.page.locator(".menu-user").first().waitFor({ state: "visible", timeout: 6000 }).catch(() => {}),
        sleep(6000),
      ]);
      await Promise.race([this.refreshSessionState(), sleep(2500)]);
    }
    this.state = this.loggedIn ? "READY" : "NEED_AUTH";
    await this.logTokenStores();
    await this.page?.screenshot({ path: "/tmp/fb-now.png" }).catch(() => {});

    this.watchdogTimer = setInterval(() => {
      if (!this.busy) {
        void (async () => {
          await this.closeExtraPages();
          await this.refreshSessionState();
          const url = this.page?.url() || "";
          if (!this.loggedIn && (url.includes("leagueId=") || url.includes("matchId="))) {
            await this.goHome();
          }
        })();
      }
    }, this.cfg.watchdogIntervalMs);

    console.log(
      `[fb-worker] started | state=${this.state} logged_in=${this.loggedIn} account=${this.accountName || "N/A"} balance=${this.balanceText || "N/A"}`,
    );
  }

  async stop(): Promise<void> {
    if (this.watchdogTimer) {
      clearInterval(this.watchdogTimer);
      this.watchdogTimer = null;
    }
    if (this.context) {
      await this.context.close().catch(() => {});
      this.context = null;
      this.page = null;
    }
  }

  private async bindPageRoutes(page: Page): Promise<void> {
    if (this.boundPages.has(page)) return;
    this.boundPages.add(page);
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(15000);
    if (this.selectors.blockResourcePatterns.length > 0) {
      for (const pat of this.selectors.blockResourcePatterns) {
        await page.route(pat, (route) => route.abort()).catch(() => {});
      }
    }
    this.sniffer.attach(page);
  }

  /** 不关用户打开的标签。当前页被关掉时，改跟聚焦的那一页。 */
  private async closeExtraPages(): Promise<void> {
    await this.useFocusedPage();
  }

  private async useFocusedPage(): Promise<void> {
    if (!this.context) return;
    const pages = this.context.pages().filter((p) => !p.isClosed());
    if (pages.length === 0) {
      this.page = await this.context.newPage();
      await this.bindPageRoutes(this.page);
      return;
    }
    let focused: Page | undefined;
    for (const p of pages) {
      const has = await p.evaluate(() => document.hasFocus()).catch(() => false);
      if (has) {
        focused = p;
        break;
      }
    }
    const next = focused ?? (this.page && !this.page.isClosed() ? this.page : pages[0]);
    if (this.page !== next) {
      wlog(`follow tab ${next.url()}`);
      this.page = next;
    }
    await this.bindPageRoutes(next);
  }

  private async activateMatchTab(matchId: number, _leagueId?: number): Promise<void> {
    await this.closeExtraPages();
    this.activeMatchId = matchId;
    if (this.page && !this.page.isClosed()) {
      await this.page.bringToFront().catch(() => {});
    }
  }

  /** 回到首页，避免未登录时停在联赛深链白屏。 */
  async goHome(): Promise<{ ok: boolean; logged_in: boolean; url: string; reason?: string }> {
    if (!this.context) {
      return { ok: false, logged_in: false, url: "", reason: "browser not initialized" };
    }
    if (this.busy) {
      return { ok: false, logged_in: this.loggedIn, url: this.page?.url() || "", reason: "worker busy" };
    }
    try {
      await this.closeExtraPages();
      const page = this.page;
      if (!page) {
        return { ok: false, logged_in: false, url: "", reason: "page not initialized" };
      }
      const prevUrl = page.url();
      if (!this.isSportsSpa(prevUrl)) {
        return { ok: true, logged_in: this.loggedIn, url: prevUrl };
      }
      if (this.loggedIn && !prevUrl.includes("leagueId=") && !prevUrl.includes("matchId=")) {
        return { ok: true, logged_in: true, url: prevUrl };
      }

      this.activeMatchId = 0;
      await page.bringToFront();
      const cur = page.url();
      if (!cur.includes("#/") || cur.includes("leagueId=") || cur.includes("matchId=") || cur.includes("type=5")) {
        await page.goto(this.sportsHome(cur), { waitUntil: "domcontentloaded", timeout: 30000 });
      }
      await page.locator(".menu-user").first().waitFor({ state: "visible", timeout: 15000 }).catch(() => {});
      await sleep(500);
      await this.refreshSessionState();
      return { ok: true, logged_in: this.loggedIn, url: page.url() };
    } catch (err) {
      return { ok: false, logged_in: this.loggedIn, url: this.page?.url() || "", reason: String(err) };
    }
  }

  private async ensureHomeSession(): Promise<boolean> {
    await this.refreshSessionState();
    if (this.loggedIn) {
      return true;
    }
    const out = await this.goHome();
    return out.logged_in;
  }

  async prewarm(req: FBPrewarmReq): Promise<{ ok: boolean; url: string; reason?: string }> {
    const out = await this.armTrio(req);
    const failed = out.pages.filter((p) => !p.ok).map((p) => `${p.label}:${p.reason || "miss"}`);
    return {
      ok: out.ok,
      url: this.page?.url() || "",
      reason: out.ok ? undefined : out.reason || failed.join("; ") || "arm trio failed",
    };
  }

  async armTrio(req: FBPrewarmReq): Promise<FBTrioResp> {
    if (this.state === "BOOTING" || this.busy) {
      return {
        ok: false,
        match_id: req.match_id,
        pages: [],
        reason: this.busy ? "worker busy" : "worker booting",
      };
    }
    if (!this.context || !this.page) {
      return { ok: false, match_id: req.match_id, pages: [], reason: "page not initialized" };
    }
    return this.runSerialized(() => this.armTrioLocked(req));
  }

  private async armTrioLocked(req: FBPrewarmReq): Promise<FBTrioResp> {
    const empty = (reason: string): FBTrioResp => ({ ok: false, match_id: req.match_id, pages: [], reason });
    if (!this.context || !this.page) return empty("page not initialized");
    if (!(await this.ensureHomeSession())) return empty("NEED_AUTH");
    this.busy = true;
    const prevState = this.state;
    this.state = "BUSY";
    try {
      await this.dropTrioExtras();
      this.trio = null;
      this.heldPages = [];
      const seen = await this.pinOutcome(this.page, 0);
      const prices = seen.odds.split(",").map((s) => s.trim()).filter(Boolean);
      const labels: Array<FBTrioPage["label"]> = ["YES", "NO", "和"];
      const sides: Array<FBTrioPage["side"]> = ["主", "客", "和"];
      const pages: FBTrioPage[] = [0, 1, 2].map((i) => ({
        selection_type: i + 1,
        label: labels[i],
        side: sides[i],
        ok: Boolean(prices[i]),
        odds: prices[i] || "",
        reason: prices[i] ? undefined : seen.reason || "favorites column missing",
      }));
      this.activeMatchId = req.match_id;
      const ok = pages.every((p) => p.ok);
      wlog(`arm favorites match=${req.match_id} ${pages.map((p) => `${p.label}:${p.odds || p.reason}`).join(" ")}`);
      return { ok, match_id: req.match_id, pages, reason: ok ? undefined : "favorites page does not show one match 1x2 column" };
    } catch (err) {
      return empty(String(err));
    } finally {
      this.busy = false;
      this.state = this.loggedIn ? "READY" : prevState === "BUSY" ? "NEED_AUTH" : prevState;
      await this.closeExtraPages();
    }
  }

  private async dropTrioExtras(): Promise<void> {
    const close = new Set<Page>();
    if (this.trio) {
      for (const p of this.trio.slots.values()) close.add(p);
    }
    for (const p of this.heldPages) close.add(p);
    for (const p of close) {
      if (p !== this.page && !p.isClosed()) await p.close().catch(() => {});
    }
    this.trio = null;
    this.heldPages = [];
  }

  private parseMatchDetailJson(
    matchId: number,
    text: string,
  ): {
    home: string;
    away: string;
    league: string;
    leagueId: number;
    sportId: number;
    ms: number;
    ss: number;
    reason?: string;
  } {
    if (text.trimStart().startsWith("<")) {
      return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: "detail blocked" };
    }
    try {
      const json = JSON.parse(text) as {
        data?: {
          id?: number;
          sid?: number;
          ms?: number;
          ss?: number;
          lg?: { na?: string; id?: number };
          ts?: Array<{ na?: string }>;
        };
      };
      const data = json.data;
      if (!data || Number(data.id) !== matchId) {
        return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: "match id not found" };
      }
      const home = data.ts?.[0]?.na?.trim() || "";
      const away = data.ts?.[1]?.na?.trim() || "";
      const begin = Number((data as { bt?: number }).bt || 0);
      if (home && away) {
        this.jumpTeamNames.set(matchId, [home, away]);
        wlog(`favorite detail match=${matchId} ms=${data.ms} bt=${begin} ${home} vs ${away}`);
      }
      return {
        home,
        away,
        league: data.lg?.na?.trim() || "",
        leagueId: Number(data.lg?.id || 0),
        sportId: Number(data.sid || 1),
        ms: Number(data.ms ?? -1),
        ss: Number(data.ss ?? -1),
      };
    } catch (err) {
      return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: String(err) };
    }
  }

  private async lookupFavoriteMatchViaPage(matchId: number): Promise<{
    home: string;
    away: string;
    league: string;
    leagueId: number;
    sportId: number;
    ms: number;
    ss: number;
    reason?: string;
  }> {
    if (!this.page) {
      return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: "no page" };
    }
    const apiBase = this.sniffer.lastApiBase || "";
    const raw = await this.page
      .evaluate(async (arg: { matchId: number; apiBase: string }) => {
        let origin = arg.apiBase || "";
        if (!origin) {
          const entries = performance.getEntriesByType("resource");
          for (let i = entries.length - 1; i >= 0; i--) {
            const name = entries[i].name || "";
            if (name.indexOf("/v1/") < 0) continue;
            try {
              origin = new URL(name).origin;
              break;
            } catch {
              // ignore
            }
          }
        }
        if (!origin) return "";
        const ctrl = new AbortController();
        const timer = setTimeout(() => ctrl.abort(), 8000);
        try {
          const resp = await fetch(origin + "/v1/match/getMatchDetail", {
            method: "POST",
            credentials: "include",
            signal: ctrl.signal,
            headers: { "content-type": "application/json", accept: "application/json" },
            body: JSON.stringify({ languageType: "CMN", matchId: arg.matchId, oddsType: 1 }),
          });
          return await resp.text();
        } catch (err) {
          return JSON.stringify({ __err: String(err) });
        } finally {
          clearTimeout(timer);
        }
      }, { matchId, apiBase })
      .catch((err) => JSON.stringify({ __err: String(err) }));
    if (!raw) {
      return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: "page fetch empty" };
    }
    if (raw.startsWith("{") && raw.includes('"__err"')) {
      try {
        const j = JSON.parse(raw) as { __err?: string };
        return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: j.__err || "page fetch failed" };
      } catch {
        return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: "page fetch failed" };
      }
    }
    return this.parseMatchDetailJson(matchId, raw);
  }

  private async lookupFavoriteMatch(matchId: number): Promise<{
    home: string;
    away: string;
    league: string;
    leagueId: number;
    sportId: number;
    ms: number;
    ss: number;
    reason?: string;
  }> {
    const viaPage = await this.lookupFavoriteMatchViaPage(matchId);
    if (viaPage.home && viaPage.away) return viaPage;
    const base = this.sniffer.lastApiBase || "https://sportapi.fastball2.com";
    const ctrl = new AbortController();
    const timer = setTimeout(() => ctrl.abort(), 12_000);
    try {
      const headers: Record<string, string> = {
        "content-type": "application/json",
        accept: "application/json",
        origin: "https://www.fb.vip",
        referer: "https://www.fb.vip/",
      };
      const auth = String(this.sniffer.lastApiAuth || "").trim();
      if (auth) {
        const authKey = String(this.sniffer.lastApiAuthHeader || "authorization").toLowerCase();
        headers[authKey] = auth;
      }
      const cookie = String(this.sniffer.lastApiCookie || "").trim();
      if (cookie) headers.cookie = cookie;
      const body = JSON.stringify({ languageType: "CMN", matchId, oddsType: 1 });
      let lastErr: unknown;
      for (let attempt = 0; attempt < 2; attempt++) {
        try {
          const resp = await fetch(`${base}/v1/match/getMatchDetail`, {
            method: "POST",
            headers,
            body,
            signal: ctrl.signal,
          });
          const text = await resp.text();
          const parsed = this.parseMatchDetailJson(matchId, text);
          if (parsed.home && parsed.away) return parsed;
          const viaPage = await this.lookupFavoriteMatchViaPage(matchId);
          if (viaPage.home && viaPage.away) return viaPage;
          return parsed.reason ? parsed : viaPage;
        } catch (err) {
          lastErr = err;
          if (attempt === 0) await sleep(400);
        }
      }
      throw lastErr;
    } catch (err) {
      const viaPage = await this.lookupFavoriteMatchViaPage(matchId);
      if (viaPage.home && viaPage.away) return viaPage;
      return { home: "", away: "", league: "", leagueId: 0, sportId: 0, ms: -1, ss: -1, reason: String(err) };
    } finally {
      clearTimeout(timer);
    }
  }

  private async quote1x2FromApi(
    matchId: number,
    marketId: number | undefined,
    period: number,
    marketType: number,
    selectionType: number,
  ): Promise<{ market_id: number; sale_status: number; odds: number } | null> {
    const base = this.sniffer.lastApiBase || "https://sportapi.fastball2.com";
    try {
      const resp = await fetch(`${base}/v1/match/getMatchDetail`, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          accept: "application/json",
          origin: "https://www.fb.vip",
          referer: "https://www.fb.vip/",
        },
        body: JSON.stringify({ languageType: "CMN", matchId, oddsType: 1 }),
      });
      const text = await resp.text();
      if (text.trimStart().startsWith("<")) return null;
      const data = (JSON.parse(text) as { data?: { mg?: Array<{ mty?: number; pe?: number; mks?: Array<{ id?: number; ss?: number; op?: Array<{ ty?: number; od?: number }> }> }> } })
        .data;
      for (const mg of data?.mg || []) {
        if (mg.mty !== marketType || mg.pe !== period) continue;
        for (const mk of mg.mks || []) {
          if (marketId && Number(mk.id) !== marketId) continue;
          const op = (mk.op || []).find((o) => o.ty === selectionType);
          const odds = Number(op?.od ?? 0);
          return { market_id: Number(mk.id || marketId || 0), sale_status: Number(mk.ss ?? -1), odds };
        }
      }
    } catch {
      return null;
    }
    return null;
  }

  async checkMarketLocked(req: FBMarketLockReq): Promise<FBMarketLockResp> {
    const matchId = Number(req.match_id || 0);
    const selectionType = Number(req.selection_type || 0);
    if (!matchId || selectionType < 1 || selectionType > 3) {
      return { ok: false, match_id: matchId, selection_type: selectionType, locked: true, reason: "invalid args" };
    }
    return this.runSerialized(() => this.checkMarketLockedInner(req));
  }

  private async checkMarketLockedInner(req: FBMarketLockReq): Promise<FBMarketLockResp> {
    const matchId = Number(req.match_id || 0);
    const selectionType = Number(req.selection_type || 0);
    const period = Number(req.period || 1001);
    const marketType = Number(req.market_type || 1005);
      const teams = await this.lookupFavoriteMatch(matchId);
      const quote = await this.quote1x2FromApi(matchId, req.market_id, period, marketType, selectionType);
      const apiLocked = !quote || quote.sale_status !== 1 || quote.odds <= 0;
      let uiLocked = false;
      let uiReason = "";
      if (this.page && teams.home) {
        const ui = await this.probeUiOutcomeLock(this.page, selectionType, teams.home, teams.away);
        uiLocked = ui.locked;
        uiReason = ui.reason || "";
      }
      const locked = apiLocked || uiLocked;
      return {
        ok: true,
        match_id: matchId,
        selection_type: selectionType,
        locked,
        home: teams.home,
        away: teams.away,
        market_id: quote?.market_id || req.market_id,
        sale_status: quote?.sale_status,
        odds: quote?.odds,
        api_locked: apiLocked,
        ui_locked: uiLocked,
        reason: locked
          ? [apiLocked ? "api sale closed or no odds" : "", uiLocked ? uiReason || "ui shows lock icon" : ""].filter(Boolean).join("; ")
          : undefined,
      };
  }

  private async probeUiOutcomeLock(
    page: Page,
    selection: number,
    home: string,
    away: string,
  ): Promise<{ locked: boolean; reason?: string }> {
    const raw = String(
      await page.evaluate(`(() => {
        var sel = ${Number(selection)};
        var home = ${JSON.stringify(home)};
        var away = ${JSON.stringify(away)};
        function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
        function inSlip(el) {
          var p = el;
          for (var i = 0; i < 8 && p; i++) {
            var cls = String(p.className || "");
            if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) return true;
            p = p.parentElement;
          }
          return false;
        }
        function findAnchor() {
          var nh = norm(home), na = norm(away);
          var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row'], [class*='home-match']");
          var best = null, bestArea = 1e15;
          for (var i = 0; i < rows.length; i++) {
            var el = rows[i];
            if (!el.offsetParent || inSlip(el)) continue;
            var t = norm(el.innerText || "");
            if (t.indexOf(nh) < 0) continue;
            if (na && t.indexOf(na) < 0) continue;
            var r = el.getBoundingClientRect();
            if (r.height < 36 || r.height > 280 || r.width < 120) continue;
            var area = r.width * r.height;
            if (area < bestArea) { best = el; bestArea = area; }
          }
          return best;
        }
        function headerFor(tr) {
          var headers = [];
          var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
          var steps = 0;
          while (w.nextNode() && steps++ < 8000) {
            var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
            if (t !== "独赢") continue;
            var el = w.currentNode.parentElement;
            if (!el || !el.offsetParent || inSlip(el)) continue;
            var hr = el.getBoundingClientRect();
            if (hr.bottom > tr.top + 24) continue;
            headers.push({ bottom: hr.bottom, hc: hr.left + hr.width / 2 });
          }
          headers.sort(function (a, b) { return b.bottom - a.bottom; });
          return headers[0] || null;
        }
        function columnSlots(tr, header) {
          var slots = [];
          var ow = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
          var os = 0;
          while (ow.nextNode() && os++ < 8000) {
            var v = (ow.currentNode.nodeValue || "").trim();
            if (!/^\\d+\\.\\d{2}$/.test(v)) continue;
            var node = ow.currentNode.parentElement;
            if (!node || !node.offsetParent || inSlip(node)) continue;
            var r = node.getBoundingClientRect();
            if (r.top < tr.top - 16 || r.top > tr.top + 130) continue;
            if (Math.abs((r.left + r.width / 2) - header.hc) > 56) continue;
            slots.push({ y: r.top, kind: "odds", el: node });
          }
          var locks = document.querySelectorAll(".is-lock, i.icon-lock");
          for (var li = 0; li < locks.length; li++) {
            var lk = locks[li];
            var host = lk.closest ? lk.closest(".is-lock") : lk.parentElement;
            if (!host || !host.offsetParent || inSlip(host)) continue;
            var lr = host.getBoundingClientRect();
            if (lr.top < tr.top - 16 || lr.top > tr.top + 130) continue;
            if (Math.abs((lr.left + lr.width / 2) - header.hc) > 56) continue;
            slots.push({ y: lr.top, kind: "lock", el: host });
          }
          slots.sort(function (a, b) { return a.y - b.y; });
          var out = [];
          for (var k = 0; k < slots.length; k++) {
            var last = out[out.length - 1];
            if (last && Math.abs(last.y - slots[k].y) < 10) continue;
            out.push(slots[k]);
            if (out.length >= 3) break;
          }
          return out;
        }
        var anchor = findAnchor();
        if (!anchor) return JSON.stringify({ locked: true, reason: "match row not on favorites page" });
        var header = headerFor(anchor.getBoundingClientRect());
        if (!header) return JSON.stringify({ locked: true, reason: "1x2 column missing" });
        var col = columnSlots(anchor.getBoundingClientRect(), header);
        var slot = col[sel - 1];
        if (!slot) return JSON.stringify({ locked: true, reason: "slot missing col=" + col.length });
        if (slot.kind === "lock") return JSON.stringify({ locked: true, reason: "lock icon on slot" });
        return JSON.stringify({ locked: false });
      })()`),
    );
    try {
      return JSON.parse(raw) as { locked: boolean; reason?: string };
    } catch {
      return { locked: true, reason: raw.slice(0, 120) };
    }
  }

  private normTeam(name: string): string {
    return name.replace(/\s+/g, "").replace(/（/g, "(").replace(/）/g, ")").toLowerCase();
  }

  private teamsMatch(a: string, b: string): boolean {
    const x = this.normTeam(a);
    const y = this.normTeam(b);
    if (x.length < 2 || y.length < 2) return false;
    if (x === y) return true;
    const short = x.length < y.length ? x : y;
    const long = x.length < y.length ? y : x;
    return short.length >= 4 && long.includes(short);
  }

  private async footballChipState(): Promise<"selected" | "idle" | "miss"> {
    if (!this.page) return "miss";
    const raw = String(
      await this.page.evaluate(`(() => {
        function compact(el) { return (el.innerText || "").replace(/\\s+/g, ""); }
        function chip(el) {
          if (!el.offsetParent) return null;
          var r = el.getBoundingClientRect();
          if (r.width < 24 || r.width > 150 || r.height < 16 || r.height > 96) return null;
          if (r.top > 300 || r.left < 60) return null;
          return r;
        }
        var nodes = document.querySelectorAll("div,span,li,a,button");
        var all = [];
        var balls = [];
        for (var i = 0; i < nodes.length; i++) {
          var el = nodes[i];
          var r = chip(el);
          if (!r) continue;
          var t = compact(el);
          if (t === "全部" || /^全部\\d+\\+?$/.test(t)) all.push({ top: r.top, left: r.left });
          if (/^足球\\d*$/.test(t) && t.length <= 8) balls.push({ el: el, top: r.top, left: r.left });
        }
        if (!balls.length) return "miss";
        var target = balls[0];
        if (all.length) {
          balls.sort(function (a, b) {
            var da = Math.abs(a.top - all[0].top) + Math.abs(a.left - all[0].left);
            var db = Math.abs(b.top - all[0].top) + Math.abs(b.left - all[0].left);
            return da - db;
          });
          target = balls[0];
        }
        var cls = String(target.el.className || "") + " " + String(target.el.parentElement && target.el.parentElement.className || "");
        if (/active|selected|current|checked|\\bon\\b/.test(cls)) return "selected";
        return "idle";
      })()`),
    );
    if (raw === "selected" || raw === "idle") return raw;
    return "miss";
  }

  private async clickFootballChip(): Promise<"selected" | "clicked" | "miss"> {
    if (!this.page) return "miss";
    const state = await this.footballChipState();
    if (state !== "idle") return state;
    const clicked = await this.page.evaluate(`(() => {
        function compact(el) { return (el.innerText || "").replace(/\\s+/g, ""); }
        function chip(el) {
          if (!el.offsetParent) return null;
          var r = el.getBoundingClientRect();
          if (r.width < 24 || r.width > 150 || r.height < 16 || r.height > 96) return null;
          if (r.top > 300 || r.left < 60) return null;
          return r;
        }
        var nodes = document.querySelectorAll("div,span,li,a,button");
        var all = [];
        var balls = [];
        for (var i = 0; i < nodes.length; i++) {
          var el = nodes[i];
          var r = chip(el);
          if (!r) continue;
          var t = compact(el);
          if (t === "全部" || /^全部\\d+\\+?$/.test(t)) all.push({ top: r.top, left: r.left });
          if (/^足球\\d*$/.test(t) && t.length <= 8) balls.push({ el: el, top: r.top, left: r.left });
        }
        if (!balls.length) return false;
        if (all.length) {
          balls.sort(function (a, b) {
            var da = Math.abs(a.top - all[0].top) + Math.abs(a.left - all[0].left);
            var db = Math.abs(b.top - all[0].top) + Math.abs(b.left - all[0].left);
            return da - db;
          });
        }
        balls[0].el.click();
        return true;
      })()`);
    return clicked ? "clicked" : "miss";
  }

  /** 滚球列表上的足球分类。已经停在这个 TAB 上就不再点。 */
  private async openLiveFootballTab(): Promise<"selected" | "clicked" | "miss"> {
    if (!this.page) return "miss";
    let chip = await this.clickFootballChip();
    if (chip === "miss") {
      const nav = (await this.clickNavTab("滚球盘")) || (await this.clickNavTab("滚球"));
      wlog(`live football nav=${nav}`);
      await sleep(700);
      chip = await this.clickFootballChip();
    }
    if (chip === "miss") return "miss";
    if (chip === "clicked") {
      await this.sniffer
        .waitFor("other", 4000, (rec) => String(rec.url).includes("/v1/match/getList"))
        .catch(() => null);
    }
    await sleep(chip === "clicked" ? 300 : 200);
    await this.favoritesListScrollTo(0);
    await sleep(180);
    wlog(`live football tab=${chip}`);
    return chip;
  }

  private async ensureLiveFootballTab(): Promise<void> {
    const state = await this.footballChipState();
    if (state === "selected") return;
    await this.openLiveFootballTab();
  }

  private async scanLiveFootballBoard(): Promise<
    Array<{
      match_id: number;
      home: string;
      away: string;
      league?: string;
      on_screen: boolean;
      list_scroll_top?: number;
      slots: FBFavoriteCalibSlot[];
      reason?: string;
    }>
  > {
    if (!this.page) return [];
    const seen = new Map<
      string,
      {
        match_id: number;
        home: string;
        away: string;
        on_screen: boolean;
        list_scroll_top?: number;
        slots: FBFavoriteCalibSlot[];
      }
    >();
    let stall = 0;
    for (let step = 0; step < 24; step++) {
      const raw = String(
        await this.page.evaluate(`(() => {
          function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
          function inSlip(el) {
            var p = el;
            for (var i = 0; i < 8 && p; i++) {
              var cls = String(p.className || "");
              if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) return true;
              p = p.parentElement;
            }
            return false;
          }
          function listScrollTop() {
            var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row']");
            for (var ri = 0; ri < rows.length; ri++) {
              var p = rows[ri].parentElement;
              for (var up = 0; up < 14 && p; up++) {
                var d = p.scrollHeight - p.clientHeight;
                if (d > 48 && p.clientHeight > 80) return p.scrollTop;
                p = p.parentElement;
              }
            }
            return 0;
          }
          function cellLocked(el) {
            var p = el;
            for (var i = 0; i < 8 && p; i++) {
              if (p.classList && p.classList.contains("is-lock")) return true;
              if (p.querySelector && p.querySelector(".icon-lock")) return true;
              p = p.parentElement;
            }
            return false;
          }
          function teamLines(el) {
            var lines = String(el.innerText || "").split(/\\n/);
            var names = [];
            for (var i = 0; i < lines.length; i++) {
              var raw = lines[i].trim();
              var c = norm(raw);
              if (c.length < 2 || c.length > 28) continue;
              if (/^\\d/.test(c)) continue;
              if (/独赢|让球|大小|角球|波胆|更多|上半场|下半场|中场|完场|半场/.test(c)) continue;
              if (/^\\d+\\.\\d{2}$/.test(c) || /^\\d{1,3}:\\d{2}$/.test(c)) continue;
              names.push(raw);
              if (names.length >= 2) break;
            }
            return names;
          }
          function slotsFor(row) {
            var tr = row.getBoundingClientRect();
            var headers = [];
            var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var steps = 0;
            while (w.nextNode() && steps++ < 4000) {
              var t = norm(w.currentNode.nodeValue || "");
              if (t !== "独赢") continue;
              var el = w.currentNode.parentElement;
              if (!el || !el.offsetParent || inSlip(el)) continue;
              var hr = el.getBoundingClientRect();
              if (hr.bottom > tr.top + 24 || hr.bottom < tr.top - 520) continue;
              headers.push({ bottom: hr.bottom, hc: hr.left + hr.width / 2 });
            }
            headers.sort(function (a, b) { return b.bottom - a.bottom; });
            var header = headers[0];
            var slots = [];
            if (!header) return slots;
            var ow = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var os = 0;
            while (ow.nextNode() && os++ < 4000) {
              var v = (ow.currentNode.nodeValue || "").trim();
              if (!/^\\d+\\.\\d{2}$/.test(v)) continue;
              var node = ow.currentNode.parentElement;
              if (!node || !node.offsetParent || inSlip(node)) continue;
              var r = node.getBoundingClientRect();
              if (r.top < tr.top - 8 || r.top > tr.bottom + 8) continue;
              if (Math.abs((r.left + r.width / 2) - header.hc) > 70) continue;
              slots.push({ y: r.top, kind: cellLocked(node) ? "lock" : "odds", el: node, v: v });
            }
            slots.sort(function (a, b) { return a.y - b.y; });
            var out = [];
            for (var k = 0; k < slots.length; k++) {
              var last = out[out.length - 1];
              if (last && Math.abs(last.y - slots[k].y) < 10) continue;
              out.push(slots[k]);
              if (out.length >= 3) break;
            }
            return out;
          }
          var labels = ["YES", "NO", "和"];
          var sides = ["主", "客", "和"];
          var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row']");
          var vh = window.innerHeight || 800;
          var found = [];
          var seen = {};
          var scroll = listScrollTop();
          for (var ri = 0; ri < rows.length; ri++) {
            var el = rows[ri];
            if (!el.offsetParent || inSlip(el)) continue;
            var box = el.getBoundingClientRect();
            if (box.height < 36 || box.height > 190 || box.width < 160) continue;
            if (box.bottom < 48 || box.top > vh - 8) continue;
            var names = teamLines(el);
            if (names.length < 2) continue;
            var key = norm(names[0]) + "|" + norm(names[1]);
            if (seen[key]) continue;
            seen[key] = 1;
            var col = slotsFor(el);
            var built = [];
            for (var si = 0; si < 3; si++) {
              var pick = col[si];
              if (!pick) {
                built.push({ selection_type: si + 1, label: labels[si], side: sides[si], kind: "miss", locked: true });
                continue;
              }
              var br = pick.el.getBoundingClientRect();
              built.push({
                selection_type: si + 1,
                label: labels[si],
                side: sides[si],
                kind: pick.kind,
                locked: pick.kind === "lock",
                odds: pick.v || "",
                click_x: Math.round(br.left + br.width / 2),
                click_y: Math.round(br.top + br.height / 2),
              });
            }
            found.push({ home: names[0], away: names[1], slots: built, list_scroll_top: scroll });
          }
          return JSON.stringify(found);
        })()`),
      );
      let batch: Array<{
        home: string;
        away: string;
        slots: FBFavoriteCalibSlot[];
        list_scroll_top?: number;
      }> = [];
      try {
        batch = JSON.parse(raw);
      } catch {
        batch = [];
      }
      let added = 0;
      const vpH = Number(await this.page.evaluate(`window.innerHeight || 800`)) || 800;
      for (const row of batch) {
        const key = `${this.normTeam(row.home)}|${this.normTeam(row.away)}`;
        if (!key || seen.has(key)) continue;
        const odds = (row.slots || []).filter((s) => s.kind === "odds" && !s.locked);
        const inView = odds.length >= 3 && odds.every((s) => {
          const y = Number(s.click_y ?? 0);
          return y > 8 && y < vpH - 8;
        });
        if (!inView && odds.length > 0) continue;
        seen.set(key, {
          match_id: 0,
          home: row.home,
          away: row.away,
          on_screen: true,
          list_scroll_top: row.list_scroll_top,
          slots: row.slots || [],
        });
        added++;
      }
      if (step > 0 && added === 0) {
        stall++;
        if (stall >= 2) break;
      } else {
        stall = 0;
      }
      await this.favoritesListScrollBy(420);
      await sleep(160);
    }
    wlog(`live football rows=${seen.size}`);
    return [...seen.values()];
  }

  private listMatchesFromSniff(): Array<{ id: number; home: string; away: string }> {
    const out: Array<{ id: number; home: string; away: string }> = [];
    const seen = new Set<number>();
    const walk = (node: unknown, depth: number) => {
      if (!node || depth > 6) return;
      if (Array.isArray(node)) {
        for (const item of node) walk(item, depth + 1);
        return;
      }
      if (typeof node !== "object") return;
      const rec = node as { id?: unknown; ts?: Array<{ na?: string }>; records?: unknown; data?: unknown };
      const id = Number(rec.id || 0);
      const teams = Array.isArray(rec.ts) ? rec.ts : [];
      const home = String(teams[0]?.na || "").trim();
      const away = String(teams[1]?.na || "").trim();
      if (id > 0 && home && away && !seen.has(id)) {
        seen.add(id);
        out.push({ id, home, away });
      }
      if (rec.records) walk(rec.records, depth + 1);
      if (rec.data) walk(rec.data, depth + 1);
    };
    for (const rec of this.sniffer.getRecent(40, "other")) {
      if (!String(rec.url).includes("/v1/match/getList")) continue;
      walk(rec.response_body, 0);
    }
    return out;
  }

  private async attachLiveFootballMatchIDs(
    rows: Array<{ match_id: number; home: string; away: string }>,
    preferIDs: number[],
  ): Promise<void> {
    const claim = (id: number, home: string, away: string) => {
      const row = rows.find(
        (r) => r.match_id === 0 && this.teamsMatch(r.home, home) && this.teamsMatch(r.away, away),
      );
      if (!row || rows.some((r) => r.match_id === id)) return;
      row.match_id = id;
      this.jumpTeamNames.set(id, [row.home, row.away]);
    };
    for (const item of this.listMatchesFromSniff()) claim(item.id, item.home, item.away);
    for (const id of preferIDs) {
      if (rows.some((r) => r.match_id === id)) continue;
      const named = await this.lookupFavoriteMatch(id);
      if (named.home && named.away) claim(id, named.home, named.away);
    }
  }

  async calibrateFavorites(matchIds?: number[]): Promise<FBCalibrateFavoritesResp> {
    if (this.state === "BOOTING") {
      return { ok: false, matches: [], cached_count: 0, reason: "worker booting" };
    }
    if (!this.page) return { ok: false, matches: [], cached_count: 0, reason: "page not initialized" };
    const ids = [...new Set((matchIds || []).map((n) => Number(n)).filter((n) => n > 0))];
    return this.runSerialized(() => this.calibrateFavoritesLocked(ids));
  }

  private async calibrateFavoritesLocked(matchIds: number[]): Promise<FBCalibrateFavoritesResp> {
    if (!this.page) return { ok: false, matches: [], cached_count: 0, reason: "page not initialized" };
    if (!(await this.ensureHomeSession())) {
      return { ok: false, matches: [], cached_count: 0, reason: "NEED_AUTH" };
    }
    this.busy = true;
    const prevState = this.state;
    this.state = "BUSY";
    try {
      const opened = await this.openLiveFootballTab();
      if (opened === "miss") {
        return { ok: false, matches: [], cached_count: 0, reason: "滚球足球 TAB 没点到" };
      }
      const scanned = await this.scanLiveFootballBoard();
      await this.attachLiveFootballMatchIDs(scanned, matchIds);
      const outMatches: FBFavoriteCalibMatch[] = [];
      const prevCalib = new Map(this.favoritesCalib);
      this.favoritesCalib.clear();
      const vpH = Number(await this.page.evaluate(`window.innerHeight || 800`)) || 800;
      const slotInViewport = (s: FBFavoriteCalibSlot) => {
        const x = Number(s.click_x ?? 0);
        const y = Number(s.click_y ?? 0);
        return x > 8 && y > 8 && y < vpH - 8;
      };
      const hasUsableOdds = (slots: FBFavoriteCalibSlot[]) =>
        (slots || []).some((s) => {
          const priced = s.kind === "odds" || (typeof s.odds === "string" && /^\d+\.\d{2}$/.test(s.odds));
          return priced && !s.locked && slotInViewport(s);
        });
      const all1X2Locked = (slots: FBFavoriteCalibSlot[]) =>
        (slots || []).length >= 3 && (slots || []).every((s) => s.kind === "lock" || s.locked);

      let lockedSkipCount = 0;
      let scanFailCount = 0;
      for (const m of scanned) {
        const slots = m.slots || [];
        const named = Boolean(m.home && m.away && m.match_id > 0);
        const tradable = named && m.on_screen && hasUsableOdds(slots);
        const lockedSkip = named && !tradable && all1X2Locked(slots);
        const entry: FBFavoriteCalibMatch = {
          match_id: m.match_id,
          home: m.home,
          away: m.away,
          league: m.league,
          on_screen: tradable,
          list_scroll_top: m.list_scroll_top,
          slots,
          reason: m.reason,
        };
        if (tradable) {
          this.favoritesCalib.set(m.match_id, entry);
        } else if (lockedSkip) {
          lockedSkipCount++;
          entry.on_screen = false;
          entry.reason = "market_locked_skip";
        } else {
          scanFailCount++;
          entry.on_screen = false;
          entry.reason = [m.reason, m.match_id > 0 ? "no usable 1X2 odds coords" : "没有对上 match_id"]
            .filter(Boolean)
            .join("; ");
        }
        outMatches.push(entry);
      }
      this.favoritesCalibAtMs = Date.now();
      wlog(
        `calibrate live-football cached=${this.favoritesCalib.size} locked_skip=${lockedSkipCount} scan_fail=${scanFailCount} ids=${[...this.favoritesCalib.keys()].join(",")}`,
      );
      const got = this.favoritesCalib.size;
      let ok = true;
      let reason: string | undefined;
      if (got === 0) {
        this.favoritesCalib = prevCalib;
        ok = false;
        reason = `滚球足球扫到 ${scanned.length} 场，没有可下单坐标`;
      } else if (lockedSkipCount > 0 || scanFailCount > 0) {
        reason = `足球 ${scanned.length}: 内存 ${got}, 封盘 ${lockedSkipCount}, 未写入 ${scanFailCount}`;
      }
      return {
        ok,
        url: this.page.url(),
        matches: outMatches,
        cached_count: got,
        favorites_total: scanned.length,
        locked_skip_count: lockedSkipCount,
        reason,
      };
    } catch (err) {
      return { ok: false, matches: [], cached_count: 0, reason: String(err) };
    } finally {
      this.busy = false;
      this.state = this.loggedIn ? "READY" : prevState === "BUSY" ? "NEED_AUTH" : prevState;
    }
  }

  private async orderFavoritesRoster(
    roster: Array<{ id: number; home: string; away: string; league: string }>,
  ): Promise<Array<{ id: number; home: string; away: string; league: string }>> {
    if (!this.page || !roster.length) return roster;
    const ranked: Array<{ id: number; top: number }> = [];
    for (const row of roster) {
      const raw = String(
        await this.page.evaluate(
          `((home, away, league) => {
            function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
            function teamInText(team, hay) {
              if (!team) return true;
              var t = norm(team);
              if (hay.indexOf(t) >= 0) return true;
              if (t.length >= 3 && hay.indexOf(t.slice(0, 3)) >= 0) return true;
              return false;
            }
            var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row'], [class*='home-match']");
            var best = null, bestTop = 1e15;
            for (var i = 0; i < rows.length; i++) {
              var el = rows[i];
              if (!el.offsetParent) continue;
              var t = norm(el.innerText || "");
              if (!teamInText(home, t) || (away && !teamInText(away, t))) continue;
              var r = el.getBoundingClientRect();
              if (r.height < 28 || r.width < 80) continue;
              if (r.top < bestTop) { bestTop = r.top; best = el; }
            }
            return JSON.stringify({ top: best ? bestTop : 1e9 });
          })(${JSON.stringify(row.home)}, ${JSON.stringify(row.away)}, ${JSON.stringify(row.league)})`,
        ),
      );
      let top = 1e9;
      try {
        top = Number(JSON.parse(raw).top) || 1e9;
      } catch {
        top = 1e9;
      }
      ranked.push({ id: row.id, top });
    }
    ranked.sort((a, b) => a.top - b.top);
    const byId = new Map(roster.map((r) => [r.id, r]));
    return ranked.map((r) => byId.get(r.id)!).filter(Boolean);
  }

  private async scanAllFavoriteCalibRows(
    roster: Array<{ id: number; home: string; away: string; league: string }>,
  ): Promise<
    Array<{
      match_id: number;
      home: string;
      away: string;
      on_screen: boolean;
      list_scroll_top?: number;
      slots: FBFavoriteCalibSlot[];
      reason?: string;
    }>
  > {
    if (!this.page) return [];
    await this.setLocationHash("#/?type=-1&sportId=0");
    await sleep(350);
    await this.page
      .getByText("我的关注", { exact: true })
      .first()
      .click({ timeout: 4000 })
      .catch(() => {});
    await sleep(500);
    await this.favoritesListScrollTo(0);
    await sleep(250);
    const out: Array<{
      match_id: number;
      home: string;
      away: string;
      on_screen: boolean;
      list_scroll_top?: number;
      slots: FBFavoriteCalibSlot[];
      reason?: string;
    }> = [];
    const coordSeen = new Map<string, number>();
    const oddsSeen = new Map<string, number>();
    let scrollCursor = 0;
    await this.favoritesListScrollTo(0);
    await sleep(220);
    for (const row of roster) {
      let one = await this.scanOneFavoriteCalibRow(row.home, row.away, row.league);
      if (!one.on_screen) {
        for (let i = 0; i < 24 && scrollCursor < 24; i++) {
          await this.favoritesListScrollBy(320);
          scrollCursor++;
          await sleep(150);
          one = await this.scanOneFavoriteCalibRow(row.home, row.away, row.league);
          if (one.on_screen) break;
        }
      }
      if (!one.on_screen) {
        await this.favoritesListScrollTo(0);
        scrollCursor = 0;
        await sleep(200);
        for (let i = 0; i < 28; i++) {
          one = await this.scanOneFavoriteCalibRow(row.home, row.away, row.league);
          if (one.on_screen) break;
          await this.favoritesListScrollBy(320);
          scrollCursor++;
          await sleep(150);
        }
      }
      let onScreen = one.on_screen;
      let reason = one.reason;
      const slotSig = (m: typeof one) =>
        `${m.list_scroll_top ?? -1}|${m.slots.map((s) => `${s.click_x},${s.click_y}`).join("|")}`;
      const oddsSig = (m: typeof one) =>
        `${m.list_scroll_top ?? -1}|${m.slots.map((s) => `${s.odds || ""}@${s.click_y ?? 0}`).join(",")}`;
      if (onScreen && one.slots.length) {
        let sig = slotSig(one);
        let prev = coordSeen.get(sig);
        if (prev != null && prev !== row.id) {
          for (let ri = 0; ri < 10; ri++) {
            await this.favoritesListScrollBy(360);
            await sleep(200);
            one = await this.scanOneFavoriteCalibRow(row.home, row.away, row.league);
            if (!one.on_screen) continue;
            sig = slotSig(one);
            prev = coordSeen.get(sig);
            if (prev == null || prev === row.id) break;
          }
        }
        if (one.on_screen && one.slots.length) {
          sig = slotSig(one);
          prev = coordSeen.get(sig);
          if (prev != null && prev !== row.id) {
            onScreen = false;
            reason = `calib coords collide with match ${prev}`;
          } else {
            coordSeen.set(sig, row.id);
          }
        } else {
          onScreen = false;
          reason = reason || "calib row not found after scroll";
        }
      }
      if (onScreen && one.slots.length) {
        let fp = oddsSig(one);
        let oddsDup = oddsSeen.get(fp);
        if (oddsDup != null && oddsDup !== row.id) {
          for (let ri = 0; ri < 8; ri++) {
            await this.favoritesListScrollBy(240);
            await sleep(200);
            one = await this.scanOneFavoriteCalibRow(row.home, row.away, row.league);
            if (!one.on_screen) continue;
            fp = oddsSig(one);
            oddsDup = oddsSeen.get(fp);
            if (oddsDup == null || oddsDup === row.id) break;
          }
        }
        if (one.on_screen && one.slots.length) {
          fp = oddsSig(one);
          oddsDup = oddsSeen.get(fp);
          if (oddsDup != null && oddsDup !== row.id) {
            onScreen = false;
            reason = `calib odds fingerprint collide with match ${oddsDup}`;
          } else if (onScreen) {
            oddsSeen.set(fp, row.id);
          }
        }
      }
      out.push({
        match_id: row.id,
        home: row.home,
        away: row.away,
        on_screen: onScreen,
        list_scroll_top: one.list_scroll_top,
        slots: one.slots,
        reason,
      });
      if (onScreen) {
        await this.favoritesListScrollBy(200);
        scrollCursor++;
        await sleep(120);
      }
    }
    return out;
  }

  private async scanOneFavoriteCalibRow(
    home: string,
    away: string,
    league = "",
    retryDepth = 0,
  ): Promise<{ on_screen: boolean; list_scroll_top?: number; slots: FBFavoriteCalibSlot[]; reason?: string }> {
    if (!this.page) return { on_screen: false, slots: [], reason: "no page" };
    const raw = String(
      await this.page.evaluate(
      `((home, away, league) => {
          function norm(s) {
            return String(s || "")
              .replace(/\\s+/g, "")
              .replace(/（/g, "(")
              .replace(/）/g, ")");
          }
          function teamInText(team, hay) {
            if (!team) return true;
            var t = norm(team);
            if (t.length < 2) return false;
            if (hay.indexOf(t) >= 0) return true;
            var core = t.replace(/\\(女\\)/g, "");
            if (core.length >= 3 && hay.indexOf(core) >= 0) return true;
            for (var len = Math.min(t.length, 10); len >= 3; len--) {
              if (hay.indexOf(t.slice(0, len)) >= 0) return true;
            }
            return false;
          }
          function teamInTextStrict(team, hay) {
            if (!team) return true;
            var t = norm(team);
            if (t.length < 2) return false;
            if (hay.indexOf(t) >= 0) return true;
            var core = t.replace(/\\(女\\)/g, "");
            if (core.length >= 4 && hay.indexOf(core) >= 0) return true;
            if (t.length >= 5) {
              for (var len = Math.min(t.length, 8); len >= 5; len--) {
                if (hay.indexOf(t.slice(0, len)) >= 0) return true;
              }
            }
            return false;
          }
          function listScrollTop() {
            var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row']");
            for (var ri = 0; ri < rows.length; ri++) {
              var p = rows[ri].parentElement;
              for (var up = 0; up < 14 && p; up++) {
                var d = p.scrollHeight - p.clientHeight;
                if (d > 48 && p.clientHeight > 80) return p.scrollTop;
                p = p.parentElement;
              }
            }
            var best = null, bestDelta = 0;
            document.querySelectorAll("div").forEach(function (el) {
              var d = el.scrollHeight - el.clientHeight;
              if (d > bestDelta && d > 48) { bestDelta = d; best = el; }
            });
            return best ? best.scrollTop : 0;
          }
          function inSlip(el) {
            var p = el;
            for (var i = 0; i < 8 && p; i++) {
              var cls = String(p.className || "");
              if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) return true;
              p = p.parentElement;
            }
            return false;
          }
          function leagueInText(league, hay) {
            var ln = norm(league);
            if (!ln || ln.length < 2) return true;
            if (hay.indexOf(ln) >= 0) return true;
            for (var len = Math.min(ln.length, 8); len >= 2; len--) {
              if (hay.indexOf(ln.slice(0, len)) >= 0) return true;
            }
            return false;
          }
          function findAnchor(home, away, league) {
            var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row'], [class*='home-match']");
            var cands = [];
            var vh = window.innerHeight || 800;
            for (var ri = 0; ri < rows.length; ri++) {
              var el = rows[ri];
              if (!el.offsetParent || inSlip(el)) continue;
              var t = norm(el.innerText || "");
              if (!teamInTextStrict(home, t)) continue;
              if (away && !teamInTextStrict(away, t)) continue;
              var r = el.getBoundingClientRect();
              if (r.height < 36 || r.height > 160 || r.width < 120) continue;
              if (r.bottom < 4 || r.top > vh - 4) continue;
              cands.push({ el: el, area: r.width * r.height, t: t });
            }
            if (!cands.length) return null;
            if (league && cands.length > 1) {
              var withLeague = cands.filter(function (c) { return leagueInText(league, c.t); });
              if (withLeague.length) cands = withLeague;
            }
            cands.sort(function (a, b) { return a.area - b.area; });
            return cands[0].el;
          }
          function columnFromRowTree(teamEl) {
            var box = teamEl;
            for (var up = 0; up < 10 && box; up++) {
              var nodes = box.querySelectorAll("div, span");
              var n = nodes.length < 80 ? nodes.length : 80;
              for (var i = 0; i < n; i++) {
                var node = nodes[i];
                if (node.children.length < 1 || node.children.length > 10) continue;
                var tx = node.textContent || "";
                if (tx.length < 8 || tx.length > 96) continue;
                var nums = tx.match(/\\d+\\.\\d{2}/g);
                if (!nums || nums.length < 3) continue;
                var leaves = [];
                var lw = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
                var ls = 0;
                while (lw.nextNode() && ls++ < 24) {
                  var v = (lw.currentNode.nodeValue || "").trim();
                  if (/^\\d+\\.\\d{2}$/.test(v) && lw.currentNode.parentElement) {
                    leaves.push({ el: lw.currentNode.parentElement, v: v });
                  }
                }
                if (leaves.length >= 3) return leaves.slice(0, 3);
              }
              box = box.parentElement;
            }
            return [];
          }
          function columnWithLocks(teamEl) {
            var tr = teamEl.getBoundingClientRect();
            var headers = [];
            var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var steps = 0;
            while (w.nextNode() && steps++ < 8000) {
              var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
              if (t !== "独赢") continue;
              var el = w.currentNode.parentElement;
              if (!el || !el.offsetParent || inSlip(el)) continue;
              var hr = el.getBoundingClientRect();
              if (hr.bottom > tr.top + 24) continue;
              if (hr.bottom < tr.top - 520) continue;
              headers.push({ bottom: hr.bottom, hc: hr.left + hr.width / 2 });
            }
            headers.sort(function (a, b) { return b.bottom - a.bottom; });
            var header = headers[0];
            if (!header) return [];
            var slots = [];
            var ow = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var os = 0;
            while (ow.nextNode() && os++ < 8000) {
              var v = (ow.currentNode.nodeValue || "").trim();
              if (!/^\\d+\\.\\d{2}$/.test(v)) continue;
              var node = ow.currentNode.parentElement;
              if (!node || !node.offsetParent || inSlip(node)) continue;
              var r = node.getBoundingClientRect();
              if (r.top < tr.top - 16 || r.top > tr.top + 130) continue;
              if (Math.abs((r.left + r.width / 2) - header.hc) > 56) continue;
              slots.push({ y: r.top, kind: "odds", el: node, v: v });
            }
            var locks = document.querySelectorAll(".is-lock, i.icon-lock");
            for (var li = 0; li < locks.length; li++) {
              var lk = locks[li];
              var host = lk.closest ? lk.closest(".is-lock") : lk.parentElement;
              if (!host || !host.offsetParent || inSlip(host)) continue;
              var lr = host.getBoundingClientRect();
              if (lr.top < tr.top - 16 || lr.top > tr.top + 130) continue;
              if (Math.abs((lr.left + lr.width / 2) - header.hc) > 56) continue;
              slots.push({ y: lr.top, kind: "lock", el: host, v: "" });
            }
            slots.sort(function (a, b) { return a.y - b.y; });
            var out = [];
            for (var k = 0; k < slots.length; k++) {
              var last = out[out.length - 1];
              if (last && Math.abs(last.y - slots[k].y) < 10) continue;
              out.push(slots[k]);
              if (out.length >= 3) break;
            }
            return out;
          }
          var labels = ["YES", "NO", "和"];
          var sides = ["主", "客", "和"];
          var anchor = findAnchor(home, away, league);
          if (!anchor) {
            return JSON.stringify({ on_screen: false, slots: [], reason: "row not visible" });
          }
          anchor.scrollIntoView({ block: "center" });
          anchor = findAnchor(home, away, league) || anchor;
          var anchorHay = norm(anchor.innerText || "");
          if (!teamInTextStrict(home, anchorHay) || (away && !teamInTextStrict(away, anchorHay))) {
            return JSON.stringify({ on_screen: false, slots: [], reason: "row team verify failed" });
          }
          function cellLocked(el) {
            var p = el;
            for (var i = 0; i < 8 && p; i++) {
              if (p.classList && p.classList.contains("is-lock")) return true;
              if (p.querySelector && p.querySelector(".icon-lock")) return true;
              p = p.parentElement;
            }
            return false;
          }
          function buildSlots(anchorEl) {
            var col = columnWithLocks(anchorEl);
            var domOrder = false;
            if (col.length < 3) {
              var treeCol = columnFromRowTree(anchorEl);
              if (treeCol.length >= 3) {
                domOrder = true;
                col = treeCol.map(function (c, idx) {
                  return { y: idx, kind: cellLocked(c.el) ? "lock" : "odds", el: c.el, v: c.v };
                });
              }
            }
            var slots = [];
            for (var si = 1; si <= 3; si++) {
              var pick = domOrder ? (si === 2 ? col[2] : si === 3 ? col[1] : col[0]) : col[si - 1];
              if (!pick) {
                slots.push({ selection_type: si, label: labels[si - 1], side: sides[si - 1], kind: "miss", locked: true });
                continue;
              }
              var br = pick.el.getBoundingClientRect();
              var kind = pick.kind;
              if (pick.v && /^\\d+\\.\\d{2}$/.test(pick.v)) {
                kind = "odds";
              } else if (cellLocked(pick.el)) {
                kind = "lock";
              }
              slots.push({
                selection_type: si,
                label: labels[si - 1],
                side: sides[si - 1],
                kind: kind,
                locked: kind === "lock",
                odds: pick.v || "",
                click_x: Math.round(br.left + br.width / 2),
                click_y: Math.round(br.top + br.height / 2),
              });
            }
            return slots;
          }
          var slots = buildSlots(anchor);
          var allMiss = slots.length === 3 && slots.every(function (s) { return s.kind === "miss"; });
          if (allMiss) {
            anchor.scrollIntoView({ block: "start" });
            anchor = findAnchor(home, away, league) || anchor;
            slots = buildSlots(anchor);
          }
          if (slots.every(function (s) { return s.kind === "miss"; })) {
            anchor.scrollIntoView({ block: "end" });
            anchor = findAnchor(home, away, league) || anchor;
            slots = buildSlots(anchor);
          }
          var reason = "";
          if (slots.every(function (s) { return s.kind === "miss"; })) {
            reason = "独赢列解析失败（非关盘，多为表头距离或视口）";
          }
          return JSON.stringify({
            on_screen: true,
            slots: slots,
            reason: reason,
            list_scroll_top: listScrollTop(),
          });
        })(${JSON.stringify(home)}, ${JSON.stringify(away)}, ${JSON.stringify(league)})`,
      ),
    );
    try {
      const parsed = JSON.parse(raw) as {
        on_screen: boolean;
        list_scroll_top?: number;
        slots: FBFavoriteCalibSlot[];
        reason?: string;
      };
      const allMiss =
        parsed.on_screen &&
        parsed.slots.length === 3 &&
        parsed.slots.every((s) => s.kind === "miss");
      if (allMiss && retryDepth < 3 && this.page) {
        await sleep(350);
        const nudge = retryDepth === 0 ? -200 : retryDepth === 1 ? 140 : -100;
        await this.favoritesListScrollBy(nudge);
        await sleep(280);
        return this.scanOneFavoriteCalibRow(home, away, league, retryDepth + 1);
      }
      return parsed;
    } catch {
      return { on_screen: false, slots: [], reason: raw.slice(0, 120) };
    }
  }

  async listFavoriteMatchIDs(): Promise<{ ok: boolean; match_ids: number[]; reason?: string }> {
    if (!this.page) return { ok: false, match_ids: [], reason: "page not initialized" };
    const raw = String(
      await this.page.evaluate(`(() => {
        var data = {};
        try { data = JSON.parse(localStorage.getItem("_following_") || "{}") || {}; } catch (e) {}
        var ids = [];
        for (var k in data) {
          if (!Object.prototype.hasOwnProperty.call(data, k)) continue;
          var arr = data[k] || [];
          for (var i = 0; i < arr.length; i++) ids.push(Number(arr[i]));
        }
        return JSON.stringify(Array.from(new Set(ids)).filter(function (n) { return n > 0; }));
      })()`),
    );
    try {
      return { ok: true, match_ids: JSON.parse(raw) as number[] };
    } catch {
      return { ok: false, match_ids: [], reason: raw.slice(0, 120) };
    }
  }

  async favoriteMatch(matchId: number): Promise<FBFavoriteMatchesResp> {
    const empty = (reason: string): FBFavoriteMatchesResp => ({
      ok: false,
      results: [],
      verified_on_favorites_page: false,
      favorites_page_count: 0,
      reason,
    });
    if (this.state === "BOOTING") return empty("worker booting");
    if (!this.page) return empty("page not initialized");
    if (this.busy) return empty("worker busy");
    return this.runSerialized(() => this.favoriteMatchFastLocked(matchId));
  }

  /** 手动收藏在跑场次：点列表星标，并确认「我的关注」里看得到。localStorage 有号不算成功。 */
  async favoriteRunningMatches(matchIds: number[]): Promise<{
    ok: boolean;
    match_ids: number[];
    results: Array<{
      match_id: number;
      ok: boolean;
      on_page: boolean;
      home?: string;
      away?: string;
      reason?: string;
    }>;
  }> {
    const failed = (reason: string) => ({
      ok: false,
      match_ids: matchIds,
      results: matchIds.map((match_id) => ({ match_id, ok: false, on_page: false, reason })),
    });
    if (this.state === "BOOTING") return failed("worker booting");
    if (!this.page) return failed("page not initialized");
    return this.runSerialized(() => this.favoriteRunningMatchesLocked(matchIds));
  }

  private async favoriteRunningMatchesLocked(matchIds: number[]): Promise<{
    ok: boolean;
    match_ids: number[];
    results: Array<{
      match_id: number;
      ok: boolean;
      on_page: boolean;
      home?: string;
      away?: string;
      reason?: string;
    }>;
  }> {
    const results: Array<{
      match_id: number;
      ok: boolean;
      on_page: boolean;
      home?: string;
      away?: string;
      reason?: string;
    }> = [];
    this.busy = true;
    const prevState = this.state;
    this.state = "BUSY";
    try {
      for (const matchId of matchIds) {
        results.push(await this.favoriteOneOntoPage(matchId));
      }
      return { ok: results.every((r) => r.ok), match_ids: matchIds, results };
    } finally {
      this.busy = false;
      this.state = this.loggedIn ? "READY" : prevState === "BUSY" ? "NEED_AUTH" : prevState;
    }
  }

  private async favoriteOneOntoPage(matchId: number): Promise<{
    match_id: number;
    ok: boolean;
    on_page: boolean;
    home?: string;
    away?: string;
    reason?: string;
  }> {
    const meta = await this.lookupFavoriteMatch(matchId);
    if (!meta.home || !meta.away) {
      return { match_id: matchId, ok: false, on_page: false, reason: meta.reason || "match names not found" };
    }
    wlog(
      `favorite-running lookup match=${matchId} league=${meta.leagueId} ms=${meta.ms} ${meta.home} vs ${meta.away}`,
    );
    const seen = async () => this.favoritesPageShows(meta.home, meta.away);
    if (meta.ms === 0) {
      if (await seen()) {
        return { match_id: matchId, ok: true, on_page: true, home: meta.home, away: meta.away };
      }
      if ((await this.clickStarViaSearch(matchId, meta.home, meta.away)) && (await seen())) {
        wlog(`favorite-running starred match=${matchId} ${meta.home} vs ${meta.away}`);
        return { match_id: matchId, ok: true, on_page: true, home: meta.home, away: meta.away };
      }
      wlog(`favorite-running ended match=${matchId} not on FB list ${meta.home} vs ${meta.away}`);
      return {
        match_id: matchId,
        ok: false,
        on_page: false,
        home: meta.home,
        away: meta.away,
        reason: "比赛已结束，FB 当前列表没有这场",
      };
    }
    if (await seen()) {
      wlog(`favorite-running on page match=${matchId} ${meta.home} vs ${meta.away}`);
      return { match_id: matchId, ok: true, on_page: true, home: meta.home, away: meta.away };
    }
    const clicked = await this.clickStarForMatch(matchId, meta, true);
    if (await seen()) {
      wlog(`favorite-running starred match=${matchId} ${meta.home} vs ${meta.away}`);
      return { match_id: matchId, ok: true, on_page: true, home: meta.home, away: meta.away };
    }
    if (!clicked) await this.clickStarForMatch(matchId, meta, true);
    const onPage = await seen();
    wlog(`favorite-running retry match=${matchId} on_page=${onPage} ${meta.home} vs ${meta.away}`);
    return {
      match_id: matchId,
      ok: onPage,
      on_page: onPage,
      home: meta.home,
      away: meta.away,
      reason: onPage ? undefined : "not on 我的关注",
    };
  }

  private nameNeedles(name: string): string[] {
    const extra: Record<string, string[]> = {
      奥迪萨: ["奥里萨", "奥迪沙"],
      高阿: ["果阿", "果阿FC"],
    };
    const out = [name.trim()];
    for (const alt of extra[name.trim()] || []) out.push(alt);
    return out.filter((s) => s.length > 0);
  }

  private async clickStarForMatch(
    matchId: number,
    meta: { home: string; away: string; leagueId: number },
    _force: boolean,
  ): Promise<boolean> {
    const hashes = ["#/?type=-1&sportId=1", "#/?type=-1&sportId=0"];
    if (meta.leagueId > 0) {
      hashes.push(`#/?sportId=1&type=-1&leagueId=${meta.leagueId}&matchId=${matchId}`);
      hashes.push(`#/?sportId=1&type=1&leagueId=${meta.leagueId}&matchId=${matchId}`);
    }
    hashes.push("#/?sportId=1&type=1");
    for (const hash of hashes) {
      if (await this.scrollListAndStar(hash, matchId, meta.home, meta.away)) return true;
    }
    return this.clickStarViaSearch(matchId, meta.home, meta.away);
  }

  /** 滚真实列表容器，点这场队名旁边的星。不点页面上第一颗星（那是联赛收藏）。 */
  private async scrollListAndStar(hash: string, matchId: number, home: string, away: string): Promise<boolean> {
    if (!this.page) return false;
    await this.setLocationHash(hash);
    await sleep(700);
    await this.favoritesListScrollTo(0);
    let last = -1;
    let stuck = 0;
    for (let step = 0; step < 40; step++) {
      if (await this.clickStarNearTeamText(home, away)) {
        wlog(`favorite star list match=${matchId} step=${step} ${home} vs ${away} hash=${hash}`);
        return true;
      }
      const top = await this.favoritesListScrollBy(480);
      if (top === last) {
        await this.page.mouse.wheel(0, 720);
        stuck++;
        if (stuck > 18) break;
      } else {
        stuck = 0;
        last = top;
      }
      await sleep(120);
    }
    const sample = String(
      await this.page
        .evaluate(`(() => {
          var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row']");
          var names = [];
          for (var i = 0; i < rows.length && names.length < 6; i++) {
            var t = (rows[i].innerText || "").replace(/\\s+/g, " ").trim().slice(0, 50);
            if (t) names.push(t);
          }
          return names.join(" || ");
        })()`)
        .catch(() => ""),
    );
    wlog(`favorite list miss match=${matchId} hash=${hash} top=${last} sample=${sample.slice(0, 220)}`);
    return false;
  }

  private async clickStarNearTeamText(home: string, away: string): Promise<boolean> {
    if (!this.page) return false;
    const homes = this.nameNeedles(home);
    const aways = this.nameNeedles(away);
    const clicked = await this.page.evaluate(
      `(() => {
        var homes = ${JSON.stringify(homes)};
        var aways = ${JSON.stringify(aways)};
        function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
        function textHas(hay, names) {
          for (var i = 0; i < names.length; i++) {
            if (names[i] && hay.indexOf(norm(names[i])) >= 0) return true;
          }
          return false;
        }
        var walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        var seen = [];
        while (walker.nextNode()) {
          var raw = norm(walker.currentNode.nodeValue || "");
          if (!textHas(raw, homes) && !textHas(raw, aways)) continue;
          var el = walker.currentNode.parentElement;
          for (var up = 0; up < 9 && el; up++) {
            var hay = norm(el.innerText || "");
            if (hay.length > 900) { el = el.parentElement; continue; }
            if (!textHas(hay, homes)) { el = el.parentElement; continue; }
            if (aways.length && !textHas(hay, aways) && hay.length > 40) { el = el.parentElement; continue; }
            var star = el.querySelector(".icon-collect, .match-follow");
            if (!star) { el = el.parentElement; continue; }
            var cls = String(star.className || "");
            if (cls.indexOf("league-collect") >= 0) { el = el.parentElement; continue; }
            var key = homes.join(",") + "@" + hay.slice(0, 40);
            if (seen.indexOf(key) >= 0) { el = el.parentElement; continue; }
            seen.push(key);
            star.click();
            return true;
          }
        }
        return false;
      })()`,
    );
    return clicked === true;
  }

  private async clickStarViaSearch(matchId: number, home: string, away: string): Promise<boolean> {
    if (!this.page) return false;
    const queries = this.nameNeedles(home).slice(0, 2);
    for (const query of queries) {
      await this.dismissBlockingOverlays();
      const trigger = await this.firstVisible(this.selectors.selectors.searchTrigger || [".menu-search-bar"], 800);
      if (trigger) {
        await trigger.click({ delay: 20 }).catch(() => {});
        await sleep(250);
      }
      const input = await this.firstVisible(this.selectors.selectors.searchInput, 1500);
      if (!input) {
        wlog(`favorite search no input match=${matchId}`);
        return false;
      }
      try {
        await input.click({ timeout: 2500 });
      } catch {
        continue;
      }
      const filled = await input
        .evaluate((el, q) => {
          const node = el as HTMLInputElement;
          node.focus();
          node.value = q;
          node.dispatchEvent(new Event("input", { bubbles: true }));
          node.dispatchEvent(new Event("change", { bubbles: true }));
          return node.value || "";
        }, query)
        .catch(() => "");
      await this.page.keyboard.press("Enter").catch(() => {});
      await sleep(1400);
      wlog(`favorite search typed match=${matchId} q=${query} value=${filled}`);
      if (await this.clickStarNearTeamText(home, away)) {
        wlog(`favorite star search match=${matchId} q=${query} ${home} vs ${away}`);
        return true;
      }
      const item = this.page
        .locator(".search-content li, .search-content [class*='item'], .search-content [class*='match']")
        .filter({ hasText: query.slice(0, 2) })
        .first();
      if (await item.isVisible({ timeout: 1200 }).catch(() => false)) {
        await item.click({ timeout: 5000 }).catch(() => {});
        await sleep(900);
        if (await this.clickStarNearTeamText(home, away)) {
          wlog(`favorite star after search open match=${matchId} q=${query}`);
          return true;
        }
      }
      const sample = await this.page
        .locator(".search-content")
        .innerText()
        .catch(() => "");
      wlog(`favorite search miss match=${matchId} q=${query} sample=${sample.replace(/\s+/g, " ").slice(0, 180)}`);
    }
    return false;
  }

  private async favoritesPageShows(home: string, away: string): Promise<boolean> {
    await this.refreshMatchFollowingUI();
    await this.openFavoritesTab();
    const out = await this.verifyMatchesOnFavoritesPage([{ id: 0, home, away }]);
    return out.found_count > 0;
  }

  /** 心跳补收藏：只写 storage / Vuex，不切早盘、滚球、联赛页，避免挡住下单。 */
  private async favoriteMatchFastLocked(matchId: number): Promise<FBFavoriteMatchesResp> {
    const empty = (reason: string): FBFavoriteMatchesResp => ({
      ok: false,
      results: [],
      verified_on_favorites_page: false,
      favorites_page_count: 0,
      reason,
    });
    if (!this.page) return empty("page not initialized");
    if (this.busy) return empty("worker busy");
    await this.refreshSessionState();
    if (!this.loggedIn) return empty("NEED_AUTH");
    const meta = await this.lookupFavoriteMatch(matchId);
    if (!meta.home || !meta.away) return empty(meta.reason || "match names not found");
    const sportId = meta.sportId > 0 ? meta.sportId : 1;
    const alreadyLs = await this.isMatchInFollowingStorage(sportId, matchId);
    const alreadyStore = await this.isMatchInStoreFollowing(sportId, matchId);
    if (alreadyLs || alreadyStore) {
      await this.mergeFollowingStorage(sportId, [matchId]);
      wlog(`favorite fast skip match=${matchId} already following`);
      return {
        ok: true,
        results: [{ match_id: matchId, home: meta.home, away: meta.away, ok: true, already_in_storage: true }],
        verified_on_favorites_page: false,
        favorites_page_count: 0,
      };
    }
    await this.mergeFollowingStorage(sportId, [matchId]);
    const store = await this.addMatchFollowingViaStore(sportId, matchId);
    const inLs = await this.isMatchInFollowingStorage(sportId, matchId);
    const ok = store.updated || store.already;
    wlog(`favorite fast match=${matchId} ok=${ok} store=${store.updated} ls=${inLs}`);
    return {
      ok,
      results: [
        {
          match_id: matchId,
          home: meta.home,
          away: meta.away,
          league: meta.league,
          ok,
          already_in_storage: inLs || store.already,
          storage_updated: inLs,
          store_updated: store.updated,
          reason: ok ? undefined : store.reason || "store follow update failed",
        },
      ],
      verified_on_favorites_page: false,
      favorites_page_count: 0,
      reason: ok ? undefined : store.reason || "store follow update failed",
    };
  }

  async favoriteMatches(req: FBFavoriteMatchesReq): Promise<FBFavoriteMatchesResp> {
    if (this.state === "BOOTING") {
      return { ok: false, results: [], verified_on_favorites_page: false, favorites_page_count: 0, reason: "worker booting" };
    }
    if (!this.page) {
      return { ok: false, results: [], verified_on_favorites_page: false, favorites_page_count: 0, reason: "page not initialized" };
    }
    return this.runSerialized(() => this.favoriteMatchesLocked(req));
  }

  private async favoriteMatchesLocked(req: FBFavoriteMatchesReq): Promise<FBFavoriteMatchesResp> {
    if (!this.page) {
      return { ok: false, results: [], verified_on_favorites_page: false, favorites_page_count: 0, reason: "page not initialized" };
    }
    if (!(await this.ensureHomeSession())) {
      return { ok: false, results: [], verified_on_favorites_page: false, favorites_page_count: 0, reason: "NEED_AUTH" };
    }
    let ids = [...new Set((req.match_ids || []).map((n) => Number(n)).filter((n) => n > 0))];
    let fromDb = false;
    if (!ids.length && req.hours && Number(req.hours) > 0) {
      try {
        ids = await listFBMatchIDsWithinHours(Number(req.hours));
        fromDb = true;
      } catch (err) {
        return {
          ok: false,
          results: [],
          verified_on_favorites_page: false,
          favorites_page_count: 0,
          reason: String(err),
        };
      }
    }
    if (!ids.length) {
      return {
        ok: false,
        results: [],
        verified_on_favorites_page: false,
        favorites_page_count: 0,
        db_match_count: fromDb ? 0 : undefined,
        resolved_match_ids: fromDb ? [] : undefined,
        reason: fromDb ? "no FB matches in DB for time window" : "match_ids or hours required",
      };
    }
    const resolvedIds = [...ids];
    const verify = req.verify !== false;
    this.busy = true;
    const prevState = this.state;
    this.state = "BUSY";
    const results: FBFavoriteMatchResult[] = [];
    try {
      for (const matchId of ids) {
        results.push(await this.ensureMatchFavorited(matchId));
      }
      const sportBuckets = new Map<number, number[]>();
      for (const r of results) {
        if (!r.home || !r.away) continue;
        const sid = r.sport_id && r.sport_id > 0 ? r.sport_id : 1;
        const arr = sportBuckets.get(sid) || [];
        arr.push(r.match_id);
        sportBuckets.set(sid, arr);
      }
      for (const [sid, mids] of sportBuckets) {
        await this.mergeFollowingStorage(sid, mids);
      }
      for (const r of results) {
        if (!r.home) continue;
        const sid = r.sport_id && r.sport_id > 0 ? r.sport_id : 1;
        const inLs = await this.isMatchInFollowingStorage(sid, r.match_id);
        r.already_in_storage = inLs;
        r.storage_updated = inLs;
        if (inLs || r.starred_on_list || r.store_updated) r.ok = true;
      }
      const lsSnap = String(
        await this.page?.evaluate(`localStorage.getItem("_following_") || ""`).catch(() => ""),
      );
      wlog(`favorite-matches following ls=${lsSnap.slice(0, 200)}`);
      let verifiedOnPage = false;
      let pageCount = 0;
      if (verify) {
        for (const [sid, mids] of sportBuckets) await this.mergeFollowingStorage(sid, mids);
        await this.refreshMatchFollowingUI();
        await this.openFavoritesTab();
        const roster = results
          .filter((r) => r.home && r.away)
          .map((r) => ({ id: r.match_id, home: r.home!, away: r.away! }));
        const verifyOut = await this.verifyMatchesOnFavoritesPage(roster);
        pageCount = verifyOut.found_count;
        verifiedOnPage = verifyOut.found_count === roster.length && roster.length > 0;
        for (const r of results) {
          const hit = verifyOut.by_id.get(r.match_id);
          if (hit) {
            r.on_favorites_page = hit.on_screen;
            if (!hit.on_screen && r.ok) {
              r.ok = false;
              r.reason = hit.reason || "not visible on favorites page";
            }
          }
        }
      } else {
        verifiedOnPage = results.every((r) => r.ok);
      }
      for (const [sid, mids] of sportBuckets) await this.mergeFollowingStorage(sid, mids);
      const ok = results.every((r) => r.ok) && (!verify || verifiedOnPage);
      wlog(
        `favorite-matches done ok=${ok} n=${results.length} on_page=${pageCount} ids=${results.map((r) => r.match_id).join(",")}`,
      );
      return {
        ok,
        results,
        verified_on_favorites_page: verifiedOnPage,
        favorites_page_count: pageCount,
        db_match_count: fromDb ? resolvedIds.length : undefined,
        resolved_match_ids: fromDb ? resolvedIds : undefined,
        reason: ok ? undefined : "some matches not favorited or not on favorites page",
      };
    } catch (err) {
      return {
        ok: false,
        results,
        verified_on_favorites_page: false,
        favorites_page_count: 0,
        db_match_count: fromDb ? resolvedIds.length : undefined,
        resolved_match_ids: fromDb ? resolvedIds : undefined,
        reason: String(err),
      };
    } finally {
      this.busy = false;
      this.state = this.loggedIn ? "READY" : prevState === "BUSY" ? "NEED_AUTH" : prevState;
    }
  }

  private async ensureMatchFavorited(matchId: number): Promise<FBFavoriteMatchResult> {
    const meta = await this.lookupFavoriteMatch(matchId);
    const base: FBFavoriteMatchResult = {
      match_id: matchId,
      home: meta.home,
      away: meta.away,
      league: meta.league,
      sport_id: meta.sportId,
      league_id: meta.leagueId,
      ok: false,
    };
    if (!meta.home || !meta.away) {
      return { ...base, reason: meta.reason || "match names not found" };
    }
    const sportId = meta.sportId > 0 ? meta.sportId : 1;
    // 已在关注里则绝不点星（FB 星标是 toggle，重复点会取消收藏）
    const alreadyLs = await this.isMatchInFollowingStorage(sportId, matchId);
    const alreadyStore = await this.isMatchInStoreFollowing(sportId, matchId);
    if (alreadyLs || alreadyStore) {
      await this.mergeFollowingStorage(sportId, [matchId]);
      wlog(`favorite skip star match=${matchId} already following ls=${alreadyLs} store=${alreadyStore}`);
      return {
        ...base,
        ok: true,
        already_in_storage: true,
        storage_updated: true,
        store_updated: false,
        starred_on_list: false,
      };
    }
    // 盘前/早盘优先：联赛 deep link（selectors type=1）→ 早盘列表滚动 → 滚球列表 → 再联赛
    let starred = false;
    if (meta.leagueId > 0) {
      starred = await this.tryClickFollowStarOnLeagueList(matchId, meta.leagueId, meta.home, meta.away);
    }
    if (!starred) {
      starred = await this.tryClickFollowStarOnEarlyList(matchId, meta.home, meta.away);
    }
    if (!starred) {
      starred = await this.tryClickFollowStarOnLiveList(matchId, meta.home, meta.away);
    }
    if (!starred && meta.leagueId > 0) {
      await this.clickEarlyMarketTab().catch(() => {});
      starred = await this.tryClickFollowStarOnLeagueList(matchId, meta.leagueId, meta.home, meta.away);
    }
    await this.mergeFollowingStorage(sportId, [matchId]);
    const store = await this.addMatchFollowingViaStore(sportId, matchId);
    const inLs = await this.isMatchInFollowingStorage(sportId, matchId);
    const ok = starred || store.updated || store.already || inLs;
    let reason: string | undefined;
    if (!ok) {
      const parts = ["could not favorite on list (star)"];
      if (!store.updated && !store.already && store.reason) parts.push(`store: ${store.reason}`);
      if (!inLs) parts.push("not in _following_ storage");
      reason = parts.join("; ");
    }
    return {
      ...base,
      ok,
      already_in_storage: inLs || store.already,
      storage_updated: inLs,
      store_updated: store.updated,
      starred_on_list: starred,
      reason,
    };
  }

  /** 让「我的关注」列表从 Vuex + storage 重新拉取，仅写 localStorage 时页面常为 0 条。 */
  private async refreshMatchFollowingUI(): Promise<void> {
    if (!this.page) return;
    await this.page.evaluate(`(() => {
      return new Promise(function (resolve) {
        function getStore() {
          var nodes = document.querySelectorAll("*");
          for (var i = 0; i < nodes.length; i++) {
            var vm = nodes[i].__vue__;
            while (vm) {
              if (vm.$store) return vm.$store;
              vm = vm.$parent;
            }
          }
          return null;
        }
        var store = getStore();
        if (!store) {
          resolve("no_store");
          return;
        }
        var keys = Object.keys(store._actions || {});
        var pending = 0;
        var done = false;
        function finish() {
          if (done) return;
          done = true;
          resolve("ok");
        }
        function tick() {
          if (pending <= 0) finish();
        }
        for (var i = 0; i < keys.length; i++) {
          var k = keys[i];
          if (k.indexOf("FetchStorageMatchFollowing") < 0 && k.indexOf("FetchMatchFollowing") < 0) continue;
          if (k.indexOf("League") >= 0) continue;
          pending++;
          store
            .dispatch(k)
            .catch(function () {})
            .finally(function () {
              pending--;
              tick();
            });
        }
        setTimeout(finish, pending > 0 ? 900 : 200);
      });
    })`);
    await sleep(400);
  }

  private async isMatchInFollowingStorage(sportId: number, matchId: number): Promise<boolean> {
    if (!this.page) return false;
    const raw = String(
      await this.page.evaluate(`((arg) => {
        var data = {};
        try { data = JSON.parse(localStorage.getItem("_following_") || "{}") || {}; } catch (e) { data = {}; }
        var list = (data[String(arg.sportId)] || []).map(Number);
        return JSON.stringify(list.indexOf(Number(arg.matchId)) >= 0);
      })(${JSON.stringify({ sportId, matchId })})`),
    );
    return raw.includes("true");
  }

  private async isMatchInStoreFollowing(sportId: number, matchId: number): Promise<boolean> {
    if (!this.page) return false;
    const raw = String(
      await this.page.evaluate(`((arg) => {
        function getStore() {
          var nodes = document.querySelectorAll("*");
          for (var i = 0; i < nodes.length; i++) {
            var vm = nodes[i].__vue__;
            while (vm) {
              if (vm.$store) return vm.$store;
              vm = vm.$parent;
            }
          }
          return null;
        }
        var store = getStore();
        if (!store) return "false";
        var mod = store.state.matches || store.state.follow || store.state.following || {};
        var following = mod.following || mod;
        var list = following && following[arg.sportId] ? following[arg.sportId].map(Number) : [];
        return JSON.stringify(list.indexOf(Number(arg.matchId)) >= 0);
      })(${JSON.stringify({ sportId, matchId })})`),
    );
    return raw.includes("true");
  }

  private async mergeFollowingStorage(sportId: number, matchIds: number[]): Promise<void> {
    if (!this.page || !matchIds.length) return;
    await this.page.evaluate(`((arg) => {
      var data = {};
      try { data = JSON.parse(localStorage.getItem("_following_") || "{}") || {}; } catch (e) { data = {}; }
      var sid = String(arg.sportId);
      var set = {};
      (data[sid] || []).forEach(function (n) { set[Number(n)] = true; });
      (arg.matchIds || []).forEach(function (n) { if (Number(n) > 0) set[Number(n)] = true; });
      data[sid] = Object.keys(set).map(Number);
      localStorage.setItem("_following_", JSON.stringify(data));
    })(${JSON.stringify({ sportId, matchIds })})`);
  }

  private async addMatchFollowingViaStore(
    sportId: number,
    matchId: number,
  ): Promise<{ already: boolean; updated: boolean; reason?: string }> {
    if (!this.page) return { already: false, updated: false, reason: "no page" };
    const raw = String(
      await this.page.evaluate(`((arg) => {
        return new Promise(function(resolve) {
          var sportId = Number(arg.sportId), matchId = Number(arg.matchId);
          function getStore() {
            var nodes = document.querySelectorAll("*");
            for (var i = 0; i < nodes.length; i++) {
              var vm = nodes[i].__vue__;
              while (vm) {
                if (vm.$store) return vm.$store;
                vm = vm.$parent;
              }
            }
            return null;
          }
          function addLocalFollowing(sportId, matchId) {
            var key = "_following_";
            var data = {};
            try { data = JSON.parse(localStorage.getItem(key) || "{}") || {}; } catch (e) { data = {}; }
            var sid = String(sportId);
            var list = (data[sid] || []).map(Number);
            if (list.indexOf(matchId) >= 0) return { already: true, updated: false };
            data[sid] = list.concat([matchId]);
            localStorage.setItem(key, JSON.stringify(data));
            return { already: false, updated: true };
          }
          var store = getStore();
          if (!store) {
            var loc = addLocalFollowing(sportId, matchId);
            resolve(JSON.stringify(loc));
            return;
          }
          var fetchKey = "", setKey = "";
          var actions = store._actions || {};
          for (var k in actions) {
            if (!Object.prototype.hasOwnProperty.call(actions, k)) continue;
            if (k.indexOf("FetchStorageMatchFollowing") >= 0) fetchKey = k;
            if (k.indexOf("SetMatchFollowing") >= 0 && k.indexOf("SetLeagueFollowing") < 0) setKey = k;
          }
          if (fetchKey) store.dispatch(fetchKey);
          var mod = store.state.matches || store.state.follow || store.state.following || {};
          var following = mod.following || mod;
          var list = following && following[sportId] ? following[sportId].map(Number) : [];
          if (list.indexOf(matchId) >= 0) {
            resolve(JSON.stringify({ already: true, updated: false }));
            return;
          }
          if (!setKey) {
            resolve(JSON.stringify({ already: false, updated: false, reason: "SetMatchFollowing action missing" }));
            return;
          }
          store.dispatch(setKey, { sportId: sportId, matchId: matchId }).then(function () {
            var mod2 = store.state.matches || store.state.follow || store.state.following || {};
            var following2 = mod2.following || mod2;
            var list2 = following2 && following2[sportId] ? following2[sportId].map(Number) : [];
            var ok = list2.indexOf(matchId) >= 0;
            resolve(JSON.stringify({ already: false, updated: ok, reason: ok ? "" : "dispatch ok but id not in store" }));
          }).catch(function (err) {
            resolve(JSON.stringify({ already: false, updated: false, reason: String(err) }));
          });
        });
      })(${JSON.stringify({ sportId, matchId })})`),
    );
    try {
      const parsed = JSON.parse(raw) as { already: boolean; updated: boolean; reason?: string };
      return parsed;
    } catch {
      if (raw.includes("updated")) {
        try {
          return JSON.parse(raw.slice(raw.indexOf("{"))) as { already: boolean; updated: boolean; reason?: string };
        } catch {
          /* fall through */
        }
      }
      return { already: false, updated: false, reason: raw.slice(0, 120) };
    }
  }

  /** 盘前：在「早盘」Tab 下滚动列表点收藏星。 */
  private async tryClickFollowStarOnEarlyList(
    matchId: number,
    home: string,
    away: string,
    force = false,
  ): Promise<boolean> {
    if (!this.page) return false;
    const tabOk =
      (await this.clickNavTab("早盘")) || (await this.clickEarlyMarketTab().then(() => true).catch(() => false));
    if (!tabOk) {
      await this.setLocationHash("#/?sportId=0&type=1").catch(() => {});
    }
    await sleep(600);
    const row = await this.scrollLeagueListFindMatch(matchId, `${home} vs ${away}`);
    if (row && (await this.clickFollowStarOnRow(row, force))) return true;
    if (await this.clickFollowStarInList(home, away, force)) return true;
    return false;
  }

  private async tryClickFollowStarOnLiveList(
    matchId: number,
    home: string,
    away: string,
    force = false,
  ): Promise<boolean> {
    if (!this.page) return false;
    await this.setLocationHash("#/?type=-1&sportId=0");
    await sleep(600);
    const row = await this.scrollLeagueListFindMatch(matchId, `${home} vs ${away}`);
    if (row && (await this.clickFollowStarOnRow(row, force))) return true;
    return this.clickFollowStarInList(home, away, force);
  }

  private async tryClickFollowStarOnLeagueList(
    matchId: number,
    leagueId: number,
    home: string,
    away: string,
    force = false,
  ): Promise<boolean> {
    if (!this.page) return false;
    const row = await this.navigateToMatchViaLeagueUrls(matchId, leagueId, `${home} vs ${away}`);
    if (row) {
      await row.scrollIntoViewIfNeeded().catch(() => {});
      await sleep(200);
      if (await this.clickFollowStarOnRow(row, force)) return true;
    }
    return this.clickFollowStarInList(home, away, force);
  }

  private async isFollowStarCollectedOnRow(row: Locator): Promise<boolean> {
    return row
      .evaluate((el) => {
        const root = el as HTMLElement;
        const nodes = [
          root,
          ...Array.from(
            root.querySelectorAll(
              ".icon-collect, .league-collect-icon, .match-follow, [class*='collect'], i.icon-star",
            ),
          ),
        ];
        for (const node of nodes) {
          const cls = (node.className || "").toString().toLowerCase();
          if (/(^|[\s_-])(on|active|collected|followed|selected|checked)([\s_-]|$)/.test(cls)) return true;
          if (cls.includes("collect-on") || cls.includes("icon-collect-on")) return true;
        }
        const painted = root.querySelector(
          ".icon-collect.on, .icon-collect.active, .collected, [class*='collect'][class*='active'], [class*='collect-on']",
        );
        return !!painted;
      })
      .catch(() => false);
  }

  private async clickFollowStarOnRow(row: Locator, force = false): Promise<boolean> {
    if (!force && (await this.isFollowStarCollectedOnRow(row))) {
      wlog("favorite star already on row, skip click (toggle)");
      return true;
    }
    const selectors = [
      ".icon-collect",
      ".league-collect-icon",
      ".match-follow",
      "[class*='collect']",
      "[class*='follow']",
      "i.icon-star",
    ];
    for (const sel of selectors) {
      const star = row.locator(sel).first();
      if (await star.isVisible({ timeout: 250 }).catch(() => false)) {
        if (!force && (await this.isFollowStarCollectedOnRow(star))) {
          wlog("favorite star already on icon, skip click (toggle)");
          return true;
        }
        await star.click({ delay: jitter(20, 45), timeout: 3000 }).catch(() => {});
        await sleep(300);
        return true;
      }
    }
    const parent = row.locator("xpath=ancestor::*[contains(@class,'match-main') or contains(@class,'match-item')][1]");
    if (await parent.count()) {
      if (!force && (await this.isFollowStarCollectedOnRow(parent))) {
        wlog("favorite star already on parent row, skip click (toggle)");
        return true;
      }
      for (const sel of selectors) {
        const star = parent.locator(sel).first();
        if (await star.isVisible({ timeout: 200 }).catch(() => false)) {
          if (!force && (await this.isFollowStarCollectedOnRow(star))) {
            wlog("favorite star already on parent icon, skip click (toggle)");
            return true;
          }
          await star.click({ delay: jitter(20, 45), timeout: 3000 }).catch(() => {});
          await sleep(300);
          return true;
        }
      }
    }
    return false;
  }

  private async clickFollowStarInList(home: string, away: string, force = false): Promise<boolean> {
    if (!this.page) return false;
    for (let scroll = 0; scroll < 8; scroll++) {
      const row = await this.findMatchRowLocator(0, `${home} vs ${away}`);
      if (row && (await this.clickFollowStarOnRow(row, force))) {
        wlog(`favorite star click home=${home} away=${away}`);
        return true;
      }
      await this.page.mouse.wheel(0, 640);
      await sleep(220);
    }
    return false;
  }

  /** 关注列表滚动容器：优先「含赛例行」的可滚 div，避免误选外层大容器导致 scrollTop 卡在 8k+。 */
  private static readonly FAVORITES_LIST_SCROLLER_JS = `
    function pickFavoritesListScroller() {
      var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row']");
      for (var ri = 0; ri < rows.length; ri++) {
        var p = rows[ri].parentElement;
        for (var up = 0; up < 14 && p; up++) {
          var d = p.scrollHeight - p.clientHeight;
          if (d > 48 && p.clientHeight > 80) return p;
          p = p.parentElement;
        }
      }
      var picked = null, bestDelta = 0;
      document.querySelectorAll("div").forEach(function (node) {
        var d = node.scrollHeight - node.clientHeight;
        if (d > bestDelta && d > 48) { bestDelta = d; picked = node; }
      });
      return picked;
    }
  `;

  private async favoritesListHardResetTop(): Promise<void> {
    if (!this.page) return;
    await this.favoritesListScrollTo(0);
    await sleep(120);
    await this.favoritesListScrollBy(-16000);
    await sleep(120);
    await this.favoritesListScrollTo(0);
    await sleep(280);
  }

  /** 关注列表主滚动容器（与 calibrate 里 listScrollTop 同一算法）。 */
  private async favoritesListScrollTo(top: number): Promise<number> {
    if (!this.page) return 0;
    const scroller = FBBrowserWorker.FAVORITES_LIST_SCROLLER_JS;
    return Number(
      await this.page.evaluate(
        `((target) => {
          ${scroller}
          var picked = pickFavoritesListScroller();
          if (picked) {
            picked.scrollTop = Math.max(0, target);
            return picked.scrollTop;
          }
          window.scrollTo(0, Math.max(0, target));
          return window.scrollY;
        })(${top})`,
      ),
    );
  }

  private async favoritesListScrollBy(dy: number): Promise<number> {
    if (!this.page) return 0;
    const scroller = FBBrowserWorker.FAVORITES_LIST_SCROLLER_JS;
    return Number(
      await this.page.evaluate(
        `((delta) => {
          ${scroller}
          var picked = pickFavoritesListScroller();
          if (picked) {
            picked.scrollTop += delta;
            return picked.scrollTop;
          }
          window.scrollBy(0, delta);
          return window.scrollY;
        })(${dy})`,
      ),
    );
  }

  /** place-bet 快路径：只切「我的关注」，不做整页来回滚动（calibrate 才需要扫全表）。 */
  private async ensureMyFavoritesTabLight(): Promise<void> {
    if (!this.page) return;
    await this.setLocationHash("#/?type=-1&sportId=0");
    await sleep(280);
    const tab = this.page.getByText("我的关注", { exact: true }).first();
    if (await tab.isVisible({ timeout: 1500 }).catch(() => false)) {
      await tab.click({ timeout: 3000 }).catch(() => {});
    } else {
      await this.page.evaluate(`(() => {
        var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        while (w.nextNode()) {
          var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
          if (t !== "我的关注") continue;
          var el = w.currentNode.parentElement;
          if (el && el.offsetParent) { el.click(); return; }
        }
      })()`);
    }
    await sleep(350);
  }

  private async openFavoritesTab(): Promise<void> {
    if (!this.page) return;
    await this.setLocationHash("#/?type=-1&sportId=0");
    await sleep(500);
    const tab = this.page.getByText("我的关注", { exact: true }).first();
    if (await tab.isVisible({ timeout: 4000 }).catch(() => false)) {
      await tab.click({ timeout: 5000 }).catch(() => {});
    } else {
      await this.page.evaluate(`(() => {
        var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        while (w.nextNode()) {
          var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
          if (t !== "我的关注") continue;
          var el = w.currentNode.parentElement;
          if (el && el.offsetParent) { el.click(); return; }
        }
      })()`);
    }
    await sleep(900);
    await this.favoritesListScrollTo(0);
    await sleep(200);
  }

  private async verifyMatchesOnFavoritesPage(
    roster: Array<{ id: number; home: string; away: string }>,
  ): Promise<{ found_count: number; by_id: Map<number, { on_screen: boolean; reason?: string }> }> {
    if (!this.page) {
      return { found_count: 0, by_id: new Map() };
    }
    const byId = new Map<number, { on_screen: boolean; reason?: string }>();
    let found = 0;
    for (const row of roster) {
      const raw = String(
        await this.page.evaluate(
          `((home, away) => {
            function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
            var nh = norm(home), na = norm(away);
            function teamHit(team, hay) {
              if (!team) return true;
              var aliases = { "奥迪萨": ["奥里萨", "奥迪沙"], "高阿": ["果阿"] };
              var names = [team].concat(aliases[team] || []);
              for (var ni = 0; ni < names.length; ni++) {
                var one = names[ni];
                if (hay.indexOf(one) >= 0) return true;
                if (one.length >= 2 && hay.indexOf(one.slice(0, 2)) >= 0) return true;
              }
              var parts = team.split(/[\\s·]+/);
              for (var pi = 0; pi < parts.length; pi++) {
                if (parts[pi].length >= 3 && hay.indexOf(parts[pi]) >= 0) return true;
              }
              return false;
            }
            function findAnchor() {
              var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row'], [class*='home-match']");
              for (var ri = 0; ri < rows.length; ri++) {
                var el = rows[ri];
                if (!el.offsetParent) continue;
                var t = norm(el.innerText || "");
                if (!teamHit(nh, t)) continue;
                if (na && !teamHit(na, t)) continue;
                return true;
              }
              return false;
            }
            if (findAnchor()) return JSON.stringify({ on_screen: true });
            return JSON.stringify({ on_screen: false, reason: "row not on favorites page" });
          })(${JSON.stringify(row.home)}, ${JSON.stringify(row.away)})`,
        ),
      );
      let parsed: { on_screen?: boolean; reason?: string } = {};
      try {
        parsed = JSON.parse(raw);
      } catch {
        parsed = { on_screen: false, reason: raw.slice(0, 80) };
      }
      const onScreen = !!parsed.on_screen;
      if (onScreen) found++;
      byId.set(row.id, { on_screen: onScreen, reason: parsed.reason });
      if (!onScreen) {
        await this.page.evaluate(
          `((home, away) => {
            var nh = String(home || "").replace(/\\s+/g, ""), na = String(away || "").replace(/\\s+/g, "");
            var rows = document.querySelectorAll("[class*='match']");
            for (var i = 0; i < rows.length; i++) {
              var el = rows[i];
              var t = (el.innerText || "").replace(/\\s+/g, "");
              if (t.indexOf(nh) >= 0 && t.indexOf(na) >= 0) {
                el.scrollIntoView({ block: "center" });
                return;
              }
            }
          })(${JSON.stringify(row.home)}, ${JSON.stringify(row.away)})`,
        );
        await sleep(300);
        const retryRaw = String(
          await this.page.evaluate(
            `((home, away) => {
              function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
              var nh = norm(home), na = norm(away);
              function teamHit(team, hay) {
                if (!team) return true;
                var aliases = { "奥迪萨": ["奥里萨", "奥迪沙"], "高阿": ["果阿"] };
                var names = [team].concat(aliases[team] || []);
                for (var ni = 0; ni < names.length; ni++) {
                  var one = names[ni];
                  if (hay.indexOf(one) >= 0) return true;
                  if (one.length >= 2 && hay.indexOf(one.slice(0, 2)) >= 0) return true;
                }
                var parts = team.split(/[\\s·]+/);
                for (var pi = 0; pi < parts.length; pi++) {
                  if (parts[pi].length >= 3 && hay.indexOf(parts[pi]) >= 0) return true;
                }
                return false;
              }
              var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row'], [class*='home-match']");
              for (var ri = 0; ri < rows.length; ri++) {
                var el = rows[ri];
                if (!el.offsetParent) continue;
                var t = norm(el.innerText || "");
                if (!teamHit(nh, t)) continue;
                if (na && !teamHit(na, t)) continue;
                return JSON.stringify({ on_screen: true });
              }
              return JSON.stringify({ on_screen: false, reason: "not found after scroll" });
            })(${JSON.stringify(row.home)}, ${JSON.stringify(row.away)})`,
          ),
        );
        try {
          const retry = JSON.parse(retryRaw) as { on_screen?: boolean; reason?: string };
          if (retry.on_screen) {
            found++;
            byId.set(row.id, { on_screen: true });
          } else {
            byId.set(row.id, { on_screen: false, reason: retry.reason || parsed.reason });
          }
        } catch {
          /* keep first result */
        }
      }
      wlog(`favorite verify id=${row.id} ${row.home}|${row.away} on_screen=${byId.get(row.id)?.on_screen}`);
    }
    return { found_count: found, by_id: byId };
  }

  private async quickChineseNames(matchId: number): Promise<{ home: string; away: string }> {
    const cached = this.jumpTeamNames.get(matchId);
    if (cached && hasCJK(cached[0])) return { home: cached[0], away: cached[1] };
    if (!this.page) return { home: "", away: "" };
    const apiBase = this.sniffer.lastApiBase || "";
    this.page.setDefaultTimeout(6000);
    const raw = await this.page
      .evaluate(async (arg: { matchId: number; apiBase: string }) => {
        let origin = arg.apiBase || "";
        if (!origin) {
          const entries = performance.getEntriesByType("resource");
          for (let i = entries.length - 1; i >= 0; i--) {
            const name = entries[i].name || "";
            if (name.indexOf("/v1/") < 0) continue;
            try {
              origin = new URL(name).origin;
              break;
            } catch {
              // ignore
            }
          }
        }
        if (!origin) return "";
        const ctrl = new AbortController();
        const timer = setTimeout(() => ctrl.abort(), 2500);
        try {
          const resp = await fetch(origin + "/v1/match/getMatchDetail", {
            method: "POST",
            credentials: "include",
            signal: ctrl.signal,
            headers: { "content-type": "application/json", accept: "application/json" },
            body: JSON.stringify({ languageType: "CMN", matchId: arg.matchId, oddsType: 1 }),
          });
          const text = await resp.text();
          if (!text || text.trim().charAt(0) === "<") return "";
          return text;
        } catch {
          return "";
        } finally {
          clearTimeout(timer);
        }
      }, { matchId, apiBase })
      .catch(() => "");
    this.page.setDefaultTimeout(5000);
    if (!raw) return { home: "", away: "" };
    try {
      const json = JSON.parse(raw) as { data?: { ts?: Array<{ na?: string }> } };
      const home = (json.data?.ts?.[0]?.na || "").trim();
      const away = (json.data?.ts?.[1]?.na || "").trim();
      return { home, away };
    } catch {
      return { home: "", away: "" };
    }
  }

  private async pinOutcome(page: Page, selection: number, home = "", away = "", fast = false): Promise<FBTrioPage> {
    const side: FBTrioPage["side"] = selection === 2 ? "客" : selection === 3 ? "和" : "主";
    const label: FBTrioPage["label"] = selection === 2 ? "NO" : selection === 3 ? "和" : "YES";
    page.setDefaultTimeout(12000);
    let detail = "";
    const sel = Number(selection);
    try {
      detail = String(
        await page.evaluate(`(async () => {
          var sel = ${sel};
          var home = ${JSON.stringify(home)};
          var away = ${JSON.stringify(away)};
          var fastPin = ${fast ? "true" : "false"};
          function norm(s) { return String(s || "").replace(/\\s+/g, ""); }
          function sleep(ms) { return new Promise(function (r) { setTimeout(r, ms); }); }
          function inSlip(el) {
            var p = el;
            for (var i = 0; i < 8 && p; i++) {
              var cls = String(p.className || "");
              if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) return true;
              p = p.parentElement;
            }
            return false;
          }
          function clickExact(want) {
            var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var steps = 0;
            while (w.nextNode() && steps++ < 4000) {
              var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
              if (t !== want) continue;
              var el = w.currentNode.parentElement;
              if (!el || !el.offsetParent || inSlip(el)) continue;
              el.click();
              return true;
            }
            return false;
          }
          function duoColumn() {
            var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var header = null;
            var steps = 0;
            while (w.nextNode() && steps++ < 5000) {
              var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
              if (t !== "独赢") continue;
              var el = w.currentNode.parentElement;
              if (!el || !el.offsetParent || inSlip(el)) continue;
              header = el;
              break;
            }
            if (!header) return [];
            var hr = header.getBoundingClientRect();
            var hc = hr.left + hr.width / 2;
            var odds = [];
            var ow = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var os = 0;
            while (ow.nextNode() && os++ < 3000) {
              var v = (ow.currentNode.nodeValue || "").trim();
              if (!/^\\d+\\.\\d{2}$/.test(v)) continue;
              var node = ow.currentNode.parentElement;
              if (!node || !node.offsetParent || inSlip(node)) continue;
              var r = node.getBoundingClientRect();
              if (r.width < 8 || r.height < 8 || r.top < hr.bottom - 4) continue;
              var oc = r.left + r.width / 2;
              if (Math.abs(oc - hc) > 56) continue;
              odds.push({ el: node, y: r.top, v: v });
            }
            odds.sort(function (a, b) { return a.y - b.y; });
            var col = [];
            for (var k = 0; k < odds.length; k++) {
              var last = col[col.length - 1];
              if (last && Math.abs(last.y - odds[k].y) < 10) continue;
              col.push(odds[k]);
              if (col.length >= 3) break;
            }
            return col;
          }
          function teamInText(team, hay) {
            if (!team) return true;
            var t = norm(team);
            if (hay.indexOf(t) >= 0) return true;
            var core = t.replace(/\\(女\\)/g, "");
            if (core.length >= 2 && hay.indexOf(core) >= 0) return true;
            if (t.length >= 4) {
              for (var len = t.length; len >= 4; len--) {
                if (hay.indexOf(t.slice(0, len)) >= 0) return true;
              }
            }
            if (t.length >= 2 && hay.indexOf(t.slice(0, 2)) >= 0) return true;
            return false;
          }
          function findAnchor() {
            var rows = document.querySelectorAll(".match-main, .match-item, [class*='match-main'], [class*='match-row'], [class*='home-match']");
            var best = null, bestArea = 1e15;
            var vh = window.innerHeight || 800;
            for (var ri = 0; ri < rows.length; ri++) {
              var el = rows[ri];
              if (!el.offsetParent || inSlip(el)) continue;
              var t = norm(el.innerText || "");
              if (!teamInText(home, t)) continue;
              if (away && !teamInText(away, t)) continue;
              var r = el.getBoundingClientRect();
              if (r.height < 36 || r.height > 280 || r.width < 120) continue;
              if (r.bottom < 4 || r.top > vh - 4) continue;
              var area = r.width * r.height;
              if (area < bestArea) { best = el; bestArea = area; }
            }
            return best;
          }
          async function scrollListStep(dy) {
            var best = null, bestDelta = 0;
            document.querySelectorAll("div").forEach(function (el) {
              var d = el.scrollHeight - el.clientHeight;
              if (d > bestDelta && d > 48) { bestDelta = d; best = el; }
            });
            if (best) best.scrollTop += dy;
            else window.scrollBy(0, dy);
            await sleep(140);
          }
          function cellLocked(el) {
            var p = el;
            for (var i = 0; i < 8 && p; i++) {
              if (p.classList && p.classList.contains("is-lock")) return true;
              if (p.querySelector && p.querySelector(".icon-lock")) return true;
              p = p.parentElement;
            }
            return false;
          }
          function duoForTeam(teamEl) {
            var tr = teamEl.getBoundingClientRect();
            var headers = [];
            var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var steps = 0;
            while (w.nextNode() && steps++ < 8000) {
              var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
              if (t !== "独赢") continue;
              var el = w.currentNode.parentElement;
              if (!el || !el.offsetParent || inSlip(el)) continue;
              var hr = el.getBoundingClientRect();
              if (hr.bottom > tr.top + 24) continue;
              headers.push({ bottom: hr.bottom, hc: hr.left + hr.width / 2 });
            }
            headers.sort(function (a, b) { return b.bottom - a.bottom; });
            var header = headers[0];
            if (!header) return [];
            var odds = [];
            var ow = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var os = 0;
            while (ow.nextNode() && os++ < 8000) {
              var v = (ow.currentNode.nodeValue || "").trim();
              if (!/^\\d+\\.\\d{2}$/.test(v)) continue;
              var node = ow.currentNode.parentElement;
              if (!node || !node.offsetParent || inSlip(node)) continue;
              var r = node.getBoundingClientRect();
              if (r.width < 8 || r.height < 8) continue;
              if (r.top < tr.top - 16 || r.top > tr.top + 120) continue;
              if (Math.abs((r.left + r.width / 2) - header.hc) > 56) continue;
              odds.push({ el: node, y: r.top, v: v });
            }
            odds.sort(function (a, b) { return a.y - b.y; });
            var col = [];
            for (var k = 0; k < odds.length; k++) {
              var last = col[col.length - 1];
              if (last && Math.abs(last.y - odds[k].y) < 10) continue;
              col.push(odds[k]);
              if (col.length >= 3) break;
            }
            return col;
          }
          function columnWithLocks(teamEl) {
            var tr = teamEl.getBoundingClientRect();
            var headers = [];
            var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var steps = 0;
            while (w.nextNode() && steps++ < 8000) {
              var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
              if (t !== "独赢") continue;
              var el = w.currentNode.parentElement;
              if (!el || !el.offsetParent || inSlip(el)) continue;
              var hr = el.getBoundingClientRect();
              if (hr.bottom > tr.top + 24) continue;
              headers.push({ bottom: hr.bottom, hc: hr.left + hr.width / 2 });
            }
            headers.sort(function (a, b) { return b.bottom - a.bottom; });
            var header = headers[0];
            if (!header) return [];
            var slots = [];
            var ow = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            var os = 0;
            while (ow.nextNode() && os++ < 8000) {
              var v = (ow.currentNode.nodeValue || "").trim();
              if (!/^\\d+\\.\\d{2}$/.test(v)) continue;
              var node = ow.currentNode.parentElement;
              if (!node || !node.offsetParent || inSlip(node)) continue;
              var r = node.getBoundingClientRect();
              if (r.top < tr.top - 16 || r.top > tr.top + 130) continue;
              if (Math.abs((r.left + r.width / 2) - header.hc) > 56) continue;
              slots.push({ y: r.top, kind: "odds", el: node, v: v });
            }
            var locks = document.querySelectorAll(".is-lock, i.icon-lock");
            for (var li = 0; li < locks.length; li++) {
              var lk = locks[li];
              var host = lk.closest ? lk.closest(".is-lock") : lk.parentElement;
              if (!host || !host.offsetParent || inSlip(host)) continue;
              var lr = host.getBoundingClientRect();
              if (lr.top < tr.top - 16 || lr.top > tr.top + 130) continue;
              if (Math.abs((lr.left + lr.width / 2) - header.hc) > 56) continue;
              slots.push({ y: lr.top, kind: "lock", el: host, v: "" });
            }
            slots.sort(function (a, b) { return a.y - b.y; });
            var out = [];
            for (var k = 0; k < slots.length; k++) {
              var last = out[out.length - 1];
              if (last && Math.abs(last.y - slots[k].y) < 10) continue;
              out.push(slots[k]);
              if (out.length >= 3) break;
            }
            return out;
          }
          var col = [];
          if (home) {
            var team = findAnchor();
            if (!team) {
              clickExact("我的关注");
              await sleep(500);
              team = findAnchor();
            }
            if (!team && !fastPin) {
              await scrollListStep(-1200);
              team = findAnchor();
            }
            var maxScroll = fastPin ? 8 : 22;
            for (var scroll_i = 0; !team && scroll_i < maxScroll; scroll_i++) {
              await scrollListStep(360);
              team = findAnchor();
            }
            if (!team) return "miss team=" + home + "|" + away;
            team.scrollIntoView({ block: "center" });
            await sleep(220);
            team = findAnchor() || team;
            col = columnWithLocks(team);
          } else {
            col = duoColumn().map(function (c) { return { y: c.y, kind: "odds", el: c.el, v: c.v }; });
          }
          if (col.length < 3 && home && !fastPin) {
            clickExact("我的关注");
            await sleep(500);
            for (var n = 0; n < 8 && col.length < 3; n++) {
              team = findAnchor();
              col = team ? columnWithLocks(team) : [];
              if (col.length >= 3) break;
              await sleep(200);
            }
          } else if (col.length < 3 && home && fastPin) {
            clickExact("我的关注");
            await sleep(200);
            team = findAnchor();
            if (team) {
              team.scrollIntoView({ block: "center" });
              await sleep(120);
              team = findAnchor() || team;
              col = columnWithLocks(team);
            }
          }
          if (sel < 1) {
            var oddsOnly = col.filter(function (c) { return c.kind === "odds"; });
            return oddsOnly.length ? "odds=" + oddsOnly.map(function (c) { return c.v; }).join(",") : "miss col=0";
          }
          var target = col[sel - 1];
          if (!target) return "miss col=" + col.length;
          if (target.kind === "lock" || cellLocked(target.el)) return "locked=slot index=" + sel;
          target.el.click();
          return "clicked=" + target.v + " index=" + sel;
        })()`),
      );
    } catch (err) {
      detail = `err ${String(err)}`;
    } finally {
      page.setDefaultTimeout(5000);
    }
    if (selection < 1) {
      const listed = /^odds=(.*)$/.exec(detail)?.[1] || "";
      const ready = listed.split(",").filter(Boolean).length >= 3;
      wlog(`favorites column ${ready ? listed : detail}`);
      return {
        selection_type: 0,
        label: "YES",
        side: "主",
        ok: ready,
        odds: listed,
        reason: ready ? undefined : detail || "favorites column missing",
      };
    }
    if (/^locked=/.test(detail)) {
      wlog(`pin locked ${detail}`);
      return {
        selection_type: selection,
        label,
        side,
        ok: false,
        odds: "",
        reason: detail,
      };
    }
    return this.readSlipPinPage(page, selection, home, away, detail);
  }

  private teamInSlipText(team: string, hay: string): boolean {
    const t = team.replace(/\s+/g, "").replace(/（/g, "(").replace(/）/g, ")");
    if (!t || t.length < 2) return true;
    if (hay.includes(t)) return true;
    const core = t.replace(/\(女\)/g, "");
    if (core.length >= 3 && hay.includes(core)) return true;
    for (let len = Math.min(t.length, 10); len >= 3; len--) {
      if (hay.includes(t.slice(0, len))) return true;
    }
    return false;
  }

  private slipSelectionOk(slip: string, selection: number, home: string, away: string): boolean {
    const compact = slip.replace(/\s+/g, "");
    const nh = home.replace(/\s+/g, "");
    const na = away.replace(/\s+/g, "");
    if (nh && !this.teamInSlipText(nh, compact)) return false;
    if (na && !this.teamInSlipText(na, compact)) return false;
    if (!compact.includes("确认投注") && !compact.includes("投注成功")) return false;
    const leg = slip.replace(/\r/g, "");
    const legRe =
      selection === 3
        ? /和\s*[@＠]\s*\d+\.\d{2}/
        : selection === 2
          ? /客\s*[@＠]\s*\d+\.\d{2}/
          : /主\s*[@＠]\s*\d+\.\d{2}/;
    return legRe.test(leg);
  }

  private async readSlipPinPage(
    page: Page,
    selection: number,
    home: string,
    away: string,
    detail = "",
  ): Promise<FBTrioPage> {
    const side: FBTrioPage["side"] = selection === 2 ? "客" : selection === 3 ? "和" : "主";
    const label: FBTrioPage["label"] = selection === 2 ? "NO" : selection === 3 ? "和" : "YES";
    const slip = await page.locator(".menu-betting-box").first().innerText({ timeout: 600 }).catch(() => "");
    const ok = this.slipSelectionOk(slip, selection, home, away);
    const oddsMatch = slip.match(/主\s*[@＠]\s*(\d+\.\d{2})|客\s*[@＠]\s*(\d+\.\d{2})|和\s*[@＠]\s*(\d+\.\d{2})/);
    const odds = oddsMatch ? oddsMatch[1] || oddsMatch[2] || oddsMatch[3] || "" : (slip.match(/\d+\.\d{2}/) || [""])[0];
    wlog(`pin page sel=${selection} ${label} detail=${detail} slip=${ok ? side + " " + odds : "no"}`);
    return {
      selection_type: selection,
      label,
      side,
      ok,
      odds,
      reason: ok ? undefined : detail || "slip mismatch",
    };
  }

  /** Fire 只用 calibrate 写入内存的 click_x/y，禁止 DOM 扫盘。 */
  private async fireFromCalibMemory(page: Page, calib: FBFavoriteCalibMatch, selectionType: number): Promise<FBTrioPage> {
    const sel = selectionType;
    const side: FBTrioPage["side"] = sel === 2 ? "客" : sel === 3 ? "和" : "主";
    const label: FBTrioPage["label"] = sel === 2 ? "NO" : sel === 3 ? "和" : "YES";
    const slot = calib.slots.find((s) => s.selection_type === sel);
    if (!slot || slot.kind !== "odds" || slot.locked) {
      return {
        selection_type: sel,
        label,
        side,
        ok: false,
        odds: "",
        reason: "calib slot missing or locked",
      };
    }
    const cx = Number(slot.click_x ?? 0);
    const cy = Number(slot.click_y ?? 0);
    if (cx <= 0 || cy <= 0) {
      return {
        selection_type: sel,
        label,
        side,
        ok: false,
        odds: "",
        reason: "calib click_x/y missing",
      };
    }
    await this.ensureLiveFootballTab();
    const scrollTop = calib.list_scroll_top;
    if (scrollTop != null && scrollTop >= 0) {
      await this.favoritesListScrollTo(scrollTop);
      await sleep(160);
    }
    const clickAt = async () => {
      await page.mouse.click(cx, cy).catch(() => {});
      await sleep(120);
      return this.readSlipPinPage(page, sel, calib.home, calib.away, `mem@${cx},${cy}`);
    };
    let pin = await clickAt();
    if (!pin.ok) {
      const vh = await page.evaluate(() => window.innerHeight || 800);
      await this.favoritesListScrollBy(Math.round(cy - vh / 2));
      await sleep(130);
      pin = await clickAt();
    }
    wlog(`fire mem-calib match=${calib.match_id} sel=${sel} ok=${pin.ok}`);
    return pin;
  }

  private async prewarmInner(req: FBPrewarmReq): Promise<{ ok: boolean; url: string; reason?: string }> {
    if (!this.context) return { ok: false, url: "", reason: "page not initialized" };
    return this.runSerialized(() => this.prewarmInnerLocked(req));
  }

  private async prewarmInnerLocked(req: FBPrewarmReq): Promise<{ ok: boolean; url: string; reason?: string }> {
    if (this.busy) {
      return { ok: false, url: this.page?.url() || "", reason: "worker busy (place-bet in progress)" };
    }
    try {
      if (!(await this.ensureHomeSession())) {
        return {
          ok: false,
          url: this.page?.url() || this.selectors.baseUrl,
          reason: "NEED_AUTH: open the sports home in noVNC and log in once",
        };
      }
      if (!this.context) return { ok: false, url: "", reason: "page not initialized" };
      const selType = req.selection_type ?? 0;
      if (!req.pin_selection && (selType < 1 || selType > 3)) {
        return { ok: true, url: this.page?.url() || "" };
      }
      const sel = selType >= 1 && selType <= 3 ? selType : 1;
      const pinned = this.slipPinned;
      if (
        pinned &&
        pinned.matchId === req.match_id &&
        pinned.selection === sel &&
        Date.now() - pinned.atMs < 3 * 60_000 &&
        (await this.betSlipItemCount()) > 0
      ) {
        wlog(`prewarm skip cached slip match=${req.match_id} sel=${sel}`);
        return { ok: true, url: this.page?.url() || "" };
      }
      const pinReq: FBPlaceBetReq = {
        client_order_id: `prewarm-${req.match_id}-${sel}`,
        match_id: req.match_id,
        league_id: req.league_id ?? 0,
        market_id: req.market_id || 0,
        market_type: 1005,
        period: 1001,
        selection_type: sel,
        stake: 10,
        expected_odds: 2,
        min_odds: 1.01,
        dry_run: true,
        stop_before_submit: true,
        match_name: req.match_name,
        outcome_name: req.outcome_name,
        league_name: req.league_name,
        deadline_ms: 90_000,
      };
      this.activeMatchId = req.match_id;
      const detail = await this.pinSlip(pinReq);
      wlog(`prewarm pin match=${req.match_id} sel=${sel} detail=${detail}`);
      const ok = detail.startsWith("clicked=") || (detail.includes("stopped") && detail.includes("clicked="));
      const slipN = await this.betSlipItemCount();
      if (ok || slipN > 0) {
        this.slipPinned = { matchId: req.match_id, selection: sel, atMs: Date.now() };
        wlog(`prewarm pinned match=${req.match_id} sel=${sel} slip_items=${slipN} detail=${detail.slice(0, 80)}`);
        return { ok: true, url: this.page?.url() || "" };
      }
      this.slipPinned = null;
      return { ok: false, url: this.page?.url() || "", reason: detail || "pin slip failed" };
    } catch (err) {
      return { ok: false, url: this.page?.url() || "", reason: String(err) };
    }
  }

  /** Demo account ledger: the page writes simulationUser locally, it does not call singlePass. */
  private async placeSimulationBet(req: FBPlaceBetReq, timing: FBPlaceBetTiming): Promise<FBPlaceBetResp> {
    if (!this.page) {
      return this.finish(req, timing, {
        status: "REJECTED_PRECHECK",
        platform_order_id: "",
        accepted_odds: 0,
        accepted_stake: 0,
        reject_code: "PAGE_CLOSED",
        reject_reason: "browser page is not open",
      });
    }
    const args = {
      matchId: Number(req.match_id) || 0,
      marketId: Number(req.market_id) || 0,
      selectionType: Number(req.selection_type) || 0,
      stake: Number(req.stake) > 0 ? Number(req.stake) : 10,
      minOdds: Number(req.min_odds) || 0,
    };
    const raw = await (this.page.evaluate as (expression: string, arg: undefined, options: undefined, isolatedContext: boolean) => Promise<unknown>)(
      `(async () => {
      const args = ${JSON.stringify(args)};
      const findStore = () => {
        const fromVm = (vm) => (vm && vm.$store && vm.$store.state && vm.$store.state.simulationUser) ? vm.$store : null;
        const fromEl = (el) => {
          if (!el) return null;
          const vue2 = fromVm(el.__vue__);
          if (vue2) return vue2;
          const parent = el.__vueParentComponent;
          const proxy = parent && (parent.proxy || parent.ctx);
          const vue3 = fromVm(proxy);
          if (vue3) return vue3;
          const app = el.__vue_app__;
          const gp = app && app.config && app.config.globalProperties;
          if (gp && gp.$store && gp.$store.state && gp.$store.state.simulationUser) return gp.$store;
          return null;
        };
        const seeds = [document.body, document.querySelector("#q-app"), document.querySelector("#app"), document.querySelector(".menu-user-name")];
        for (const seed of seeds) {
          let n = seed;
          while (n) {
            const store = fromEl(n);
            if (store) return store;
            n = n.parentElement;
          }
        }
        const nodes = document.querySelectorAll("body *");
        for (let i = 0; i < nodes.length; i++) {
          const store = fromEl(nodes[i]);
          if (store) return store;
        }
        return null;
      };
      const resp = await fetch("https://sportapi.fastball2.com/v1/match/getList", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ sportId: 1, type: 1, current: 1, size: 30, languageType: "CMN", oddsType: 1 }),
      });
      const body = await resp.json();
      const data = body && body.data ? body.data : body;
      const records = (data && data.records) || (data && data.list) || (Array.isArray(data) ? data : []);
      const wanted = args.selectionType >= 1 && args.selectionType <= 3 ? [args.selectionType, 1, 2, 3] : [1, 2, 3];
      let picked = null;
      for (const match of records) {
        if (args.matchId && Number(match.id) !== args.matchId) continue;
        const groups = match.mg || [];
        for (const group of groups) {
          if (Number(group.mty) !== 1005 || Number(group.pe) !== 1001) continue;
          for (const market of group.mks || []) {
            if (args.marketId && Number(market.id) !== args.marketId) continue;
            if (Number(market.ss) !== 1) continue;
            for (const ty of wanted) {
              const option = (market.op || []).find((op) => Number(op.ty) === ty && Number(op.od) > 1);
              if (!option) continue;
              if (args.minOdds > 0 && Number(option.od) < args.minOdds) continue;
              picked = { match, group, market, option };
              break;
            }
            if (picked) break;
          }
          if (picked) break;
        }
        if (picked) break;
      }
      if (!picked) return { error: "NO_MARKET", records: records.length };
      const store = findStore();
      if (!store) {
        const el = document.querySelector(".menu-user-name") || document.body;
        const chain = [];
        let n = el;
        while (n && chain.length < 6) {
          chain.push({
            tag: n.tagName,
            id: n.id || "",
            keys: Object.getOwnPropertyNames(n).filter((k) => k.includes("vue") || k.startsWith("__")).slice(0, 8),
          });
          n = n.parentElement;
        }
        return { error: "NO_STORE", chain, frames: window.location.href };
      }
      const user = store.state.simulationUser.user || {};
      const before = Number(user.money);
      const stake = args.stake;
      if (!(before >= stake)) return { error: "INSUFFICIENT", before };
      const teams = picked.match.ts || [];
      const home = (teams[0] && teams[0].na) || "";
      const away = (teams[1] && teams[1].na) || "";
      const id = "sim" + Date.now().toString(36);
      const order = {
        id,
        createTime: Date.now(),
        stakeAmount: stake,
        orderStatus: 4,
        seriesType: 0,
        options: [{
          betOdds: Number(picked.option.od),
          beginTime: picked.match.bt,
          line: picked.option.li || picked.market.li || "",
          leagueName: (picked.match.lg && picked.match.lg.na) || "",
          marketTypeName: picked.group.nm || "",
          matchName: home + " vs " + away,
          oName: (picked.match.lg && picked.match.lg.na) || "",
          matchId: Number(picked.match.id),
          marketId: Number(picked.market.id),
          marketType: Number(picked.group.mty),
          odds: Number(picked.option.od),
          oddsFormat: 1,
          fullName: picked.option.na || "",
          optionName: picked.option.na || "",
          optionLine: picked.option.li || "",
          period: Number(picked.group.pe),
          sportId: Number(picked.match.sid || 1),
          type: Number(picked.option.ty),
          teams: teams.map((t) => ({ id: t.id, na: t.na })),
          isPlay: Number(picked.match.ms) === 5,
          remark: "",
        }],
      };
      store.commit("simulationUser/SET_ORDER_LIST", order);
      const after = Math.round((before - stake) * 100) / 100;
      store.commit("simulationUser/SET_USER_INFO", Object.assign({}, store.state.simulationUser.user, { money: after }));
      localStorage.setItem("simulationUser", JSON.stringify(store.state.simulationUser));
      const saved = JSON.parse(localStorage.getItem("simulationUser") || "{}");
      const found = (saved.orderList || []).find((row) => row.id === id);
      const dom = ((document.body && document.body.innerText) || "").replace(/\\s+/g, " ").slice(0, 220);
      return {
        orderId: id,
        before,
        after: Number(saved.user && saved.user.money),
        storeMoney: Number(store.state.simulationUser.user.money),
        status: found ? found.orderStatus : 0,
        odds: Number(picked.option.od),
        name: picked.option.na || "",
        matchId: Number(picked.match.id),
        marketId: Number(picked.market.id),
        selection: Number(picked.option.ty),
        matchName: home + " vs " + away,
        league: (picked.match.lg && picked.match.lg.na) || "",
        account: (saved.user && saved.user.name) || "",
        orders: (saved.orderList || []).length,
        dom,
      };
    })()`,
      undefined,
      undefined,
      false,
    );
    let booked: {
      error?: string;
      records?: number;
      before?: number;
      orderId?: string;
      after?: number;
      storeMoney?: number;
      status?: number;
      odds?: number;
      name?: string;
      matchId?: number;
      marketId?: number;
      selection?: number;
      matchName?: string;
      league?: string;
      account?: string;
      orders?: number;
      dom?: string;
      chain?: unknown;
      frames?: string;
    } = {};
    try {
      booked = typeof raw === "string" ? JSON.parse(raw) : (raw as typeof booked);
    } catch {
      booked = { error: "BAD_RESULT" };
    }
    timing.quote_verified_ms = Date.now();
    timing.exchange_ms = Date.now();
    if (!booked.orderId || booked.status !== 4 || booked.after == null) {
      return this.finish(req, timing, {
        status: "REJECTED_PRECHECK",
        platform_order_id: "",
        accepted_odds: Number(booked.odds || 0),
        accepted_stake: 0,
        reject_code: booked.error || "SIM_BET_FAILED",
        reject_reason: booked.error === "NO_MARKET"
          ? `滚球胜平负没有可买盘 records=${booked.records ?? 0}`
          : JSON.stringify({ error: booked.error || "sim ledger was not written", chain: booked.chain, frames: booked.frames }),
      });
    }
    this.balanceText = booked.after.toFixed(2);
    if (booked.account) this.accountName = booked.account;
    const delta = (booked.after - Number(booked.before)).toFixed(2);
    wlog(
      `sim bet client=${req.client_order_id} order=${booked.orderId} st=${booked.status} match=${booked.matchId} market=${booked.marketId} sel=${booked.selection} odds=${booked.odds} stake=${args.stake} balance ${booked.before} -> ${booked.after} (${delta})`,
    );
    return this.finish(req, timing, {
      status: "CONFIRMED",
      platform_order_id: booked.orderId,
      accepted_odds: Number(booked.odds),
      accepted_stake: args.stake,
      reject_reason: `模拟账户 ${booked.account} ${booked.matchName} ${booked.name} @ ${booked.odds} balance ${booked.before} -> ${booked.after} (${delta}) 未结算 ${booked.orders}`,
    });
  }

  async placeBet(req: FBPlaceBetReq): Promise<FBPlaceBetResp> {
    wlog(`place-bet recv client=${req.client_order_id} match=${req.match_id} state=${this.state} busy=${this.busy}`);
    const recvMs = Date.now();
    const timing: FBPlaceBetTiming = {
      recv_ms: recvMs,
      nav_done_ms: 0,
      quote_verified_ms: 0,
      submit_click_ms: 0,
      exchange_ms: 0,
      known_ms: 0,
    };

    // Stage 1: Idempotency check
    const existing = this.idempotencyMap.get(req.client_order_id);
    if (existing) {
      return existing;
    }

    if (!req.client_order_id || req.match_id <= 0 || req.stake <= 0) {
      return this.finish(req, timing, {
        status: "REJECTED_PRECHECK",
        platform_order_id: "",
        accepted_odds: 0,
        accepted_stake: 0,
        reject_code: "INVALID_ARGS",
        reject_reason: "client_order_id, match_id, stake must be valid positive values",
      });
    }

    if (!this.page || (this.state === "BOOTING" && !this.accountName)) {
      return this.finish(req, timing, {
        status: "REJECTED_PRECHECK",
        platform_order_id: "",
        accepted_odds: 0,
        accepted_stake: 0,
        reject_code: "WORKER_NOT_READY",
        reject_reason: `worker state is ${this.state}`,
      });
    }

    return this.runSerialized(async () => {
      if (this.busy) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "WORKER_BUSY",
          reject_reason: "single-account betslip lock is held by another order",
        });
      }

      this.busy = true;
    const prevState = this.state;
    this.state = "BUSY";
    const deadlineAt = recvMs + Math.max(4000, req.deadline_ms || this.cfg.defaultDeadlineMs);
    wlog(
      `place-bet start client=${req.client_order_id} match=${req.match_id} dry_run=${Boolean(req.dry_run)} stop_before_submit=${Boolean(req.stop_before_submit)} deadline_ms=${deadlineAt - recvMs}`,
    );

    try {
      this.activeMatchId = req.match_id;

      // Stage 2: session + optional stake-only fast path (match tab prewarmed / 注单已定位)
      if (!this.loggedIn && !req.dry_run) {
        await Promise.race([this.refreshSessionState(), sleep(1500)]);
      }
      if (!this.page || this.page.isClosed()) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "PAGE_CLOSED",
          reject_reason: "browser page is not open",
        });
      }
      const simOnly = await this.page
        .evaluate(() => !!localStorage.getItem("simulationUser"))
        .catch(() => false);
      const hasToken = !!(await this.frameWithToken()) || !!this.sniffer.lastApiAuth;
      if (simOnly && !hasToken) {
        return this.placeSimulationBet(req, timing);
      }
      if (!hasToken && !this.loggedIn && !req.dry_run) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "NOT_LOGGED_IN",
          reject_reason: "FB session is not logged in",
        });
      }
      if (req.market_id <= 0 || req.selection_type < 1 || req.selection_type > 3) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "INVALID_ARGS",
          reject_reason: "market_id and selection_type are required",
        });
      }
      const quote = await this.fbLiveQuote(this.page, req.match_id, req.market_id, req.selection_type);
      timing.quote_verified_ms = Date.now();
      if (quote.error === "NO_TOKEN") {
        this.loggedIn = false;
        const simOnly = await this.page
          .evaluate(() => !!localStorage.getItem("simulationUser"))
          .catch(() => false);
        if (simOnly) return this.placeSimulationBet(req, timing);
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "NOT_LOGGED_IN",
          reject_reason: "page has no user-token",
        });
      }
      if (!(quote.odds > 1)) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: quote.saleStatus && quote.saleStatus !== 1 ? "MARKET_LOCKED" : "QUOTE_FAILED",
          reject_reason: quote.error || `no live odds ss=${quote.saleStatus}`,
        });
      }
      if (quote.saleStatus !== 1) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: quote.odds,
          accepted_stake: 0,
          reject_code: "MARKET_LOCKED",
          reject_reason: `sale status ${quote.saleStatus}`,
        });
      }
      if (req.min_odds > 1 && quote.odds + 1e-6 < req.min_odds) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: quote.odds,
          accepted_stake: 0,
          reject_code: "ODDS_BELOW_MIN",
          reject_reason: `live odds ${quote.odds} < min_odds ${req.min_odds}`,
        });
      }
      if (quote.minStake > 0 && req.stake + 1e-9 < quote.minStake) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: quote.odds,
          accepted_stake: 0,
          reject_code: "STAKE_BELOW_MIN",
          reject_reason: `stake ${req.stake} < min ${quote.minStake}`,
        });
      }
      timing.nav_done_ms = timing.quote_verified_ms;
      const balanceBefore = await this.fbBalance(this.page);
      const oddsChange = req.odds_accept_policy === "NONE" ? 0 : 1;
      const leg = {
        unitStake: req.stake,
        oddsChange,
        betOptionList: [
          {
            marketId: req.market_id,
            odds: quote.odds,
            optionType: req.selection_type,
            oddsFormat: 1,
          },
        ],
      };
      const submitted = await this.fbPagePost(this.page, "/v1/order/bet/singlePass", {
        languageType: "CMN",
        currencyId: 1,
        singleBetList: [leg],
      });
      timing.submit_click_ms = Date.now();
      timing.exchange_ms = timing.submit_click_ms;
      const rec: SniffRecord = {
        ts_ms: Date.now(),
        method: "POST",
        url: "/v1/order/bet/singlePass",
        status: submitted.http,
        category: "bet",
        response_body: submitted.json,
      };
      const parsed = parseFBBetSubmitResponse(rec, req.stake, quote.odds);
      let status = parsed.status;
      let orderId = parsed.platformOrderId;
      if (parsed.status === "PENDING_CONFIRM" && orderId) {
        const deadline = Date.now() + 8000;
        while (Date.now() < deadline) {
          await sleep(400);
          const st = await this.fbOrderStatus(this.page, orderId);
          if (st === 4 || st === 5) {
            status = "CONFIRMED";
            break;
          }
          if (st === 2 || st === 3) {
            status = "REJECTED_EXCHANGE";
            break;
          }
        }
      }
      const balanceAfter = await this.fbBalance(this.page);
      timing.known_ms = Date.now();
      const balTxt =
        balanceBefore != null && balanceAfter != null
          ? ` balance ${balanceBefore} -> ${balanceAfter} (${(balanceAfter - balanceBefore).toFixed(2)})`
          : "";
      const where = fbBoardLabel(req, quote.odds);
      wlog(
        `api bet client=${req.client_order_id} http=${submitted.http} status=${status} order=${orderId || "-"} stake=${req.stake}${balTxt} ${where} err=${submitted.error || parsed.rejectReason || ""}`,
      );
      if (status === "CONFIRMED" || status === "PENDING_CONFIRM") {
        return this.finish(req, timing, {
          status,
          platform_order_id: orderId,
          accepted_odds: parsed.acceptedOdds || quote.odds,
          accepted_stake: parsed.acceptedStake || req.stake,
          reject_reason: `${where}${balTxt}`,
        });
      }
      return this.finish(req, timing, {
        status: status === "REJECTED_EXCHANGE" ? "REJECTED_EXCHANGE" : "UNKNOWN",
        platform_order_id: orderId,
        accepted_odds: quote.odds,
        accepted_stake: 0,
        reject_code: parsed.rejectCode || submitted.error || "BET_FAILED",
        reject_reason: `${parsed.rejectReason || "singlePass did not confirm"} | ${where}${balTxt}`,
      });
    } catch (err) {
      this.lastError = String(err);
      return await this.failWithScreenshot(
        req,
        timing,
        timing.submit_click_ms > 0 ? "UNKNOWN" : "REJECTED_PRECHECK",
        "UNHANDLED_EXCEPTION",
        String(err),
      );
    } finally {
      this.busy = false;
      this.state = this.loggedIn ? "READY" : prevState === "BUSY" ? "NEED_AUTH" : prevState;
      this.updatedAtMs = Date.now();
    }
    });
  }

  private async failWithScreenshot(
    req: FBPlaceBetReq,
    timing: FBPlaceBetTiming,
    status: FBPlaceBetResp["status"],
    code: string,
    reason: string,
    liveQuote?: FBLiveQuoteSnap,
    betSlipVerify?: FBBetSlipVerify,
  ): Promise<FBPlaceBetResp> {
    const screenshot = this.page
      ? await this.forensics.captureScreenshot(this.page, req.client_order_id, code.toLowerCase())
      : undefined;
    return this.finish(req, timing, {
      status,
      platform_order_id: "",
      accepted_odds: 0,
      accepted_stake: 0,
      reject_code: code,
      reject_reason: reason,
      live_quote: liveQuote,
      betslip_verify: betSlipVerify,
      screenshot_path: screenshot,
    });
  }

  private finish(
    req: FBPlaceBetReq,
    timing: FBPlaceBetTiming,
    partial: Omit<FBPlaceBetResp, "client_order_id" | "timing" | "potential_payout" | "forensics_path">,
  ): FBPlaceBetResp {
    timing.known_ms = Date.now();
    if (timing.exchange_ms === 0) timing.exchange_ms = timing.known_ms;
    const resp: FBPlaceBetResp = {
      client_order_id: req.client_order_id,
      ...partial,
      potential_payout:
        partial.accepted_stake > 0 && partial.accepted_odds > 0
          ? Number((partial.accepted_stake * partial.accepted_odds).toFixed(4))
          : 0,
      timing,
    };
    resp.forensics_path = this.forensics.writeAuditJson(req.client_order_id, { req, resp });
    const onFbVip = this.page ? this.isFbVipHost(this.page.url()) : false;
    if (resp.status !== "REJECTED_PRECHECK" && (!req.dry_run || onFbVip)) {
      this.idempotencyMap.set(req.client_order_id, resp);
    }
    return resp;
  }

  /** 已经进入体育站（不是 122 选线页，也不是 fb.vip）。 */
  private isSportsSpa(url: string): boolean {
    try {
      const u = new URL(url);
      const host = u.hostname.toLowerCase();
      if (!host || host === "122.com" || host.endsWith(".122.com")) return false;
      if (host === "fb.vip" || host.endsWith(".fb.vip")) return false;
      if (u.protocol !== "http:" && u.protocol !== "https:") return false;
      return u.pathname.includes("index.html") || u.hash.startsWith("#/");
    } catch {
      return false;
    }
  }

  private sportsHome(url: string): string {
    try {
      const u = new URL(url);
      const path = u.pathname.includes("index.html") ? u.pathname : "/index.html";
      return `${u.origin}${path}#/`;
    } catch {
      return this.selectors.baseUrl;
    }
  }

  /** fb.vip 为 FB 模拟站：策略侧 dry_run 仍走真实点击提交，不在此处提前 return。 */
  private isFbVipHost(url: string): boolean {
    try {
      const host = new URL(url).hostname.toLowerCase();
      return host === "fb.vip" || host.endsWith(".fb.vip");
    } catch {
      return /fb\.vip/i.test(url);
    }
  }

  /** True only when a login form is actually blocking (ignore stale geetest nodes in DOM). */
  private async loginModalBlocking(): Promise<boolean> {
    if (!this.page) return false;
    const pwd = this.page.locator("input[type='password']").first();
    if (await pwd.isVisible({ timeout: 200 }).catch(() => false)) {
      return true;
    }
    const modal = this.page.locator("[class*='login-modal']").first();
    if (await modal.isVisible({ timeout: 150 }).catch(() => false)) {
      const box = await modal.boundingBox().catch(() => null);
      if (box && box.width > 80 && box.height > 80) return true;
    }
    return false;
  }

  private async refreshSessionState(): Promise<void> {
    if (!this.page) return;
    try {
      const onFb = this.isFbVipHost(this.page.url());
      const accEl = this.page.locator(".menu-user-name .value").first();
      if (await accEl.isVisible({ timeout: 350 }).catch(() => false)) {
        this.accountName = (await accEl.innerText().catch(() => "")).trim();
      }
      const balEl = await this.firstVisible(this.selectors.selectors.balanceText, 400);
      if (balEl) {
        const txt = (await balEl.innerText().catch(() => "")).trim().replace(/\s+/g, " ");
        if (txt) this.balanceText = txt;
      }

      const loggedIndicator = await this.firstVisible(this.selectors.selectors.loggedInIndicators, 500);
      const modalBlocks = await this.loginModalBlocking();
      const hasWallet =
        onFb &&
        this.accountName.length > 0 &&
        this.balanceText.length > 0 &&
        /[\d.]/.test(this.balanceText);
      const hasToken = !!(await this.frameWithToken()) || !!this.sniffer.lastApiAuth;
      const simOnly =
        !hasToken &&
        (await this.page.evaluate(() => !!localStorage.getItem("simulationUser")).catch(() => false));
      this.loggedIn = Boolean(hasToken && !modalBlocks && (loggedIndicator || hasWallet));
      if (simOnly) this.lastError = "simulation account only, no sports token";
      else if (!this.loggedIn) this.lastError = "not logged in";
      else if (this.lastError === "not logged in" || this.lastError.startsWith("simulation account")) this.lastError = "";

      if (!this.busy) {
        this.state = this.loggedIn ? "READY" : "NEED_AUTH";
      }
      this.updatedAtMs = Date.now();
    } catch (err) {
      this.lastError = String(err);
      if (!this.busy) this.state = "DEGRADED";
    }
  }

  private async firstVisible(selectors: string[], timeoutMs: number): Promise<Locator | null> {
    if (!this.page) return null;
    for (const sel of selectors) {
      if (!sel) continue;
      try {
        const loc = this.page.locator(sel).first();
        if (await loc.isVisible({ timeout: timeoutMs })) {
          return loc;
        }
      } catch {
        // try next selector
      }
    }
    return null;
  }

  private async dismissBlockingOverlays(): Promise<void> {
    if (!this.page) return;
    await this.page.keyboard.press("Escape").catch(() => {});
    await sleep(120);
    const closeSelectors = [
      ".search-content .close-btn",
      ".menu-search-bar .close",
      ".q-drawer .q-btn",
      "[class*='search'] [class*='close']",
    ];
    for (const sel of closeSelectors) {
      const btn = this.page.locator(sel).first();
      if (await btn.isVisible({ timeout: 120 }).catch(() => false)) {
        await btn.click({ delay: jitter(10, 25), timeout: 1500 }).catch(() => {});
        await sleep(100);
      }
    }
  }

  private async clearBetSlip(): Promise<void> {
    if (!this.page) return;
    // Close any open bet receipt overlay (.betting-receipt .receipt-title-close-btn) first
    const receiptClose = this.page.locator(".menu-betting-box .receipt-title-close-btn").first();
    if (await receiptClose.isVisible({ timeout: 200 }).catch(() => false)) {
      await receiptClose.click({ delay: jitter(15, 35) }).catch(() => {});
      await sleep(180);
    }
    for (let round = 0; round < 4; round++) {
      const items = await this.page.locator(".menu-betting-box .straight-bet-item-info").count().catch(() => 0);
      if (items === 0) break;
      const clearBtn = await this.firstVisible(this.selectors.selectors.betSlipClearAll, 300);
      if (!clearBtn) break;
      await clearBtn.click({ delay: jitter(15, 35), timeout: 2500 }).catch(() => {});
      await sleep(180);
    }
    // If BetSlip panel is open and empty, return to league nav cleanly
    const backBtn = this.page.locator(".menu-betting-box .menu-betting-back").first();
    if (await backBtn.isVisible({ timeout: 200 }).catch(() => false)) {
      const items = await this.page.locator(".menu-betting-box .straight-bet-item-info").count().catch(() => 0);
      if (items === 0) {
        await backBtn.click({ delay: jitter(15, 35) }).catch(() => {});
        await sleep(150);
      }
    }
  }

  private async waitForBetReceiptDom(timeoutMs: number): Promise<{
    status: "CONFIRMED" | "PENDING_CONFIRM" | "REJECTED_EXCHANGE";
    titleText: string;
    acceptedStake: number;
    acceptedOdds: number;
  } | null> {
    if (!this.page) return null;
    try {
      const titleLoc = this.page.locator(".menu-betting-box .betting-receipt .title-type").first();
      await titleLoc.waitFor({ state: "visible", timeout: timeoutMs });
      return await this.page.evaluate(() => {
        const receipt = document.querySelector(".menu-betting-box .betting-receipt");
        if (!receipt) return null;
        const titleEl = receipt.querySelector(".title-type");
        const cls = titleEl?.className || "";
        const titleText = (titleEl?.textContent || "").trim();
        const stakeRaw = (receipt.querySelector(".receipt-amount .amount-item.fund .value")?.textContent || "").replace(/[^\d.]/g, "");
        const oddsRaw = (receipt.querySelector(".match-odd-value .text-block")?.textContent || "").replace(/[^\d.]/g, "");

        let status: "CONFIRMED" | "PENDING_CONFIRM" | "REJECTED_EXCHANGE" = "PENDING_CONFIRM";
        if (cls.includes("success") || /投注成功|已确认|Success/i.test(titleText)) {
          status = "CONFIRMED";
        } else if (cls.includes("fail") || cls.includes("error") || /失败|拒绝|取消|Fail|Reject/i.test(titleText)) {
          status = "REJECTED_EXCHANGE";
        }
        return {
          status,
          titleText,
          acceptedStake: Number(stakeRaw) || 0,
          acceptedOdds: Number(oddsRaw) || 0,
        };
      });
    } catch {
      return null;
    }
  }

  private betSlipMatchesReq(req: FBPlaceBetReq, betSlipVerify: FBBetSlipVerify): boolean {
    if (betSlipVerify.item_count !== 1) return false;
    const [homeTeam, awayTeam] = this.resolveTeamPair(req.match_id, req.match_name);
    const [enHome, enAway] = splitMatchTeams(req.match_name);
    const matchOk =
      !betSlipVerify.match_text ||
      (homeTeam && betSlipVerify.match_text.includes(homeTeam)) ||
      (awayTeam && betSlipVerify.match_text.includes(awayTeam)) ||
      (enHome && betSlipVerify.match_text.includes(enHome)) ||
      (enAway && betSlipVerify.match_text.includes(enAway));
    if (homeTeam && betSlipVerify.match_text && !matchOk) return false;

    if (req.league_name && betSlipVerify.league_text) {
      const wantLeague = req.league_name.trim();
      const gotLeague = betSlipVerify.league_text.trim();
      const virtualRe = /EAFC|FIFA|电竞|虚拟|VS-FB|eSoccer/i;
      if (virtualRe.test(gotLeague) && !virtualRe.test(wantLeague)) return false;
    }

    const wantOptKeywords = expectedOptionKeywords(req.selection_type);
    if (wantOptKeywords.length > 0 && betSlipVerify.option_text) {
      if (!wantOptKeywords.some((kw) => betSlipVerify.option_text.includes(kw))) return false;
    }
    return true;
  }

  private async readBetSlipVerify(): Promise<FBBetSlipVerify | null> {
    if (!this.page) return null;
    return await this.page.evaluate(() => {
      const box = document.querySelector(".menu-betting-box");
      if (!box) return null;
      const items = box.querySelectorAll(".straight-bet-item-info");
      if (items.length === 0) {
        return {
          match_text: "",
          league_text: "",
          market_text: "",
          option_text: "",
          odds: 0,
          min_stake: 0,
          max_stake: 0,
          item_count: 0,
        };
      }
      const matchText = (box.querySelector(".mach-info-name")?.textContent || "").trim();
      const leagueText = (box.querySelector(".match-league")?.textContent || "").trim();
      const marketText = (box.querySelector(".market-name")?.textContent || "").trim().replace(/\s+/g, "");
      const optionText = (box.querySelector(".option-name")?.textContent || "").trim();
      const oddsRaw = (box.querySelector(".match-odd-value .text-block")?.textContent || "").trim();
      const limitRaw = (box.querySelector(".amount-input-box .placeholder")?.textContent || "").trim();
      let minStake = 0;
      let maxStake = 0;
      const m = limitRaw.match(/(\d+(?:\.\d+)?)\s*[-~]\s*(\d+(?:\.\d+)?)/);
      if (m) {
        minStake = Number(m[1]) || 0;
        maxStake = Number(m[2]) || 0;
      }
      return {
        match_text: matchText,
        league_text: leagueText,
        market_text: marketText,
        option_text: optionText,
        odds: Number(oddsRaw) || 0,
        min_stake: minStake,
        max_stake: maxStake,
        item_count: items.length,
      };
    });
  }

  private teamsFromRecentMatchDetail(matchId: number): [string, string] | null {
    for (const rec of this.sniffer.getRecent(100, "match_detail").reverse()) {
      const body = rec.response_body as {
        data?: { id?: number; mg?: Array<{ mty?: number; pe?: number; mks?: Array<{ op?: Array<{ ty?: number; na?: string }> }> }> };
      };
      const data = body?.data;
      const dataId = Number((data as { id?: unknown; mid?: unknown }).id ?? (data as { mid?: unknown }).mid ?? 0);
      if (!data || dataId !== matchId) continue;
      for (const mg of data.mg || []) {
        if (mg.mty !== 1005 || mg.pe !== 1001) continue;
        const op = mg.mks?.[0]?.op || [];
        const home = op.find((o) => o.ty === 1)?.na?.trim() || "";
        const away = op.find((o) => o.ty === 2)?.na?.trim() || "";
        if (home && away) return [home, away];
      }
    }
    return null;
  }

  private resolveTeamPair(matchId: number, matchName?: string): [string, string] {
    return this.jumpTeamNames.get(matchId) || this.teamsFromRecentMatchDetail(matchId) || splitMatchTeams(matchName);
  }

  private searchKeywords(matchId: number, matchName?: string, outcomeName?: string): string[] {
    const [home, away] = this.resolveTeamPair(matchId, matchName);
    const [enHome, enAway] = splitMatchTeams(matchName);
    const raw = [home, away, enHome, enAway, outcomeName?.trim() || ""];
    const out = new Set<string>();
    for (const s of raw) {
      if (!s) continue;
      out.add(s);
      const tok = s.split(/\s+/)[0];
      if (tok && tok.length >= 2) out.add(tok);
    }
    return [...out].sort((a, b) => (hasCJK(b) ? 1 : 0) - (hasCJK(a) ? 1 : 0)).slice(0, 3);
  }

  private static readonly MATCH_ROW_SEL =
    ".match-main, .match-item, .hot-match, [class*='match-main'], [class*='match-item'], [class*='match-row']";
  private static readonly ODDS_CELL_SEL =
    ".team-odds-item, .match-odd-item, [class*='team-odds'], [class*='odd-item']";

  private async findMatchRowLocator(
    matchId: number,
    matchName?: string,
    outcomeName?: string,
  ): Promise<Locator | null> {
    if (!this.page) return null;
    const keywords = this.searchKeywords(matchId, matchName, outcomeName);
    const marked = await this.page
      .evaluate(
        ({ kws, matchId: mid }) => {
          document.querySelectorAll("[data-fb-row='1']").forEach((n) => n.removeAttribute("data-fb-row"));
          const mark = (el: HTMLElement | null, kw: string) => {
            if (!el) return { ok: false as const, kw };
            el.setAttribute("data-fb-row", "1");
            return { ok: true as const, kw, cls: String(el.className || "").slice(0, 160) };
          };
          const byId = document.querySelector(`[data-mid="${mid}"], [data-match-id="${mid}"]`);
          if (byId instanceof HTMLElement) return mark(byId, "id");
          for (const kw of kws) {
            if (!kw) continue;
            const needle = kw.replace(/"/g, "");
            const hit = document.evaluate(
              `//*[contains(text(),"${needle}")]`,
              document,
              null,
              XPathResult.FIRST_ORDERED_NODE_TYPE,
              null,
            ).singleNodeValue;
            if (!hit) continue;
            let el: HTMLElement | null = hit instanceof HTMLElement ? hit : hit.parentElement;
            for (let i = 0; i < 10 && el; i++) {
              const r = el.getBoundingClientRect();
              const t = el.textContent || "";
              if (r.height >= 48 && r.height <= 220 && r.width >= 160 && /\d\.\d/.test(t)) {
                return mark(el, kw);
              }
              el = el.parentElement;
            }
            const fallback = hit instanceof HTMLElement ? hit.parentElement : hit.parentElement;
            if (fallback instanceof HTMLElement) return mark(fallback, kw);
          }
          return { ok: false as const, kw: kws[0] || "" };
        },
        { kws: keywords, matchId },
      )
      .catch(() => ({ ok: false, kw: "", cls: "" }));
    if (marked && "ok" in marked && marked.ok) {
      console.log(`[fb-worker] match row marked kw=${(marked as { kw?: string }).kw} cls=${(marked as { cls?: string }).cls || ""}`);
      const loc = this.page.locator("[data-fb-row='1']").first();
      if (await loc.isVisible({ timeout: 400 }).catch(() => false)) return loc;
    }
    for (const kw of keywords) {
      if (!kw) continue;
      const named = this.page.locator(FBBrowserWorker.MATCH_ROW_SEL).filter({ hasText: kw }).first();
      if (await named.isVisible({ timeout: 200 }).catch(() => false)) return named;
    }
    return null;
  }

  private async openMatchFromList(matchId: number, matchName?: string, outcomeName?: string): Promise<Locator | null> {
    const row = await this.findMatchRowLocator(matchId, matchName, outcomeName);
    if (!row) return null;
    if (await row.isVisible({ timeout: 500 }).catch(() => false)) {
      await row.scrollIntoViewIfNeeded().catch(() => {});
      const nameHit = row.locator(".mach-info-name, .match-name, .team-name").first();
      if (await nameHit.isVisible({ timeout: 400 }).catch(() => false)) {
        await nameHit.click({ delay: jitter(20, 45), timeout: 4000 });
      } else {
        await row.click({ delay: jitter(20, 45), position: { x: 14, y: 14 }, timeout: 4000 });
      }
      await sleep(500);
      await this.waitForMatchDetailApi(matchId, 6000);
    }
    if (await this.isOnMatchDetail(matchId, matchName)) {
      return (await this.matchDetailLocator()) || row;
    }
    return row;
  }

  private async waitForMatchDetailApi(matchId: number, timeoutMs: number): Promise<boolean> {
    const rec = await this.sniffer
      .waitFor(
        "match_detail",
        timeoutMs,
        (r) => {
          const data = (r.response_body as { data?: { id?: unknown; mid?: unknown } })?.data;
          const rid = Number(data?.id ?? data?.mid ?? 0);
          return rid === matchId;
        },
      )
      .catch(() => null);
    return rec != null;
  }

  private async matchDetailLocator(): Promise<Locator | null> {
    if (!this.page) return null;
    const loc = this.page.locator(".match-detail, .match-info-wrap, .match-content-right, .match-play").first();
    if (await loc.isVisible({ timeout: 600 }).catch(() => false)) return loc;
    return null;
  }

  private async hasMatchOddsPanel(): Promise<boolean> {
    if (!this.page) return false;
    const n = await this.page.locator(".team-odds-item, .match-odd-item").count().catch(() => 0);
    return n >= 3;
  }

  private async isOnMatchDetail(matchId: number, matchName?: string): Promise<boolean> {
    const url = this.page?.url() || "";
    if (url.includes(`matchId=${matchId}`)) return true;
    const detail = await this.matchDetailLocator();
    if (!detail) return false;
    const [home, away] = this.resolveTeamPair(matchId, matchName);
    if (!home && !away) return true;
    const text = await detail.innerText().catch(() => "");
    return teamNameInText(home, text) || teamNameInText(away, text);
  }

  private async scrollLeagueListFindMatch(
    matchId: number,
    matchName?: string,
    outcomeName?: string,
  ): Promise<Locator | null> {
    if (!this.page) return null;
    for (let i = 0; i < 3; i++) {
      const row = await this.findMatchRowLocator(matchId, matchName, outcomeName);
      if (row && (await row.isVisible({ timeout: 250 }).catch(() => false))) {
        return row;
      }
      if (i === 0) {
        const any = await this.page.locator(FBBrowserWorker.MATCH_ROW_SEL).count().catch(() => 0);
        const odds = await this.page.locator(FBBrowserWorker.ODDS_CELL_SEL).count().catch(() => 0);
        if (any === 0 && odds === 0) return null;
      }
      await this.page.mouse.wheel(0, 720);
      await sleep(180);
    }
    return null;
  }

  private async setLocationHash(hash: string): Promise<void> {
    if (!this.page) return;
    const want = hash.startsWith("#") ? hash : `#${hash}`;
    const cur = this.page.url();
    if (cur.includes(want) && !cur.includes("matchId=")) return;
    await this.page.evaluate((h) => {
      location.hash = h;
    }, want);
    await sleep(450);
  }

  private async clickEarlyMarketTab(): Promise<void> {
    if (!this.page) return;
    const tab = this.page.locator("div, span, a, li, button").filter({ hasText: /^早盘$/ }).first();
    if (await tab.isVisible({ timeout: 400 }).catch(() => false)) {
      await tab.click({ delay: jitter(15, 35), timeout: 2000 }).catch(() => {});
      await sleep(400);
    }
  }

  private async openViaSidebarSearch(matchId: number, matchName?: string, outcomeName?: string): Promise<boolean> {
    if (!this.page) return false;
    for (const kw of this.searchKeywords(matchId, matchName, outcomeName)) {
      await this.dismissBlockingOverlays();
      const trigger = await this.firstVisible(this.selectors.selectors.searchTrigger || [".menu-search-bar"], 800);
      if (trigger) {
        await trigger.click({ delay: jitter(15, 35) }).catch(() => {});
        await sleep(280);
      }
      const searchInput = await this.firstVisible(this.selectors.selectors.searchInput, 1500);
      if (!searchInput) continue;
      try {
        await searchInput.click({ timeout: 2500 });
      } catch {
        continue;
      }
      await this.page.keyboard.press(process.platform === "darwin" ? "Meta+A" : "Control+A");
      await this.page.keyboard.press("Backspace");
      await this.page.keyboard.type(kw, { delay: jitter(18, 40) });
      await sleep(1100);
      const [home, away] = this.resolveTeamPair(matchId, matchName);
      const baseResults = this.page.locator(
        ".search-content li, .search-content [class*='item'], .search-content [class*='match']",
      );
      let resultItem = baseResults.filter({ hasText: kw }).first();
      if (away) {
        const withAway = baseResults.filter({ hasText: away }).first();
        if (await withAway.isVisible({ timeout: 800 }).catch(() => false)) {
          resultItem = withAway;
        }
      }
      if (home && away) {
        const both = baseResults
          .filter({ hasText: home.split(/\s+/)[0] })
          .filter({ hasText: away.split(/\s+/)[0] })
          .first();
        if (await both.isVisible({ timeout: 600 }).catch(() => false)) {
          resultItem = both;
        }
      }
      if (!(await resultItem.isVisible({ timeout: 2500 }).catch(() => false))) continue;
      await resultItem.scrollIntoViewIfNeeded().catch(() => {});
      await resultItem.click({ delay: jitter(20, 45), timeout: 8000 });
      await sleep(900);
      await this.dismissBlockingOverlays();
      if (await this.waitForMatchDetailApi(matchId, 5000)) return true;
      const row = await this.scrollLeagueListFindMatch(matchId, matchName, outcomeName);
      if (row) {
        await this.openMatchFromList(matchId, matchName, outcomeName);
        return await this.isOnMatchDetail(matchId, matchName);
      }
      if (await this.isOnMatchDetail(matchId, matchName)) return true;
    }
    return false;
  }

  private async navigateToMatchViaLeagueUrls(
    matchId: number,
    leagueId: number,
    matchName?: string,
    outcomeName?: string,
    deadlineAt?: number,
  ): Promise<Locator | null> {
    if (!this.page) return null;

    const listTpls = this.selectors.matchUrlTemplates.filter((t) => t.includes("{leagueId}") && !t.includes("{matchId}"));
    for (const listTpl of listTpls) {
      if (deadlineAt != null && Date.now() > deadlineAt) break;
      const targetUrl = listTpl.replace("{leagueId}", String(leagueId));
      const hashPart = "#" + (targetUrl.split("#")[1] || "/");
      if (hashPart.includes("type=1")) {
        await this.clickEarlyMarketTab();
      }
      await this.setLocationHash(hashPart);
      const row = await this.scrollLeagueListFindMatch(matchId, matchName, outcomeName);
      if (row) {
        this.activeMatchId = matchId;
        return row;
      }
    }
    return null;
  }

  private async navigateToMatch(
    matchId: number,
    leagueId?: number,
    matchName?: string,
    outcomeName?: string,
    deadlineAt?: number,
  ): Promise<Locator | null> {
    if (!this.page) throw new Error("page not initialized");
    const timedOut = () => deadlineAt != null && Date.now() > deadlineAt;

    // 热门赛事等当前页已经露出这场：立刻返回行，不要 page.goto 把盘口切走。
    const visibleRow = await this.findMatchRowLocator(matchId, matchName, outcomeName);
    if (visibleRow && (await visibleRow.isVisible({ timeout: 300 }).catch(() => false))) {
      this.activeMatchId = matchId;
      console.log(`[fb-worker] match ${matchId} already on screen, skip league goto`);
      return visibleRow;
    }

    if (await this.isOnMatchDetail(matchId, matchName)) {
      this.activeMatchId = matchId;
      return (await this.matchDetailLocator()) || this.page.locator("body");
    }

    if (timedOut()) return visibleRow;

    await this.clickEarlyMarketTab();
    const afterTab = await this.findMatchRowLocator(matchId, matchName, outcomeName);
    if (afterTab && (await afterTab.isVisible({ timeout: 300 }).catch(() => false))) {
      this.activeMatchId = matchId;
      return afterTab;
    }

    if (timedOut()) return afterTab;

    if (leagueId && leagueId > 0) {
      const viaUrl = await this.navigateToMatchViaLeagueUrls(
        matchId,
        leagueId,
        matchName,
        outcomeName,
        deadlineAt,
      );
      if (viaUrl) return viaUrl;
    }

    if (timedOut()) return await this.findMatchRowLocator(matchId, matchName, outcomeName);

    if (await this.openViaSidebarSearch(matchId, matchName, outcomeName)) {
      await this.page.keyboard.press("Escape").catch(() => {});
      this.activeMatchId = matchId;
      return (
        (await this.findMatchRowLocator(matchId, matchName, outcomeName)) ||
        (await this.matchDetailLocator()) ||
        this.page.locator("body")
      );
    }

    await this.page.keyboard.press("Escape").catch(() => {});
    return await this.findMatchRowLocator(matchId, matchName, outcomeName);
  }

  private async betSlipItemCount(): Promise<number> {
    if (!this.page) return 0;
    return await this.page.locator(".menu-betting-box .straight-bet-item-info").count().catch(() => 0);
  }

  private async click1X2OnDetailPage(req: FBPlaceBetReq): Promise<boolean> {
    if (!this.page) return false;
    const idx = req.selection_type === 1 ? 0 : req.selection_type === 3 ? 1 : req.selection_type === 2 ? 2 : -1;
    if (idx < 0) return false;

    const keywords =
      this.selectors.selectors.market1X2HeadingKeywords?.length > 0
        ? this.selectors.selectors.market1X2HeadingKeywords
        : ["独赢", "全场独赢", "胜平负", "1X2"];

    const [homeTeam, awayTeam] = this.resolveTeamPair(req.match_id, req.match_name);
    const scopes = [
      ".match-detail",
      ".match-play",
      ".match-info-wrap",
      ".match-main-wrap",
    ];

    for (let scrollRound = 0; scrollRound < 2; scrollRound++) {
      for (const scopeSel of scopes) {
        const scope = this.page.locator(scopeSel).first();
        if (!(await scope.isVisible({ timeout: 200 }).catch(() => false))) continue;

        for (const kw of keywords) {
          const marketBlocks = scope.locator("[class*='market'], [class*='play'], section, .collapse-item").filter({
            hasText: kw,
          });
          const blockCount = await marketBlocks.count().catch(() => 0);
          for (let bi = 0; bi < blockCount; bi++) {
            const block = marketBlocks.nth(bi);
            await block.scrollIntoViewIfNeeded().catch(() => {});
            const cells = block.locator(".team-odds-item, .match-odd-item, [class*='team-odds'], [class*='odd-item']");
            if ((await cells.count().catch(() => 0)) < 3) continue;
            const cell = cells.nth(idx);
            if (!(await cell.isVisible({ timeout: 600 }).catch(() => false))) continue;
            await cell.click({ delay: jitter(25, 60), force: true, timeout: 4000 });
            await sleep(350);
            if ((await this.betSlipItemCount()) > 0) return true;
          }
        }

        if (homeTeam && req.expected_odds > 1) {
          const oddsText = req.expected_odds.toFixed(2);
          const byOdds = scope
            .locator(".team-odds-item, .match-odd-item, [class*='odd-item']")
            .filter({ hasText: new RegExp(`\\b${oddsText.replace(".", "\\.")}\\b`) });
          const oddsCount = await byOdds.count().catch(() => 0);
          for (let oi = 0; oi < oddsCount; oi++) {
            const cell = byOdds.nth(oi);
            const containerText = await cell
              .locator("xpath=ancestor::*[contains(@class,'market') or contains(@class,'play')][1]")
              .innerText()
              .catch(() => "");
            if (!keywords.some((kw) => containerText.includes(kw))) continue;
            await cell.scrollIntoViewIfNeeded().catch(() => {});
            await cell.click({ delay: jitter(25, 60), force: true });
            await sleep(350);
            if ((await this.betSlipItemCount()) > 0) return true;
          }
        }
      }

      await this.page.mouse.wheel(0, 520);
      await sleep(220);
    }
    return false;
  }

  private async evalExpr(expr: string): Promise<string> {
    if (!this.page) return "";
    const out = await Promise.race([
      this.page.evaluate(expr),
      sleep(2500).then(() => ""),
    ]).catch((err) => `err ${String(err)}`);
    return out == null ? "" : String(out);
  }

  /** 跑完页面脚本再返回。race 丢掉的 evaluate 会占住 CDP，下一单必超时。 */
  private async evalPage(expression: string, capMs: number): Promise<string> {
    if (!this.page) return "err no page";
    let settled = "";
    const job = this.page
      .evaluate(expression)
      .then((v) => {
        settled = v == null ? "" : String(v);
        return settled;
      })
      .catch((err) => {
        settled = `err ${String(err)}`;
        return settled;
      });
    const raced = await Promise.race([job, sleep(capMs).then(() => "timeout")]);
    if (raced === "timeout" && !settled) {
      const extraMs = Math.min(8_000, capMs);
      wlog(`eval still running after ${capMs}ms, waiting up to ${extraMs}ms more`);
      settled = await Promise.race([job, sleep(extraMs).then(() => "")]);
      if (!settled) {
        wlog(`eval gave up after ${capMs + extraMs}ms, recovering page for CDP`);
        void this.recoverStuckPage();
        return "timeout";
      }
    }
    return settled || raced;
  }

  /** evaluate 悬挂时回到首页，避免下一单 CDP 永久排队。 */
  private async recoverStuckPage(): Promise<void> {
    if (!this.page) return;
    const current = this.page.url();
    if (!this.isSportsSpa(current)) return;
    await this.page
      .goto(this.sportsHome(current), { waitUntil: "domcontentloaded", timeout: 20_000 })
      .catch(() => {});
    await sleep(600);
  }

  private async clickNavTab(label: "早盘" | "滚球" | "滚球盘"): Promise<boolean> {
    if (!this.page) return false;
    const tab =
      label === "滚球"
        ? this.page.locator("div, span, a, li, button").filter({ hasText: /^滚球$/ }).first()
        : label === "滚球盘"
          ? this.page.locator("div, span, a, li, button").filter({ hasText: /滚球盘/ }).first()
          : this.page.locator("div, span, a, li, button").filter({ hasText: /^早盘$/ }).first();
    if (!(await tab.isVisible({ timeout: 1500 }).catch(() => false))) return false;
    await tab.click({ timeout: 4000 }).catch(() => {});
    return true;
  }

  private async clickLeagueSidebar(name: string): Promise<boolean> {
    if (!this.page || name.trim().length < 2) return false;
    const compact = name.replace(/\s+/g, "");
    const loc = this.page.locator("div, span, li, a, button").filter({ hasText: name }).first();
    if (!(await loc.isVisible({ timeout: 1200 }).catch(() => false))) return false;
    const text = ((await loc.innerText().catch(() => "")) || "").replace(/\s+/g, "");
    if (!text.includes(compact) || text.length > compact.length + 16) return false;
    await loc.scrollIntoViewIfNeeded().catch(() => {});
    await loc.click({ timeout: 4000 }).catch(() => {});
    return true;
  }

  private async slipReadyFor(req: FBPlaceBetReq): Promise<boolean> {
    const pin = this.slipPinned;
    if (!pin || pin.matchId !== req.match_id || pin.selection !== req.selection_type) return false;
    if (Date.now() - pin.atMs > 3 * 60_000) {
      this.slipPinned = null;
      return false;
    }
    return (await this.betSlipItemCount()) >= 1;
  }

  private async slipHasMarker(selection: number): Promise<boolean> {
    if (!this.page) return false;
    const marker = selection === 2 ? "客" : selection === 3 ? "和" : "主";
    const text = await this.page.locator(".menu-betting-box").first().innerText({ timeout: 400 }).catch(() => "");
    return text.includes("独赢") && text.includes(marker);
  }

  /** 上一单的「投注成功」还挡着注单时，先关掉，否则没有「确认投注」。 */
  private async dismissBetReceipt(page: Page): Promise<void> {
    const closed = await page
      .evaluate(`(() => {
        var box = document.querySelector(".menu-betting-box") || document.body;
        var text = box.textContent || "";
        if (text.indexOf("投注成功") < 0) return "none";
        var btn = box.querySelector(".receipt-title-close-btn") || document.querySelector(".receipt-title-close-btn");
        if (btn) { btn.click(); return "x"; }
        var w = document.createTreeWalker(box, NodeFilter.SHOW_TEXT);
        while (w.nextNode()) {
          var t = (w.currentNode.nodeValue || "").replace(/\\s/g, "");
          if (t !== "保留投注选项") continue;
          var el = w.currentNode.parentElement;
          if (el) { el.click(); return "keep"; }
        }
        return "stuck";
      })()`)
      .catch(() => "err");
    if (closed === "x" || closed === "keep") {
      await sleep(180);
      wlog(`dismiss receipt ${closed}`);
    }
  }

  /**
   * 在已登录页面里发 FB 自己的下单接口。不滚动、不点按钮。
   * token 只留在页面里，不带回 Node。
   * 请求体来自前端：unitStake + oddsChange + betOptionList，拦截器再补 languageType。
   */
  private async logTokenStores(): Promise<void> {
    const pages = this.context?.pages() || [];
    wlog(`token-store pages=${pages.length}`);
    for (const page of pages) {
      if (page.isClosed()) continue;
      for (const frame of page.frames()) {
        const info = await frame
          .evaluate(() => {
            const keys = (store: Storage) => {
              const out: string[] = [];
              for (let i = 0; i < store.length; i++) {
                const k = store.key(i) || "";
                if (/token|auth|api-src/i.test(k)) out.push(`${k}:${(store.getItem(k) || "").length}`);
              }
              return out;
            };
            try {
              return { href: location.href.slice(0, 80), local: keys(localStorage), session: keys(sessionStorage) };
            } catch (err) {
              return { href: "", local: [], session: [], err: String(err) };
            }
          })
          .catch(() => null);
        if (!info) continue;
        wlog(`token-store ${info.href} local=${info.local.join(",") || "-"} session=${info.session.join(",") || "-"}`);
      }
    }
  }

  /** 给本机命令写入数据库。调用方不得把 token 打进日志。 */
  async exportUserSession(): Promise<{ ok: boolean; token: string; api_base: string }> {
    const frame = await this.frameWithToken().catch(() => null);
    if (!frame) return { ok: false, token: "", api_base: "" };
    const out = await frame
      .evaluate(() => {
        const token = localStorage.getItem("user-token") || sessionStorage.getItem("user-token") || "";
        let base = localStorage.getItem("api-src") || "";
        if (base.startsWith('"')) {
          try {
            base = JSON.parse(base);
          } catch {
            /* keep */
          }
        }
        return { token, api_base: String(base || "") };
      })
      .catch(() => ({ token: "", api_base: "" }));
    const token = String(out.token || "").trim();
    const apiBase = String(out.api_base || "").trim();
    return { ok: token.length > 0 && apiBase.startsWith("https://"), token, api_base: apiBase };
  }

  private async frameWithToken(): Promise<Frame | null> {
    const pages = this.context?.pages() || [];
    for (const page of pages) {
      for (const frame of page.frames()) {
        const ok = await frame
          .evaluate(() => {
            try {
              return !!(localStorage.getItem("user-token") || sessionStorage.getItem("user-token"));
            } catch {
              return false;
            }
          })
          .catch(() => false);
        if (ok) return frame;
      }
    }
    return null;
  }

  private async fbPagePost(
    _page: Page,
    path: string,
    body: unknown,
  ): Promise<{ http: number; json: unknown; error?: string }> {
    const frame = await this.frameWithToken().catch(() => null);
    if (!frame) return this.fbNodePost(path, body);
    return frame.evaluate(
      async (arg: { path: string; body: unknown }) => {
        const token = localStorage.getItem("user-token") || "";
        let base = localStorage.getItem("api-src") || "https://sportapi.fastball2.com";
        if (base.startsWith('"')) {
          try {
            base = JSON.parse(base);
          } catch {
            /* keep */
          }
        }
        if (!token) return { http: 0, json: null, error: "NO_TOKEN" };
        try {
          const resp = await fetch(String(base).replace(/\/$/, "") + arg.path, {
            method: "POST",
            headers: { "content-type": "application/json", authorization: token },
            body: JSON.stringify(arg.body),
          });
          const text = await resp.text();
          let json: unknown = null;
          try {
            json = JSON.parse(text);
          } catch {
            json = { raw: text.slice(0, 500) };
          }
          return { http: resp.status, json };
        } catch (err) {
          return { http: 0, json: null, error: String(err) };
        }
      },
      { path, body },
    );
  }

  /** 页面自己的请求里已经带过 Authorization 时，用那枚 token 从 Node 直接发。 */
  private async fbNodePost(
    path: string,
    body: unknown,
  ): Promise<{ http: number; json: unknown; error?: string }> {
    const token = this.sniffer.lastApiAuth;
    if (!token) return { http: 0, json: null, error: "NO_TOKEN" };
    const base = (this.sniffer.lastApiBase || "https://sportapi.fastball2.com").replace(/\/$/, "");
    const header = this.sniffer.lastApiAuthHeader || "authorization";
    try {
      const resp = await fetch(base + path, {
        method: "POST",
        headers: { "content-type": "application/json", [header]: token },
        body: JSON.stringify(body),
      });
      const text = await resp.text();
      let json: unknown = null;
      try {
        json = JSON.parse(text);
      } catch {
        json = { raw: text.slice(0, 500) };
      }
      return { http: resp.status, json };
    } catch (err) {
      return { http: 0, json: null, error: String(err) };
    }
  }

  private async fbBalance(page: Page): Promise<number | null> {
    const resp = await this.fbPagePost(page, "/v1/user/base", { languageType: "CMN" });
    const root = resp.json as { data?: { bl?: unknown } } | null;
    const n = Number(root?.data?.bl);
    return Number.isFinite(n) ? n : null;
  }

  /** 下单前用报价接口拿当前赔率和开售状态。ss!=1 视为封盘。 */
  private async fbLiveQuote(
    page: Page,
    matchId: number,
    marketId: number,
    selectionType: number,
  ): Promise<{ odds: number; saleStatus: number; minStake: number; maxStake: number; error?: string }> {
    const resp = await this.fbPagePost(page, "/v1/order/batchBetMatchMarketOfJumpLine", {
      betMatchMarketList: [{ matchId, marketId, type: selectionType, oddsType: 1 }],
      languageType: "CMN",
      isSelectSeries: false,
    });
    if (resp.error) return { odds: 0, saleStatus: 0, minStake: 0, maxStake: 0, error: resp.error };
    const root = resp.json as { code?: number; success?: boolean; message?: string; data?: { bms?: Array<Record<string, unknown>> } };
    if (root?.code !== 0 || root.success === false) {
      return { odds: 0, saleStatus: 0, minStake: 0, maxStake: 0, error: root?.message || `quote code ${root?.code}` };
    }
    const row = root.data?.bms?.[0];
    const op = (row?.op ?? {}) as Record<string, unknown>;
    return {
      odds: Number(op.od ?? 0),
      saleStatus: Number(row?.ss ?? 0),
      minStake: Number(row?.smin ?? 0),
      maxStake: Number(row?.smax ?? 0),
    };
  }

  /** st：0/1 确认中，2/3 拒绝，4/5 成交。列表里对上订单号才算数。 */
  private async fbOrderStatus(page: Page, orderId: string): Promise<number | null> {
    const resp = await this.fbPagePost(page, "/v1/order/bet/list", {
      isSettled: false,
      current: 1,
      size: 20,
      languageType: "CMN",
    });
    const root = resp.json as { data?: { records?: Array<Record<string, unknown>> } };
    const records = root?.data?.records || [];
    const hit = records.find((r) => String(r.id ?? "") === orderId);
    if (!hit) return null;
    const st = Number(hit.st);
    return Number.isFinite(st) ? st : null;
  }

  /** 触发链路：只动这一页的 .menu-betting-box，填金额并点确认。 */
  private async fastSubmitSlip(
    stake: number,
    _selection: number,
    page: Page | null = this.page,
  ): Promise<"confirmed" | "clicked" | "miss"> {
    if (!page) return "miss";
    const stakeText = Number.isInteger(stake) ? String(stake) : stake.toFixed(2);
    const t0 = Date.now();
    const clicked = await page
      .evaluate(`(() => {
        var stakeArg = ${JSON.stringify(stakeText)};
        var box = document.querySelector(".menu-betting-box");
        if (!box) return false;
        var input = box.querySelector("input");
        if (input) {
          var d = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
          if (d && d.set) d.set.call(input, stakeArg);
          else input.value = stakeArg;
          input.dispatchEvent(new InputEvent("input", { bubbles: true, data: stakeArg, inputType: "insertText" }));
        }
        var w = document.createTreeWalker(box, NodeFilter.SHOW_TEXT);
        while (w.nextNode()) {
          if ((w.currentNode.nodeValue || "").replace(/\\s/g, "") !== "确认投注") continue;
          var el = w.currentNode.parentElement;
          if (el) { el.click(); return true; }
        }
        return false;
      })()`)
      .catch(() => false);
    if (!clicked) return "miss";
    const deadline = Date.now() + 1200;
    while (Date.now() < deadline) {
      const yes = await page
        .evaluate(() => (document.body?.innerText || "").includes("投注成功"))
        .catch(() => false);
      if (yes) {
        wlog(`fire slip ms=${Date.now() - t0}`);
        return "confirmed";
      }
      await sleep(20);
    }
    return "clicked";
  }

  /** 左侧注单：用 XPath 找「确认投注」，不扫全页、不读坐标。 */
  private async submitLeftSlip(stake: number, selection: number): Promise<boolean> {
    if (!this.page) return false;
    const stakeText = Number.isInteger(stake) ? String(stake) : stake.toFixed(2);
    const marker = selection === 2 ? "客" : selection === 3 ? "和" : "主";
    const prepare = await this.evalPage(
      `(() => {
        var marker = ${JSON.stringify(marker)};
        var walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        var btn = null;
        var steps = 0;
        var t0 = Date.now();
        while (walker.nextNode() && steps++ < 8000) {
          if ((steps & 127) === 0 && Date.now() - t0 > 400) break;
          var raw = (walker.currentNode.nodeValue || "").replace(/\\s+/g, "");
          if (raw !== "确认投注") continue;
          btn = walker.currentNode.parentElement;
          break;
        }
        if (!btn) return "nobtn";
        var box = btn;
        var text = "";
        for (var up = 0; up < 8 && box; up++) {
          var tx = box.textContent || "";
          if (tx.length > 700) break;
          if (tx.indexOf("独赢") >= 0) { text = tx; break; }
          box = box.parentElement;
        }
        if (!text) return "nobtn";
        if (text.indexOf(marker) < 0) {
          var dw = document.createTreeWalker(box, NodeFilter.SHOW_TEXT);
          var ds = 0;
          while (dw.nextNode() && ds++ < 200) {
            if ((dw.currentNode.nodeValue || "").replace(/\\s+/g, "") === "删除") {
              if (dw.currentNode.parentElement) dw.currentNode.parentElement.click();
              break;
            }
          }
          return "nomark";
        }
        var input = box.querySelector("input");
        if (input) {
          input.focus();
          input.click();
        }
        return "ready";
      })()`,
      2500,
    );
    wlog(`left slip prepare=${prepare} marker=${marker}`);
    if (prepare !== "ready") return false;
    await this.page.keyboard.press("Control+A").catch(() => {});
    await this.page.keyboard.type(stakeText, { delay: 15 }).catch(() => {});
    await sleep(120);
    const submitted = await this.evalPage(
      `(() => {
        var walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        var steps = 0;
        var t0 = Date.now();
        while (walker.nextNode() && steps++ < 8000) {
          if ((steps & 127) === 0 && Date.now() - t0 > 400) break;
          if ((walker.currentNode.nodeValue || "").replace(/\\s+/g, "") !== "确认投注") continue;
          var el = walker.currentNode.parentElement;
          var b = el;
          for (var up = 0; up < 8 && b; up++) {
            var tx = b.textContent || "";
            if (tx.length > 700) break;
            if (tx.indexOf("独赢") >= 0 && tx.indexOf(${JSON.stringify(marker)}) >= 0) {
              el.click();
              return "clicked";
            }
            b = b.parentElement;
          }
          return "nobtn";
        }
        return "nobtn";
      })()`,
      2500,
    );
    wlog(`left slip submit=${submitted}`);
    if (submitted !== "clicked") return false;
    await sleep(700);
    const ok = await this.evalPage(
      `(() => {
        var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        var n = 0;
        var t0 = Date.now();
        while (w.nextNode() && n++ < 8000) {
          if ((n & 127) === 0 && Date.now() - t0 > 400) break;
          if ((w.currentNode.nodeValue || "").indexOf("投注成功") >= 0) return "yes";
        }
        return "no";
      })()`,
      2500,
    );
    wlog(`left slip result=${ok}`);
    return ok === "yes";
  }

  private matchDetailId(rec: SniffRecord): number {
    const body = rec.response_body as { data?: { id?: number; mid?: number } };
    return Number(body?.data?.id ?? body?.data?.mid ?? 0);
  }

  /** 用页面刚才请求详情时的登录头，在 Node 里查这场中文队名。不走页面 fetch，避免 CORS 把主线程卡住。 */
  private async fetchChineseNames(matchId: number): Promise<[string, string] | null> {
    if (!this.sniffer.lastApiBase) {
      await this.sniffer.waitFor("match_detail", 1500).catch(() => null);
    }
    const auth = this.sniffer.lastApiAuth;
    const base = this.sniffer.lastApiBase;
    if (!base) {
      wlog(`detail fetch no api base match=${matchId}`);
      return null;
    }
    const ctrl = new AbortController();
    const timer = setTimeout(() => ctrl.abort(), 3000);
    const headers: Record<string, string> = {
      "content-type": "application/json",
      accept: "application/json",
      origin: "https://www.fb.vip",
      referer: "https://www.fb.vip/",
    };
    if (auth) headers[this.sniffer.lastApiAuthHeader] = auth;
    if (this.sniffer.lastApiCookie) headers.cookie = this.sniffer.lastApiCookie;
    try {
      const resp = await fetch(`${base}/v1/match/getMatchDetail`, {
        method: "POST",
        headers,
        body: JSON.stringify({ languageType: "CMN", matchId, oddsType: 1 }),
        signal: ctrl.signal,
      });
      const text = await resp.text();
      if (text.trimStart().startsWith("<")) {
        wlog(`detail fetch match=${matchId} blocked html (${text.slice(0, 40)})`);
        return null;
      }
      const json = JSON.parse(text) as {
        data?: {
          lg?: { na?: string };
          ts?: Array<{ na?: string }>;
          mg?: Array<{ mty?: number; pe?: number; mks?: Array<{ op?: Array<{ ty?: number; na?: string }> }> }>;
        };
      };
      const data = json.data;
      const leagueName = data?.lg?.na?.trim() || "";
      const beginAt = Number((data as { bt?: number } | undefined)?.bt || 0);
      if (beginAt > 0) this.jumpBeginAt.set(matchId, beginAt);
      let home = data?.ts?.[0]?.na?.trim() || "";
      let away = data?.ts?.[1]?.na?.trim() || "";
      for (const mg of data?.mg || []) {
        if (home && away) break;
        if (mg.mty !== 1005 || mg.pe !== 1001) continue;
        for (const op of mg.mks?.[0]?.op || []) {
          if (op.ty === 1 && op.na) home = op.na.trim();
          if (op.ty === 2 && op.na) away = op.na.trim();
        }
      }
      wlog(`detail fetch match=${matchId} status=${resp.status} names=${home}|${away} league=${leagueName} bt=${beginAt}`);
      if (!home || !away) return null;
      if (leagueName) this.jumpLeagueNames.set(matchId, leagueName);
      return [home, away];
    } catch (err) {
      wlog(`detail fetch match=${matchId} err ${String(err)}`);
      return null;
    } finally {
      clearTimeout(timer);
    }
  }

  /** 在页面里 fetch，走浏览器 Cookie/出口，避免 Node 直连被「访问受限制」。 */
  private async fetchChineseNamesInPage(matchId: number): Promise<[string, string] | null> {
    if (!this.page) return null;
    const raw = await this.evalPage(
      `(() => fetch(location.origin + "/v1/match/getMatchDetail", {
        method: "POST",
        credentials: "include",
        headers: { "content-type": "application/json", accept: "application/json" },
        body: JSON.stringify({ languageType: "CMN", matchId: ${matchId}, oddsType: 1 }),
      }).then(function (r) { return r.text(); }).then(function (t) {
        if (!t || t.trim().indexOf("<") === 0) return "";
        var j = JSON.parse(t);
        var d = j && j.data;
        if (!d) return "";
        return JSON.stringify({
          home: (d.ts && d.ts[0] && d.ts[0].na) || "",
          away: (d.ts && d.ts[1] && d.ts[1].na) || "",
          league: (d.lg && d.lg.na) || "",
          bt: d.bt || 0,
        });
      }).catch(function () { return ""; }))()`,
      8000,
    );
    if (!raw || raw === "timeout") return null;
    try {
      const p = JSON.parse(raw) as { home?: string; away?: string; league?: string; bt?: number };
      const home = (p.home || "").trim();
      const away = (p.away || "").trim();
      const leagueName = (p.league || "").trim();
      const beginAt = Number(p.bt || 0);
      if (beginAt > 0) this.jumpBeginAt.set(matchId, beginAt);
      if (leagueName) this.jumpLeagueNames.set(matchId, leagueName);
      wlog(`detail in-page match=${matchId} names=${home}|${away} league=${leagueName} bt=${beginAt}`);
      if (!home || !away) return null;
      return [home, away];
    } catch {
      return null;
    }
  }

  private async resolveNamesForPlace(req: FBPlaceBetReq): Promise<[string, string] | null> {
    const wantId = req.match_id;
    let fetched = this.jumpTeamNames.get(wantId) || this.teamsFromRecentMatchDetail(wantId);
    if (fetched && !hasCJK(fetched[0]) && !hasCJK(fetched[1])) {
      fetched = null;
    }
    const needChinese = !fetched || !hasCJK(fetched[0]);
    if (needChinese) {
      for (let i = 0; i < 4 && (!fetched || !hasCJK(fetched[0])); i++) {
        const got = await this.fetchChineseNamesInPage(wantId);
        if (got && hasCJK(got[0])) fetched = got;
        else await sleep(200);
      }
    }
    if (!fetched || !hasCJK(fetched[0])) {
      const got = await this.fetchChineseNames(wantId);
      if (got && hasCJK(got[0])) fetched = got;
    }
    if (!fetched || !hasCJK(fetched[0])) {
      wlog(`no chinese team names match=${wantId} (node html-block or not logged in)`);
      return null;
    }
    return fetched;
  }

  /**
   * 预热只做一件事：打开这场，点中 1X2。
   * 队名从页面自己的接口域名取（不是 www 首页），点选按比赛 ID / 独赢「和|主|客」，不靠英文队名。
   */
  private async pinSlip(req: FBPlaceBetReq): Promise<string> {
    const page = this.page;
    if (!page || req.match_id <= 0) return "err no page";
    const arg = {
      matchId: req.match_id,
      leagueId: req.league_id || 0,
      leagueName: (req.league_name || "").trim(),
      selection: req.selection_type,
      apiBase: this.sniffer.lastApiBase || "",
    };
    wlog(`pin start match=${arg.matchId} league=${arg.leagueId}/${arg.leagueName} api=${arg.apiBase || "scan"}`);
    page.setDefaultTimeout(14000);
    let detail = "";
    try {
      detail = String(
        await page.evaluate(async (a) => {
          const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
          const t0 = Date.now();
          const budget = () => Date.now() - t0 < 11000;
          let home = "";
          let away = "";
          let league = a.leagueName || "";
          let bt = 0;
          let origin = "";
          if (a.apiBase && /^https?:\/\//.test(a.apiBase)) origin = a.apiBase.replace(/\/$/, "");
          if (!origin) {
            const entries = performance.getEntriesByType("resource");
            for (let i = entries.length - 1; i >= 0; i--) {
              const name = entries[i].name || "";
              if (name.indexOf("/v1/") < 0) continue;
              try {
                origin = new URL(name).origin;
                break;
              } catch {
                // ignore
              }
            }
          }
          if (origin) {
            const ctrl = new AbortController();
            const timer = setTimeout(() => ctrl.abort(), 2500);
            try {
              const resp = await fetch(origin + "/v1/match/getMatchDetail", {
                method: "POST",
                credentials: "include",
                signal: ctrl.signal,
                headers: { "content-type": "application/json", accept: "application/json" },
                body: JSON.stringify({ languageType: "CMN", matchId: a.matchId, oddsType: 1 }),
              });
              const text = await resp.text();
              if (text && text.trim().charAt(0) !== "<") {
                const json = JSON.parse(text) as {
                  data?: { bt?: number; lg?: { na?: string }; ts?: Array<{ na?: string }> };
                };
                const data = json.data;
                home = (data?.ts?.[0]?.na || "").trim();
                away = (data?.ts?.[1]?.na || "").trim();
                if (data?.lg?.na) league = data.lg.na.trim();
                bt = Number(data?.bt || 0);
              }
            } catch {
              // 接口失败也继续按比赛 ID 点
            } finally {
              clearTimeout(timer);
            }
          }
          const pack = (msg: string) =>
            `${msg}\thome=${home}\taway=${away}\tleague=${league}\tbt=${bt}\tapi=${origin || "none"}`;

          const skipBox = (el: Element | null) => {
            let p: Element | null = el;
            for (let i = 0; i < 8 && p; i++) {
              const cls = String((p as HTMLElement).className || "");
              if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) return true;
              p = p.parentElement;
            }
            return false;
          };
          const clickOddsIn = (root: Element, selection: number): string => {
            const nodes = root.querySelectorAll("div, span");
            const n = Math.min(nodes.length, 80);
            for (let i = 0; i < n; i++) {
              const tx = nodes[i].textContent || "";
              if (tx.length < 8 || tx.length > 80) continue;
              const nums = tx.match(/\d+\.\d{2}/g);
              if (!nums || nums.length !== 3) continue;
              const leaves: HTMLElement[] = [];
              const lw = document.createTreeWalker(nodes[i], NodeFilter.SHOW_TEXT);
              let ls = 0;
              while (lw.nextNode() && ls++ < 24) {
                const v = (lw.currentNode.nodeValue || "").trim();
                const parent = lw.currentNode.parentElement;
                if (/^\d+\.\d{2}$/.test(v) && parent) leaves.push(parent);
              }
              if (leaves.length < 3) continue;
              const index = selection === 2 ? 2 : selection === 3 ? 1 : 0;
              const target = leaves[index] || leaves[0];
              target.click();
              return "clicked=" + (target.textContent || "").trim();
            }
            return "";
          };
          const clickByTeam = (name: string): string => {
            const want = name.replace(/\s+/g, "");
            if (want.length < 2) return "";
            const w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            let steps = 0;
            while (w.nextNode() && steps++ < 6000) {
              const raw = (w.currentNode.nodeValue || "").trim();
              if (raw.length < 2 || raw.length > 24) continue;
              const t = raw.replace(/\s+/g, "");
              if (t !== want && t.indexOf(want) !== 0 && want.indexOf(t) !== 0) continue;
              let el = w.currentNode.parentElement;
              if (!el || !(el as HTMLElement).offsetParent || skipBox(el)) continue;
              let box: Element | null = el;
              for (let up = 0; up < 10 && box; up++) {
                if ((box.textContent || "").length > 420) break;
                const hit = clickOddsIn(box, a.selection);
                if (hit) return hit + " anchor=" + raw;
                box = box.parentElement;
              }
            }
            return "";
          };
          const clickLabel = (want: string): boolean => {
            const compact = want.replace(/\s+/g, "");
            if (compact.length < 2) return false;
            const w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            let steps = 0;
            while (w.nextNode() && steps++ < 5000) {
              const t = (w.currentNode.nodeValue || "").replace(/\s+/g, "");
              if (!t) continue;
              const hit = t === compact || (t.indexOf(compact) >= 0 && t.length <= compact.length + 8);
              if (!hit) continue;
              const el = w.currentNode.parentElement as HTMLElement | null;
              if (!el || !el.offsetParent || skipBox(el)) continue;
              el.click();
              return true;
            }
            return false;
          };
          const clickByMatchId = (): string => {
            const id = String(a.matchId);
            const nodes = document.querySelectorAll("div, li, a");
            const limit = Math.min(nodes.length, 2500);
            for (let i = 0; i < limit; i++) {
              const el = nodes[i] as HTMLElement & { __vue__?: { $props?: Record<string, unknown>; $data?: Record<string, unknown> } };
              let matched = false;
              const vue = el.__vue__;
              const bags = vue ? [vue.$props, vue.$data] : [];
              for (const bag of bags) {
                if (!bag) continue;
                const raw = bag.id || bag.matchId || bag.mid || (bag.match as { id?: unknown } | undefined)?.id;
                if (Number(raw || 0) === a.matchId) matched = true;
              }
              if (!matched) {
                const blob = (el.getAttribute("data-id") || "") + (el.getAttribute("data-mid") || "") + (el.id || "");
                if (blob.indexOf(id) >= 0) matched = true;
              }
              if (!matched) continue;
              let box: HTMLElement | null = el;
              for (let up = 0; up < 8 && box; up++) {
                if ((box.textContent || "").length > 420) break;
                const hit = clickOddsIn(box, a.selection);
                if (hit) return hit + " by=id";
                box = box.parentElement;
              }
            }
            return "";
          };
          const clickMarketLabel = (): string => {
            const label = a.selection === 2 ? "客" : a.selection === 3 ? "和" : "主";
            const w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            let market: HTMLElement | null = null;
            let steps = 0;
            while (w.nextNode() && steps++ < 5000) {
              const t = (w.currentNode.nodeValue || "").trim();
              if (t === "独赢" || t === "全场独赢" || t === "胜平负") {
                market = w.currentNode.parentElement;
                break;
              }
            }
            if (!market) return "";
            let box: HTMLElement | null = market;
            for (let up = 0; up < 8 && box; up++) {
              const tx = box.textContent || "";
              if (tx.indexOf(label) >= 0 && (tx.match(/\d+\.\d{2}/g) || []).length >= 3 && tx.length < 900) {
                const w2 = document.createTreeWalker(box, NodeFilter.SHOW_TEXT);
                while (w2.nextNode()) {
                  const v = (w2.currentNode.nodeValue || "").replace(/\s+/g, "");
                  if (v !== label) continue;
                  let el = w2.currentNode.parentElement as HTMLElement | null;
                  for (let i = 0; i < 4 && el; i++) {
                    const inner = el.textContent || "";
                    if (/\d+\.\d{2}/.test(inner) && inner.length < 28 && el.offsetParent) {
                      el.click();
                      return "clicked=" + inner.trim() + " label=" + label;
                    }
                    el = el.parentElement;
                  }
                }
                const hit = clickOddsIn(box, a.selection);
                if (hit) return hit + " market=" + label;
              }
              box = box.parentElement;
            }
            return "";
          };

          const openList = async (early: boolean) => {
            if (a.leagueId > 0) {
              location.hash =
                "/?sportId=1&type=" + (early ? "5" : "1") + "&leagueId=" + a.leagueId + "&matchId=" + a.matchId;
              await sleep(500);
            }
            clickLabel(early ? "早盘" : "滚球") || (!early && clickLabel("滚球盘"));
            await sleep(300);
            if (league) clickLabel(league);
            await sleep(400);
          };
          const tryClick = (): string => clickByTeam(home) || clickByTeam(away) || clickByMatchId() || clickMarketLabel();

          let hit = "";
          if (home) hit = clickByTeam(home);
          if (!hit && budget()) {
            await openList(bt > Date.now());
            for (let i = 0; i < 4 && !hit && budget(); i++) {
              hit = tryClick();
              if (hit) break;
              window.scrollBy(0, 640);
              await sleep(200);
            }
          }
          if (!hit && budget()) {
            await openList(!(bt > Date.now()));
            for (let i = 0; i < 3 && !hit && budget(); i++) {
              hit = tryClick();
              if (hit) break;
              window.scrollBy(0, 640);
              await sleep(200);
            }
          }
          return pack(hit || "miss");
        }, arg),
      );
    } catch (err) {
      detail = `err ${String(err)}`;
    } finally {
      page.setDefaultTimeout(5000);
    }
    const home = /(?:^|\t)home=([^\t]*)/.exec(detail)?.[1]?.trim() || "";
    const away = /(?:^|\t)away=([^\t]*)/.exec(detail)?.[1]?.trim() || "";
    const league = /(?:^|\t)league=([^\t]*)/.exec(detail)?.[1]?.trim() || "";
    const bt = Number(/(?:^|\t)bt=(\d+)/.exec(detail)?.[1] || 0);
    if (home && away && hasCJK(home)) this.jumpTeamNames.set(req.match_id, [home, away]);
    if (league) this.jumpLeagueNames.set(req.match_id, league);
    if (bt > 0) this.jumpBeginAt.set(req.match_id, bt);
    wlog(`pin done match=${req.match_id} ${detail.slice(0, 220)}`);
    return detail;
  }

  /**
   * 早盘比赛不在滚球列表里。一次页面脚本里点开早盘、联赛、独赢并提交，
   * 避免每次 evaluate 都在 CDP 上排队把 55 秒上限耗光。
   */
  private async placeOnPage(req: FBPlaceBetReq): Promise<string> {
    if (!this.page || req.match_id <= 0) return "err no page";
    const wantId = req.match_id;
    const fetched = await this.resolveNamesForPlace(req);
    if (!fetched) {
      wlog(`jump no team name match=${wantId}`);
      return "no chinese name";
    }
    this.jumpTeamNames.set(wantId, fetched);
    const beginAt = this.jumpBeginAt.get(wantId) || 0;
    const early = beginAt > 0 && beginAt > Date.now();
    const pinOnly = Boolean(req.stop_before_submit);
    if (pinOnly && hasCJK(fetched[0])) {
      const quick = await this.clickOddsByKeyword(req);
      if (quick.startsWith("clicked=")) {
        return `${quick} stopped`;
      }
    }
    const leagueFull = this.jumpLeagueNames.get(wantId) || "";
    const leagueShort = (req.league_name || "").trim();
    const leagues = [...new Set([leagueFull, leagueShort].filter((s) => s.length >= 2))];
    const pause = pinOnly ? 180 : 500;
    if (early) {
      let tab = await this.clickNavTab("早盘");
      if (!tab) {
        await this.clickEarlyMarketTab();
        tab = true;
      }
      wlog(`place tab early=${tab} match=${wantId}`);
      await sleep(pinOnly ? 200 : 700);
    } else {
      const tab = (await this.clickNavTab("滚球")) || (await this.clickNavTab("滚球盘"));
      wlog(`place tab live=${tab} match=${wantId}`);
      await sleep(pause);
    }
    for (const ln of leagues) {
      if (await this.clickLeagueSidebar(ln)) {
        wlog(`place league pre=${ln} match=${wantId}`);
        await sleep(pinOnly ? 120 : 300);
        break;
      }
    }
    if (pinOnly) {
      const kw = await this.clickOddsByKeyword(req);
      if (kw.startsWith("clicked=")) return `${kw} stopped`;
      const row = await this.scrollLeagueListFindMatch(wantId, req.match_name, req.outcome_name);
      if (row && (await this.clickListRow1X2(row, req))) return "clicked=list-row stopped";
      // 快路径没点到再走下面一次 in-page 脚本（prewarm 不走后面长 fallback）
    }
  // 标签/联赛已用 Playwright 点过；页内脚本不再全页 TreeWalker 重复导航（此前可卡 100s+）。
    const navDone = true;
    const stakeText = Number.isInteger(req.stake) ? String(req.stake) : req.stake.toFixed(2);
    const marker = req.selection_type === 2 ? "客" : req.selection_type === 3 ? "和" : "主";
    const arg = JSON.stringify({
      home: fetched[0].trim(),
      away: fetched[1].trim(),
      leagues,
      early,
      navDone,
      stop: Boolean(req.stop_before_submit),
      selection: req.selection_type,
      stake: stakeText,
      marker,
    });
    const result = await this.evalPage(
      `(async (a) => {
        function sleep(ms) { return new Promise(function (r) { setTimeout(r, ms); }); }
        function visible(el) {
          if (!el || !el.offsetParent) return false;
          var p = el;
          for (var i = 0; i < 8 && p; i++) {
            var tag = p.tagName;
            if (tag === "SCRIPT" || tag === "STYLE" || tag === "NOSCRIPT" || tag === "TEXTAREA") return false;
            var cls = String(p.className || "");
            if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) return false;
            p = p.parentElement;
          }
          return true;
        }
        function clickLabel(want, also) {
          if (!want) return "";
          var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
          var steps = 0;
          while (w.nextNode() && steps++ < 5000) {
            var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
            if (!t) continue;
            var hit = t === want || (want.length >= 2 && t.indexOf(want) >= 0 && t.length <= want.length + 14);
            if (!hit && (want === "滚球" || want === "早盘") && t.indexOf(want) >= 0 && t.length <= want.length + 6) hit = true;
            if (!hit) continue;
            var el = w.currentNode.parentElement;
            if (!el || !visible(el)) continue;
            if (also) {
              var box = el;
              var near = false;
              for (var up = 0; up < 5 && box; up++) {
                var tx = (box.textContent || "").replace(/\\s+/g, "");
                if (tx.length > 80) break;
                if (tx.indexOf(also) >= 0) { near = true; break; }
                box = box.parentElement;
              }
              if (!near) continue;
            }
            var target = el;
            var upEl = el;
            for (var i = 0; i < 3 && upEl.parentElement; i++) {
              if (!upEl.parentElement.offsetParent) break;
              var pt = (upEl.parentElement.textContent || "").replace(/\\s+/g, "");
              if (pt.length > want.length + 8) break;
              upEl = upEl.parentElement;
              target = upEl;
            }
            target.click();
            return t;
          }
          return "";
        }
        function firstText(xpath) {
          var r = document.evaluate(xpath, document.body, null, XPathResult.ORDERED_NODE_ITERATOR_TYPE, null);
          for (var i = 0; i < 6; i++) {
            var n = r.iterateNext();
            if (!n) return null;
            var el = n.parentElement;
            if (!el) continue;
            if (xpath.indexOf("投注成功") >= 0 || xpath.indexOf("确认投注") >= 0 || visible(el)) return n;
          }
          return null;
        }
        function hasSuccess() {
          var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
          for (var i = 0; i < 800; i++) {
            if (!w.nextNode()) return false;
            if ((w.currentNode.nodeValue || "").indexOf("投注成功") >= 0) return true;
          }
          return false;
        }
        var closeBtn = document.querySelector(".receipt-title-close-btn");
        if (closeBtn) closeBtn.click();
        for (var c = 0; c < 4 && hasSuccess(); c++) await sleep(150);
        function onEarlyHash() { return location.href.indexOf("type=5") >= 0; }
        var leagueHit = a.navDone ? "pre" : "";
        if (!a.navDone) {
          if (a.early) {
            clickLabel("早盘", "");
            await sleep(400);
            var leagueList = a.leagues && a.leagues.length ? a.leagues : [];
            for (var li = 0; li < leagueList.length && !leagueHit; li++) {
              for (var i = 0; i < 6; i++) {
                leagueHit = clickLabel(leagueList[li], "");
                if (leagueHit) break;
                await sleep(120);
              }
            }
          } else {
            if (!clickLabel("滚球", "")) clickLabel("滚球盘", "");
            await sleep(300);
          }
        }
        function clickOdds() {
          var home = String(a.home || "").replace(/'/g, "");
          var away = String(a.away || "").replace(/'/g, "");
          var node = firstText("//text()[normalize-space(.)='" + home + "' or normalize-space(.)='" + away + "']");
          if (!node || !node.parentElement || !node.parentElement.offsetParent) return "";
          var anchor = node.parentElement;
          var anchorText = (node.nodeValue || "").trim();
          var column = null;
          var box = anchor;
          for (var up = 0; up < 8 && box && !column; up++) {
            var nodes = box.querySelectorAll("div, span");
            var n = nodes.length < 60 ? nodes.length : 60;
            for (var j = 0; j < n; j++) {
              if (nodes[j].children.length < 1 || nodes[j].children.length > 8) continue;
              var tx = nodes[j].textContent || "";
              if (tx.length < 8 || tx.length > 64) continue;
              var nums = tx.match(/\\d+\\.\\d{2}/g);
              if (nums && nums.length === 3) { column = nodes[j]; break; }
            }
            box = box.parentElement;
          }
          if (!column) return "";
          var leaves = [];
          var lw = document.createTreeWalker(column, NodeFilter.SHOW_TEXT);
          var ls = 0;
          while (lw.nextNode() && ls++ < 20) {
            var v = (lw.currentNode.nodeValue || "").trim();
            if (/^\\d+\\.\\d{2}$/.test(v) && lw.currentNode.parentElement) leaves.push(lw.currentNode.parentElement);
          }
          if (leaves.length < 3) return "";
          var index = a.selection === 2 ? 2 : a.selection === 3 ? 1 : 0;
          var target = leaves[index] || leaves[0];
          target.click();
          return "clicked=" + (target.textContent || "").trim() + " anchor=" + anchorText;
        }
        var odds = "";
        var oddsTries = 4;
        for (var k = 0; k < oddsTries; k++) {
          odds = clickOdds();
          if (odds) break;
          await sleep(200);
        }
        if (!odds && !a.early && a.leagues && a.leagues.length) {
          for (var lx = 0; lx < a.leagues.length && !leagueHit; lx++) {
            leagueHit = clickLabel(a.leagues[lx], "");
          }
          if (leagueHit) {
            for (var k2 = 0; k2 < 6; k2++) {
              odds = clickOdds();
              if (odds) break;
              await sleep(200);
            }
          }
        }
        if (!odds) return "miss league=" + (leagueHit || "no") + " early=" + (a.early ? "1" : "0") + " names=" + a.home + "|" + a.away;
        if (a.stop) return odds + " stopped";
        await sleep(80);
        function findSlip() {
          var node = firstText("//text()[normalize-space(.)='确认投注']");
          if (!node || !node.parentElement) return null;
          var btn = node.parentElement;
          var box = btn;
          var text = "";
          for (var up = 0; up < 8 && box; up++) {
            var tx = box.textContent || "";
            if (tx.length > 700) break;
            if (tx.indexOf("独赢") >= 0) { text = tx; break; }
            box = box.parentElement;
          }
          if (!text) return null;
          return { btn: btn, box: box, text: text };
        }
        var slip = null;
        for (var s = 0; s < 8; s++) {
          slip = findSlip();
          if (slip) break;
          await sleep(120);
        }
        if (!slip) return odds + " submit=nobtn";
        if (slip.text.indexOf(a.marker) < 0) return odds + " submit=nomark";
        var input = slip.box.querySelector("input");
        if (input) {
          var desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value");
          if (desc && desc.set) desc.set.call(input, a.stake);
          else input.value = a.stake;
          input.dispatchEvent(new InputEvent("input", { bubbles: true, data: a.stake, inputType: "insertText" }));
        }
        slip.btn.click();
        for (var r = 0; r < 10; r++) {
          if (hasSuccess()) return "yes";
          await sleep(150);
        }
        return odds + " submit=no";
      })(${arg})`,
      pinOnly ? 5000 : 8000,
    );
    if (result === "yes" || result.startsWith("clicked=") || result.includes("stopped")) {
      return result;
    }
    if (pinOnly) {
      return result.includes("clicked=") ? result : "miss pin odds";
    }
    wlog(`placeOnPage fallback match=${wantId} was=${result}`);
    let row = await this.scrollLeagueListFindMatch(wantId, req.match_name, req.outcome_name);
    if (!row && this.page) {
      for (let i = 0; i < 5 && !row; i++) {
        await this.page.mouse.wheel(0, 620);
        await sleep(220);
        row = await this.scrollLeagueListFindMatch(wantId, req.match_name, req.outcome_name);
      }
    }
    if (row && (await this.clickListRow1X2(row, req))) {
      return "clicked=list-row";
    }
    let kw = await this.clickOddsByKeyword(req);
    if (kw.startsWith("clicked=")) return kw;
    if (!early) {
      await this.clickNavTab("早盘");
      await sleep(500);
      for (const ln of leagues) {
        if (await this.clickLeagueSidebar(ln)) {
          wlog(`place early retry league=${ln}`);
          await sleep(300);
          break;
        }
      }
      row = await this.scrollLeagueListFindMatch(wantId, req.match_name, req.outcome_name);
      if (row && (await this.clickListRow1X2(row, req))) return "clicked=list-row-early";
      kw = await this.clickOddsByKeyword(req);
      if (kw.startsWith("clicked=")) return kw;
    }
    return result;
  }

  /** 地址栏 matchId 换不了当前列表。用中文队名搜索再点开。 */
  private async jumpToMatch(req: FBPlaceBetReq): Promise<void> {
    if (!this.page || req.match_id <= 0) return;
    const wantId = req.match_id;
    const known = this.jumpTeamNames.get(wantId) || this.teamsFromRecentMatchDetail(wantId);
    const fetched = known || (await this.fetchChineseNames(wantId));
    if (!fetched) {
      wlog(`jump no chinese name match=${wantId}`);
      return;
    }
    this.jumpTeamNames.set(wantId, fetched);
    const beginAt = this.jumpBeginAt.get(wantId) || 0;
    if (beginAt > Date.now() + 30 * 60 * 1000) {
      const tab = await this.clickExactText("早盘");
      wlog(`jump early tab=${tab} match=${wantId}`);
      await sleep(1200);
    }
    const leagueKw = this.jumpLeagueNames.get(wantId) || "";
    if (leagueKw) {
      const league = await this.clickExactText(leagueKw);
      wlog(`jump league=${league} match=${wantId}`);
      await sleep(700);
    }
    wlog(`jump names=${fetched.join("|")} match=${wantId} url=${this.page.url()}`);
  }

  /** 点页面上的短文字。不点搜索框，搜索框的 click 会把主线程卡住。 */
  private async clickExactText(label: string, opts?: { maxMs?: number }): Promise<string> {
    const maxMs = Math.min(4000, Math.max(200, opts?.maxMs ?? 350));
    return this.evalPage(
      `(() => {
        var want = ${JSON.stringify(label)};
        var budget = ${maxMs};
        var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        var n = 0;
        var t0 = Date.now();
        while (w.nextNode() && n++ < 8000) {
          if ((n & 127) === 0 && Date.now() - t0 > budget) break;
          var t = (w.currentNode.nodeValue || "").replace(/\\s+/g, "");
          if (!t) continue;
          var hit = t === want;
          if (!hit && (want === "滚球" || want === "早盘" || want === "滚球盘")) {
            hit = t.indexOf(want) >= 0 && t.length <= want.length + 6;
          }
          if (!hit && want.length >= 2) {
            hit = t.indexOf(want) >= 0 && t.length <= want.length + 14;
          }
          if (!hit) continue;
          var el = w.currentNode.parentElement;
          if (!el) continue;
          var skip = false;
          var p = el;
          for (var up = 0; up < 8 && p; up++) {
            var tag = p.tagName;
            if (tag === "SCRIPT" || tag === "STYLE" || tag === "NOSCRIPT" || tag === "TEXTAREA") { skip = true; break; }
            var cls = String(p.className || "");
            if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) { skip = true; break; }
            p = p.parentElement;
          }
          if (skip || !el.offsetParent) continue;
          var target = el;
          var upEl = el;
          for (var i = 0; i < 3 && upEl.parentElement; i++) {
            if (!upEl.parentElement.offsetParent) break;
            var pt = (upEl.parentElement.textContent || "").replace(/\\s+/g, "");
            if (pt.length > want.length + 16) break;
            upEl = upEl.parentElement;
            target = upEl;
          }
          target.click();
          return "clicked " + t;
        }
        return "miss " + want;
      })()`,
      maxMs + 800,
    );
  }

  private async clickOddsOnMatch(req: FBPlaceBetReq): Promise<string> {
    let detail = await this.clickOddsByKeyword(req);
    if (detail.startsWith("clicked=") || !this.page) return detail;
    await sleep(700);
    detail = await this.clickOddsByKeyword(req);
    wlog(`click retry ${detail}`);
    return detail;
  }

  private async clickOddsByKeyword(req: FBPlaceBetReq): Promise<string> {
    if (!this.page) return "err no page";
    const kws = this.searchKeywords(req.match_id, req.match_name, req.outcome_name).filter((k) => k.length >= 2);
    wlog(`click keys=${kws.join("|")} match=${req.match_id}`);
    // 不读坐标、不全页 layout。列表独赢在文档顺序里是前三个赔率：主、客、和。
    const clickScript = `({keys, selection}) => {
      var t0 = Date.now();
      var want = (keys || []).filter(function (k) { return k && String(k).length >= 2; });
      var anchor = null;
      var anchorText = "";
      var scan = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
      var seen = 0;
      while (scan.nextNode() && seen++ < 8000 && !anchor) {
        if ((seen & 127) === 0 && Date.now() - t0 > 2200) break;
        var raw = scan.currentNode.nodeValue || "";
        if (raw.length < 2 || raw.length > 24) continue;
        var t = raw.trim();
        if (t.length < 2 || t.length > 18) continue;
        var needle = "";
        if (want.length >= 2 && t.indexOf(want[0]) >= 0 && t.indexOf(want[1]) >= 0) needle = want[0];
        else for (var k = 0; k < want.length; k++) if (t === want[k]) { needle = want[k]; break; }
        if (!needle) continue;
        var el = scan.currentNode.parentElement;
        if (!el) continue;
        var skip = false;
        var p = el;
        for (var up = 0; up < 8 && p; up++) {
          var cls = String(p.className || "");
          if (cls.indexOf("menu-bet") >= 0 || cls.indexOf("betting") >= 0) { skip = true; break; }
          p = p.parentElement;
        }
        if (skip) continue;
        anchor = el;
        anchorText = t;
      }
      if (!anchor) return "miss anchor keys=" + want.join("|") + " ms=" + (Date.now() - t0);
      var column = null;
      var box = anchor;
      for (var up = 0; up < 8 && box && !column; up++) {
        var nodes = box.querySelectorAll("div, span");
        var n = nodes.length < 60 ? nodes.length : 60;
        for (var i = 0; i < n; i++) {
          if (nodes[i].children.length < 1 || nodes[i].children.length > 8) continue;
          var tx = nodes[i].textContent || "";
          if (tx.length < 8 || tx.length > 64) continue;
          var nums = tx.match(/\\d+\\.\\d{2}/g);
          if (nums && nums.length === 3) { column = nodes[i]; break; }
        }
        box = box.parentElement;
      }
      if (!column) return "miss col anchor=" + anchorText + " ms=" + (Date.now() - t0);
      var leaves = [];
      var lw = document.createTreeWalker(column, NodeFilter.SHOW_TEXT);
      var ls = 0;
      while (lw.nextNode() && ls++ < 20) {
        var v = (lw.currentNode.nodeValue || "").trim();
        if (/^\\d+\\.\\d{2}$/.test(v) && lw.currentNode.parentElement) leaves.push(lw.currentNode.parentElement);
      }
      if (leaves.length < 3) return "miss odds=" + leaves.length + " anchor=" + anchorText + " ms=" + (Date.now() - t0);
      // 这一列在文档里的顺序是主、和、客，画面上才排成主、客、和。
      var index = selection === 2 ? 2 : selection === 3 ? 1 : 0;
      var target = leaves[index] || leaves[0];
      target.click();
      return "clicked=odds=" + (target.textContent || "").trim() + " sel=" + selection + " anchor=" + anchorText + " ms=" + (Date.now() - t0);
    }`;
    const argJson = JSON.stringify({ keys: kws, selection: req.selection_type });
    const detail = await this.evalPage(`(${clickScript})(${argJson})`, 4000);
    wlog(`clickOddsByKeyword result=${detail}`);
    if (!detail.startsWith("clicked=")) return detail || "miss";
    await sleep(350);
    return detail;
  }

  private async clickListRow1X2(row: Locator, req: FBPlaceBetReq): Promise<boolean> {
    if (!this.page) return false;
    const [home, away] = this.resolveTeamPair(req.match_id, req.match_name);
    const [enHome, enAway] = splitMatchTeams(req.match_name);
    let lineKw = "";
    if (req.selection_type === 1) lineKw = (home || enHome).split(/\s+/)[0] || "";
    else if (req.selection_type === 2) lineKw = (away || enAway).split(/\s+/)[0] || "";
    else if (req.selection_type === 3) lineKw = "和";
    const oddsSel = FBBrowserWorker.ODDS_CELL_SEL;

    if (lineKw) {
      const line = row
        .locator("div, tr, li, span")
        .filter({ hasText: lineKw })
        .filter({ has: this.page.locator(oddsSel) })
        .first();
      if (await line.isVisible({ timeout: 500 }).catch(() => false)) {
        const cell = line.locator(oddsSel).first();
        await cell.scrollIntoViewIfNeeded().catch(() => {});
        await cell.click({ delay: jitter(25, 60), force: true, timeout: 3000 }).catch(() => {});
        await sleep(300);
        if ((await this.betSlipItemCount()) > 0) return true;
      }
    }

    // 热门/早盘列表独赢列自上而下：主、客、和
    const idx = req.selection_type === 1 ? 0 : req.selection_type === 2 ? 1 : req.selection_type === 3 ? 2 : -1;
    if (idx >= 0) {
      const cell = row.locator(oddsSel).nth(idx);
      if (await cell.isVisible({ timeout: 800 }).catch(() => false)) {
        await cell.scrollIntoViewIfNeeded().catch(() => {});
        await cell.click({ delay: jitter(25, 60), force: true, timeout: 3000 });
        await sleep(300);
        if ((await this.betSlipItemCount()) > 0) return true;
      }
    }
    return false;
  }

  private async clickSelectionOdds(req: FBPlaceBetReq, matchRow: Locator | null): Promise<boolean> {
    if (!this.page) return false;

    await this.dismissBlockingOverlays();

    // Strategy 1: 列表行点独赢，不要点队名（点队名会打开右侧让球详情，注单栏是空的）
    if (matchRow && (await matchRow.isVisible({ timeout: 800 }).catch(() => false))) {
      if (await this.clickListRow1X2(matchRow, req)) return true;
    }

    // Strategy 2: Match detail panel — 独赢 (1X2)
    if (await this.click1X2OnDetailPage(req)) {
      return true;
    }

    // Strategy 3: Calibrated custom selector template in config/selectors.json
    const customTpl = this.selectors.selectors.customOddsButtonTemplate.trim();
    if (customTpl) {
      const sel = customTpl
        .replaceAll("{matchId}", String(req.match_id))
        .replaceAll("{marketId}", String(req.market_id))
        .replaceAll("{selectionType}", String(req.selection_type));
      const btn = this.page.locator(sel).first();
      if (await btn.isVisible({ timeout: 1500 }).catch(() => false)) {
        await btn.click({ delay: jitter(25, 65) });
        return true;
      }
    }

    return false;
  }

  /** 右侧注单栏滚入视口（VNC 里才能看到金额框）；并关掉搜索抽屉遮挡。 */
  private async ensureBetSlipVisible(): Promise<void> {
    if (!this.page) return;
    await this.dismissBlockingOverlays();
    const slip = this.page.locator(".menu-betting-box").first();
    if (await slip.count().catch(() => 0)) {
      await slip.scrollIntoViewIfNeeded().catch(() => {});
      await sleep(150);
    }
  }

  /** 注单栏默认可能是「串关」；未切到单注时金额输入框不出现。 */
  private async ensureSingleBetTab(): Promise<void> {
    if (!this.page) return;
    const tabs = this.selectors.selectors.singleTab || [];
    const tab = await this.firstVisible(tabs, 800);
    if (!tab) return;
    const ariaSelected = await tab.getAttribute("aria-selected").catch(() => null);
    const cls = (await tab.getAttribute("class").catch(() => "")) || "";
    if (ariaSelected === "true" || /active|selected|is-active/i.test(cls)) {
      return;
    }
    await tab.click({ delay: jitter(15, 40) }).catch(() => {});
    await sleep(220);
  }

  private async fillStakeInput(stake: number): Promise<boolean> {
    if (!this.page) return false;
    const stakeText = Number.isInteger(stake) ? String(stake) : stake.toFixed(2);
    const typed = await Promise.race([
      this.page.evaluate((text) => {
        const input = document.querySelector(
          ".menu-betting-box .amount-input-box input.input-value, .menu-betting-box input",
        ) as HTMLInputElement | null;
        if (!input) return "";
        input.focus();
        input.value = text;
        input.dispatchEvent(new Event("input", { bubbles: true }));
        input.dispatchEvent(new Event("change", { bubbles: true }));
        return input.value;
      }, stakeText),
      sleep(1200).then(() => ""),
    ]).catch(() => "");
    if (this.stakeInputMatches(stake, typed)) return true;

    const slip = this.page.locator(".menu-betting-box").first();
    await slip.scrollIntoViewIfNeeded().catch(() => {});

    const input = await this.firstVisible(this.selectors.selectors.stakeInput, 2500);
    if (!input) return false;

    await input.scrollIntoViewIfNeeded().catch(() => {});
    await input.click({ delay: jitter(20, 45) });
    await this.page.keyboard.press(process.platform === "darwin" ? "Meta+A" : "Control+A");
    await this.page.keyboard.press("Backspace");
    await this.page.keyboard.type(stakeText, { delay: jitter(30, 65) });
    await sleep(120);

    let actual = (await input.inputValue().catch(() => "")).trim();
    if (!this.stakeInputMatches(stake, actual)) {
      await input.fill(stakeText).catch(() => {});
      await sleep(100);
      actual = (await input.inputValue().catch(() => "")).trim();
    }
    return this.stakeInputMatches(stake, actual);
  }

  private stakeInputMatches(want: number, raw: string): boolean {
    const got = Number(String(raw).replace(/,/g, ""));
    if (!Number.isFinite(got)) return false;
    return Math.abs(got - want) < 0.011;
  }
}
