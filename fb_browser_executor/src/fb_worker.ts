import fs from "node:fs";
import type { BrowserContext, Locator, Page } from "patchright";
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
  FBPrewarmReq,
  SniffRecord,
  WorkerState,
} from "./types.js";

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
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
  private sniffer: CDPSniffer;
  private forensics: ForensicsStore;

  private state: WorkerState = "BOOTING";
  private busy = false;
  /** 串行化 prewarm / place-bet，避免多场比赛同时操作同一 Chrome profile。 */
  private opTail: Promise<void> = Promise.resolve();

  private runSerialized<T>(fn: () => Promise<T>): Promise<T> {
    const run = this.opTail.then(() => fn());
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
  private homePage: Page | null = null;
  private matchTabs = new Map<number, { page: Page; leagueId: number; lastUsedMs: number }>();

  private idempotencyMap = new Map<string, FBPlaceBetResp>();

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
      match_tabs: this.matchTabs.size,
      match_tab_ids: [...this.matchTabs.keys()].sort((a, b) => a - b),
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
    ];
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
    this.page = this.context.pages()[0] || (await this.context.newPage());
    this.homePage = this.page;
    await this.bindPageRoutes(this.page);

    console.log(`[fb-worker] navigating to ${this.selectors.baseUrl}`);
    await this.page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 30000 });
    await this.page.locator(".menu-user").first().waitFor({ state: "visible", timeout: 20000 }).catch(() => {});
    await sleep(800);
    await this.refreshSessionState();

    this.watchdogTimer = setInterval(() => {
      if (!this.busy) {
        void (async () => {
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
      this.homePage = null;
      this.matchTabs.clear();
    }
  }

  private async bindPageRoutes(page: Page): Promise<void> {
    if (this.selectors.blockResourcePatterns.length > 0) {
      for (const pat of this.selectors.blockResourcePatterns) {
        await page.route(pat, (route) => route.abort()).catch(() => {});
      }
    }
    this.sniffer.attach(page);
  }

  private async ensureMatchTab(matchId: number, leagueId = 0): Promise<Page> {
    if (!this.context) throw new Error("browser context not initialized");
    let slot = this.matchTabs.get(matchId);
    if (slot && !slot.page.isClosed()) {
      slot.lastUsedMs = Date.now();
      if (leagueId > 0) slot.leagueId = leagueId;
      return slot.page;
    }
    while (this.matchTabs.size >= this.cfg.maxMatchTabs) {
      this.evictOldestMatchTab();
    }
    const page = await this.context.newPage();
    await this.bindPageRoutes(page);
    let opened = false;
    if (leagueId > 0) {
      const tpl = this.selectors.matchUrlTemplates.find((t) => t.includes("{matchId}") && t.includes("{leagueId}"));
      if (tpl) {
        const targetUrl = tpl.replace("{leagueId}", String(leagueId)).replace("{matchId}", String(matchId));
        await page.goto(targetUrl, { waitUntil: "domcontentloaded", timeout: 20000 }).catch(() => {});
        const ok = await this.waitForMatchDetailApi(matchId, 8000);
        opened = ok;
      }
      if (!opened) {
        const listTpl = this.selectors.matchUrlTemplates.find((t) => t.includes("{leagueId}") && !t.includes("{matchId}"));
        if (listTpl) {
          const targetUrl = listTpl.replace("{leagueId}", String(leagueId));
          await page.goto(targetUrl, { waitUntil: "domcontentloaded", timeout: 20000 }).catch(() => {});
          await sleep(800);
          opened = true;
        }
      }
    }
    if (!opened) {
      await page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 20000 }).catch(() => {});
    }
    slot = { page, leagueId, lastUsedMs: Date.now() };
    this.matchTabs.set(matchId, slot);
    return page;
  }

  private evictOldestMatchTab(): void {
    let oldestId = 0;
    let oldestMs = Number.POSITIVE_INFINITY;
    for (const [id, slot] of this.matchTabs) {
      if (slot.lastUsedMs < oldestMs) {
        oldestMs = slot.lastUsedMs;
        oldestId = id;
      }
    }
    if (!oldestId) return;
    const slot = this.matchTabs.get(oldestId);
    this.matchTabs.delete(oldestId);
    if (slot && !slot.page.isClosed()) {
      void slot.page.close().catch(() => {});
    }
    if (this.activeMatchId === oldestId) {
      this.activeMatchId = 0;
    }
  }

  private async activateMatchTab(matchId: number, leagueId?: number): Promise<void> {
    const lid = leagueId && leagueId > 0 ? leagueId : this.matchTabs.get(matchId)?.leagueId || 0;
    const page = await this.ensureMatchTab(matchId, lid);
    await page.bringToFront();
    this.page = page;
    this.activeMatchId = matchId;
  }

  /** 回到首页并关闭比赛 tab，避免未登录时停在联赛深链白屏。 */
  async goHome(): Promise<{ ok: boolean; logged_in: boolean; url: string; reason?: string }> {
    if (!this.context) {
      return { ok: false, logged_in: false, url: "", reason: "browser not initialized" };
    }
    if (this.busy) {
      return { ok: false, logged_in: this.loggedIn, url: this.page?.url() || "", reason: "worker busy" };
    }
    try {
      const prevUrl = this.page?.url() || "";
      if (this.loggedIn && this.page === this.homePage && !prevUrl.includes("leagueId=")) {
        return { ok: true, logged_in: true, url: prevUrl };
      }

      for (const [, slot] of this.matchTabs) {
        if (!slot.page.isClosed()) {
          await slot.page.close().catch(() => {});
        }
      }
      this.matchTabs.clear();
      this.activeMatchId = 0;

      let page = this.homePage;
      if (!page || page.isClosed()) {
        page = this.context.pages()[0] || (await this.context.newPage());
        this.homePage = page;
        await this.bindPageRoutes(page);
      }
      this.page = page;
      await page.bringToFront();
      if (!page.url().includes("fb.vip")) {
        await page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 30000 });
      } else if (!page.url().includes("#/")) {
        await page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 30000 });
      } else if (page.url().includes("leagueId=") || page.url().includes("type=5")) {
        await page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 30000 });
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
    return this.runSerialized(() => this.prewarmInner(req));
  }

  private async prewarmInner(req: FBPrewarmReq): Promise<{ ok: boolean; url: string; reason?: string }> {
    if (this.busy) {
      return { ok: false, url: this.page?.url() || "", reason: "worker busy (place-bet in progress)" };
    }
    if (!this.context) return { ok: false, url: "", reason: "page not initialized" };
    try {
      if (!(await this.ensureHomeSession())) {
        return {
          ok: false,
          url: this.page?.url() || this.selectors.baseUrl,
          reason: "NEED_AUTH: open fb.vip home in noVNC and log in once",
        };
      }
      await this.activateMatchTab(req.match_id, req.league_id);
      let row = await this.navigateToMatch(req.match_id, req.league_id, req.match_name, req.outcome_name);
      const detailOk = await this.isOnMatchDetail(req.match_id, req.match_name);
      const urlOk = (this.page?.url() || "").includes(`matchId=${req.match_id}`);
      if (!detailOk && !urlOk) {
        return {
          ok: false,
          url: this.page?.url() || "",
          reason: `match ${req.match_id} detail not open after navigation (league=${req.league_id || 0})`,
        };
      }
      if (!row) {
        row = (await this.matchDetailLocator()) || (this.page ? this.page.locator("body") : null);
      }
      if (!row) {
        return { ok: false, url: "", reason: "page not initialized after navigation" };
      }
      let pinSel = req.selection_type;
      if (!pinSel || pinSel < 1 || pinSel > 3) {
        pinSel = 1;
      }
      if (req.pin_selection) {
        await this.clearBetSlip();
        const pinReq: FBPlaceBetReq = {
          client_order_id: `prewarm_${req.match_id}_${pinSel}`,
          match_id: req.match_id,
          market_id: req.market_id || 0,
          market_type: 1005,
          period: 1001,
          selection_type: pinSel,
          stake: 1,
          expected_odds: 1.01,
          min_odds: 0,
          match_name: req.match_name,
          outcome_name: req.outcome_name,
          league_name: req.league_name,
          league_id: req.league_id,
          dry_run: true,
        };
        const pinned = await this.clickSelectionOdds(pinReq, row);
        await this.ensureSingleBetTab();
        await this.ensureBetSlipVisible();
        if (!pinned || (await this.betSlipItemCount()) < 1) {
          return {
            ok: false,
            url: this.page?.url() || "",
            reason: `prewarm pin failed (1X2 not in bet slip, match=${req.match_id})`,
          };
        }
      }
      return { ok: true, url: this.page?.url() || "" };
    } catch (err) {
      return { ok: false, url: this.page?.url() || "", reason: String(err) };
    }
  }

  async placeBet(req: FBPlaceBetReq): Promise<FBPlaceBetResp> {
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

    if (!this.page || this.state === "BOOTING") {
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

    try {
      await this.activateMatchTab(req.match_id, req.league_id);

      // Stage 2: session + optional stake-only fast path (match tab prewarmed / 注单已定位)
      await this.refreshSessionState();
      if (!this.loggedIn && !req.dry_run) {
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "NOT_LOGGED_IN",
          reject_reason: "FB session is not logged in",
        });
      }

      await this.dismissBlockingOverlays();

      let betSlipVerify = await this.readBetSlipVerify();
      const slipReady =
        betSlipVerify &&
        betSlipVerify.item_count === 1 &&
        this.betSlipMatchesReq(req, betSlipVerify);

      let liveQuote: FBLiveQuoteSnap | undefined;
      let quoteRec: SniffRecord | null = null;

      if (slipReady) {
        timing.nav_done_ms = recvMs;
        await this.ensureSingleBetTab();
        betSlipVerify = (await this.readBetSlipVerify()) || betSlipVerify;
        timing.quote_verified_ms = Date.now();
      } else {
        await this.clearBetSlip();
        await this.dismissBlockingOverlays();

        // Stage 3: navigate only on this match tab (skip if row already on screen)
        const matchRow = await this.navigateToMatch(req.match_id, req.league_id, req.match_name, req.outcome_name);
        timing.nav_done_ms = Date.now();

        if (Date.now() > deadlineAt) {
          return await this.failWithScreenshot(req, timing, "REJECTED_PRECHECK", "DEADLINE_EXCEEDED", "timeout after navigation");
        }

        // Stage 4: Click 1X2 odds
        const quotePromise = this.sniffer.waitFor("quote", 400).catch(() => null);
        const clicked = await this.clickSelectionOdds(req, matchRow);
        if (!clicked) {
          return await this.failWithScreenshot(
            req,
            timing,
            "REJECTED_PRECHECK",
            "ODDS_BUTTON_NOT_FOUND",
            `could not locate 1X2 odds button (match=${req.match_name || req.match_id}, selection=${req.selection_type})`,
          );
        }

        await this.page
          .locator(".menu-betting-box .straight-bet-item-info")
          .first()
          .waitFor({ state: "visible", timeout: 3000 })
          .catch(() => {});

        await this.ensureSingleBetTab();

        const [qRec, slip] = await Promise.all([
          Promise.race([quotePromise, sleep(200).then(() => null)]),
          this.readBetSlipVerify(),
        ]);
        quoteRec = qRec;
        betSlipVerify = slip;
        if (quoteRec) {
          liveQuote = extractFBLiveQuote(quoteRec, req.market_id, req.selection_type) ?? undefined;
        }
        timing.quote_verified_ms = Date.now();
      }

      // Hard verification 1: BetSlip DOM readback (guarantees exact match + 独赢 + 主/客/和 + single item!)
      if (!betSlipVerify || betSlipVerify.item_count === 0) {
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "BETSLIP_EMPTY",
          "clicked odds button but BetSlip did not open with a selection",
          liveQuote,
          betSlipVerify ?? undefined,
        );
      }
      if (betSlipVerify.item_count > 1) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "MULTI_SLIP_ABORT",
          `betslip has ${betSlipVerify.item_count} items, refusing parlay`,
          liveQuote,
          betSlipVerify,
        );
      }

      const [homeTeam, awayTeam] = this.resolveTeamPair(req.match_id, req.match_name);
      const [enHome, enAway] = splitMatchTeams(req.match_name);
      const matchOk =
        !betSlipVerify.match_text ||
        (homeTeam && betSlipVerify.match_text.includes(homeTeam)) ||
        (awayTeam && betSlipVerify.match_text.includes(awayTeam)) ||
        (enHome && betSlipVerify.match_text.includes(enHome)) ||
        (enAway && betSlipVerify.match_text.includes(enAway));
      if (homeTeam && !matchOk) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "MATCH_MISMATCH",
          `betslip match="${betSlipVerify.match_text}" does not match expected="${req.match_name}"`,
          liveQuote,
          betSlipVerify,
        );
      }

      // Guard against Esports / Virtual Soccer colliding with real leagues (abbrev vs full name is OK).
      if (req.league_name && betSlipVerify.league_text) {
        const wantLeague = req.league_name.trim();
        const gotLeague = betSlipVerify.league_text.trim();
        const virtualRe = /EAFC|FIFA|电竞|虚拟|VS-FB|eSoccer/i;
        const leagueConflict = virtualRe.test(gotLeague) && !virtualRe.test(wantLeague);
        if (leagueConflict) {
          await this.clearBetSlip();
          return await this.failWithScreenshot(
            req,
            timing,
            "REJECTED_PRECHECK",
            "LEAGUE_MISMATCH",
            `betslip league="${gotLeague}" conflicts with expected="${wantLeague}"`,
            liveQuote,
            betSlipVerify,
          );
        }
      }

      const wantOptKeywords = expectedOptionKeywords(req.selection_type);
      if (wantOptKeywords.length > 0 && betSlipVerify.option_text) {
        const optMatched = wantOptKeywords.some((kw) => betSlipVerify.option_text.includes(kw));
        if (!optMatched) {
          await this.clearBetSlip();
          return await this.failWithScreenshot(
            req,
            timing,
            "REJECTED_PRECHECK",
            "SELECTION_MISMATCH",
            `betslip option="${betSlipVerify.option_text}", want selection_type=${req.selection_type}`,
            liveQuote,
            betSlipVerify,
          );
        }
      }

      const effectiveOdds = liveQuote?.odds || betSlipVerify.odds;
      const effectiveMinStake = liveQuote?.min_stake || betSlipVerify.min_stake;
      const effectiveMaxStake = liveQuote?.max_stake || betSlipVerify.max_stake;

      if (liveQuote && liveQuote.sale_status !== 1) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "MARKET_SUSPENDED",
          `sale_status=${liveQuote.sale_status}`,
          liveQuote,
          betSlipVerify,
        );
      }
      if (req.min_odds > 0 && effectiveOdds > 0 && effectiveOdds < req.min_odds) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "ODDS_BELOW_MIN",
          `live_odds=${effectiveOdds} < min_odds=${req.min_odds}`,
          liveQuote,
          betSlipVerify,
        );
      }
      if (effectiveMinStake > 0 && req.stake < effectiveMinStake) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "STAKE_BELOW_MIN",
          `stake=${req.stake} < min_stake=${effectiveMinStake}`,
          liveQuote,
          betSlipVerify,
        );
      }
      if (effectiveMaxStake > 0 && req.stake > effectiveMaxStake) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "STAKE_ABOVE_MAX",
          `stake=${req.stake} > max_stake=${effectiveMaxStake}`,
          liveQuote,
          betSlipVerify,
        );
      }

      // Stage 5: Fill stake with real keyboard events
      const stakeOk = await this.fillStakeInput(req.stake);
      if (!stakeOk) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "STAKE_INPUT_FAILED",
          "failed to locate or verify stake input in betslip",
          liveQuote,
          betSlipVerify,
        );
      }

      // Stage 6A: Dry-run stops before submit — except on fb.vip (FB 自带模拟盘，策略 dry_run 仍点确认投注).
      const pageUrl = this.page.url();
      const deferSubmit = Boolean(req.dry_run) && !this.isFbVipHost(pageUrl);
      if (deferSubmit) {
        await sleep(180);
        const screenshot = await this.forensics.captureScreenshot(this.page, req.client_order_id, "dryrun");
        await this.clearBetSlip();
        return this.finish(req, timing, {
          status: "DRY_RUN_READY",
          platform_order_id: "",
          accepted_odds: effectiveOdds || req.expected_odds,
          accepted_stake: req.stake,
          live_quote: liveQuote,
          betslip_verify: betSlipVerify,
          screenshot_path: screenshot,
        });
      }

      await this.refreshSessionState();
      if (!this.loggedIn) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "NOT_LOGGED_IN",
          "FB session is not logged in (submit on fb.vip requires login)",
          liveQuote,
          betSlipVerify,
        );
      }

      if (Date.now() > deadlineAt) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "DEADLINE_EXCEEDED",
          "timeout before clicking submit",
          liveQuote,
          betSlipVerify,
        );
      }

      // Stage 6B: Live Submit — race CDP real HTTP response AND .betting-receipt DOM confirmation
      const remainingMs = Math.max(2000, deadlineAt - Date.now());
      const betRespPromise = this.sniffer.waitFor("bet", remainingMs).catch(() => null);
      const receiptDomPromise = this.waitForBetReceiptDom(remainingMs);

      const submitBtn = await this.firstVisible(this.selectors.selectors.submitButton, 1200);
      if (!submitBtn) {
        await this.clearBetSlip();
        return await this.failWithScreenshot(
          req,
          timing,
          "REJECTED_PRECHECK",
          "SUBMIT_BUTTON_NOT_FOUND",
          "could not find .submit-btn in betslip",
          liveQuote,
          betSlipVerify,
        );
      }

      timing.submit_click_ms = Date.now();
      await submitBtn.click({ delay: jitter(25, 65) });

      const firstHit = await Promise.race([
        betRespPromise.then((rec) => (rec ? ({ kind: "http" as const, rec }) : null)),
        receiptDomPromise.then((dom) => (dom ? ({ kind: "dom" as const, dom }) : null)),
      ]);

      // If DOM receipt appeared first, give real HTTP response a brief 350ms window so live-money sites still prefer HTTP orderId
      let betRec = firstHit?.kind === "http" ? firstHit.rec : null;
      if (!betRec && firstHit?.kind === "dom") {
        betRec = await Promise.race([betRespPromise, sleep(350).then(() => null)]);
      }
      timing.exchange_ms = Date.now();

      if (betRec) {
        const parsed = parseFBBetSubmitResponse(betRec, req.stake, effectiveOdds || req.expected_odds);
        const screenshot = await this.forensics.captureScreenshot(
          this.page,
          req.client_order_id,
          parsed.status.toLowerCase(),
        );
        await this.clearBetSlip();
        return this.finish(req, timing, {
          status: parsed.status,
          platform_order_id: parsed.platformOrderId,
          accepted_odds: parsed.acceptedOdds,
          accepted_stake: parsed.acceptedStake,
          reject_code: parsed.rejectCode || undefined,
          reject_reason: parsed.rejectReason || undefined,
          live_quote: liveQuote,
          betslip_verify: betSlipVerify,
          screenshot_path: screenshot,
        });
      }

      if (firstHit?.kind === "dom") {
        const dom = firstHit.dom;
        const screenshot = await this.forensics.captureScreenshot(
          this.page,
          req.client_order_id,
          dom.status.toLowerCase(),
        );
        await this.clearBetSlip();
        return this.finish(req, timing, {
          status: dom.status,
          platform_order_id: dom.status === "CONFIRMED" ? `DOM_${req.client_order_id}` : "",
          accepted_odds: dom.acceptedOdds || effectiveOdds || req.expected_odds,
          accepted_stake: dom.acceptedStake || req.stake,
          reject_code: dom.status === "CONFIRMED" ? undefined : "DOM_RECEIPT_NON_SUCCESS",
          reject_reason: dom.status === "CONFIRMED" ? undefined : dom.titleText,
          live_quote: liveQuote,
          betslip_verify: betSlipVerify,
          screenshot_path: screenshot,
        });
      }

      return await this.failWithScreenshot(
        req,
        timing,
        "UNKNOWN",
        "BET_RESPONSE_TIMEOUT",
        "clicked submit but neither HTTP response nor .betting-receipt appeared before deadline — DO NOT RETRY BLINDLY",
        liveQuote,
        betSlipVerify,
      );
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
    if (!req.dry_run || onFbVip) {
      this.idempotencyMap.set(req.client_order_id, resp);
    }
    return resp;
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
      this.loggedIn = Boolean((loggedIndicator && !modalBlocks) || (hasWallet && !modalBlocks));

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
        await btn.click({ delay: jitter(10, 25) }).catch(() => {});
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
    return this.teamsFromRecentMatchDetail(matchId) || splitMatchTeams(matchName);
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
    return [...out].sort((a, b) => (hasCJK(b) ? 1 : 0) - (hasCJK(a) ? 1 : 0));
  }

  private async findMatchRowLocator(
    matchId: number,
    matchName?: string,
    outcomeName?: string,
  ): Promise<Locator | null> {
    if (!this.page) return null;
    const [home, away] = this.resolveTeamPair(matchId, matchName);
    for (const kw of this.searchKeywords(matchId, matchName, outcomeName)) {
      let loc = this.page.locator(".match-main", { hasText: kw });
      if (away && kw !== away) {
        loc = loc.filter({ hasText: away });
      } else if (home && kw !== home && away) {
        loc = loc.filter({ hasText: home });
      }
      if ((await loc.count().catch(() => 0)) > 0) return loc.first();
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
    if (await this.waitForMatchDetailApi(matchId, 600)) return true;
    const url = this.page?.url() || "";
    const onMatchUrl = url.includes(`matchId=${matchId}`);
    if (onMatchUrl) {
      if (await this.waitForMatchDetailApi(matchId, 2500)) return true;
      if (await this.hasMatchOddsPanel()) return true;
    }
    const detail = await this.matchDetailLocator();
    if (!detail) return onMatchUrl && (await this.waitForMatchDetailApi(matchId, 1500));
    const [home, away] = this.resolveTeamPair(matchId, matchName);
    if (!home && !away) return true;
    const text = await detail.innerText().catch(() => "");
    if (teamNameInText(home, text) || teamNameInText(away, text)) return true;
    return onMatchUrl && (await this.waitForMatchDetailApi(matchId, 1200));
  }

  private async scrollLeagueListFindMatch(
    matchId: number,
    matchName?: string,
    outcomeName?: string,
  ): Promise<Locator | null> {
    if (!this.page) return null;
    for (let i = 0; i < 14; i++) {
      const row = await this.findMatchRowLocator(matchId, matchName, outcomeName);
      if (row && (await row.isVisible({ timeout: 300 }).catch(() => false))) {
        return row;
      }
      await this.page.mouse.wheel(0, 720);
      await sleep(280);
    }
    return null;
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
  ): Promise<Locator | null> {
    if (!this.page) return null;

    const deepTpls = this.selectors.matchUrlTemplates.filter((t) => t.includes("{matchId}") && t.includes("{leagueId}"));
    for (const tpl of deepTpls) {
      const targetUrl = tpl.replace("{leagueId}", String(leagueId)).replace("{matchId}", String(matchId));
      const hashPart = targetUrl.split("#")[1] || targetUrl;
      if (!this.page.url().includes(hashPart)) {
        const waiter = this.waitForMatchDetailApi(matchId, 10000);
        await this.page.goto(targetUrl, { waitUntil: "domcontentloaded", timeout: 15000 }).catch(() => {});
        await waiter;
        await sleep(500);
      } else {
        await this.waitForMatchDetailApi(matchId, 3000);
      }
      if (await this.waitForMatchDetailApi(matchId, 500)) {
        this.activeMatchId = matchId;
        if (await this.isOnMatchDetail(matchId, matchName)) {
          return (await this.matchDetailLocator()) || this.page.locator("body");
        }
      }
    }

    const listTpls = this.selectors.matchUrlTemplates.filter((t) => t.includes("{leagueId}") && !t.includes("{matchId}"));
    for (const tpl of listTpls) {
      const targetUrl = tpl.replace("{leagueId}", String(leagueId));
      const hashPart = targetUrl.split("#")[1] || targetUrl;
      if (!this.page.url().includes(hashPart) || this.page.url().includes("matchId=")) {
        const waiter = this.page
          .waitForResponse(
            (resp) =>
              resp.url().includes("/v1/match/getList") &&
              (resp.request().postData() || "").includes(String(leagueId)),
            { timeout: 8000 },
          )
          .catch(() => null);
        await this.page.goto(targetUrl, { waitUntil: "domcontentloaded", timeout: 15000 }).catch(() => {});
        await waiter;
        await sleep(600);
      }
      const row = await this.scrollLeagueListFindMatch(matchId, matchName, outcomeName);
      const opened = row ? await this.openMatchFromList(matchId, matchName, outcomeName) : null;
      if (opened || (await this.isOnMatchDetail(matchId, matchName))) {
        this.activeMatchId = matchId;
        return opened || (await this.matchDetailLocator()) || row;
      }
    }
    return null;
  }

  private async navigateToMatch(
    matchId: number,
    leagueId?: number,
    matchName?: string,
    outcomeName?: string,
  ): Promise<Locator | null> {
    if (!this.page) throw new Error("page not initialized");

    if (await this.isOnMatchDetail(matchId, matchName)) {
      this.activeMatchId = matchId;
      return (await this.matchDetailLocator()) || this.page.locator("body");
    }

    if (leagueId && leagueId > 0) {
      const viaUrl = await this.navigateToMatchViaLeagueUrls(matchId, leagueId, matchName, outcomeName);
      if (viaUrl) return viaUrl;
    }

    const onExpectedLeague = !leagueId || leagueId <= 0 || this.page.url().includes(`leagueId=${leagueId}`);
    if (onExpectedLeague) {
      let row = await this.findMatchRowLocator(matchId, matchName, outcomeName);
      if (row && (await row.isVisible({ timeout: 350 }).catch(() => false))) {
        row = (await this.openMatchFromList(matchId, matchName, outcomeName)) || row;
        if (await this.isOnMatchDetail(matchId, matchName)) {
          this.activeMatchId = matchId;
          return (await this.matchDetailLocator()) || row;
        }
      }
    }

    if (await this.openViaSidebarSearch(matchId, matchName, outcomeName)) {
      await this.page.keyboard.press("Escape").catch(() => {});
      this.activeMatchId = matchId;
      return (await this.matchDetailLocator()) || this.page.locator("body");
    }

    await this.page.keyboard.press("Escape").catch(() => {});
    return null;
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
      ".match-info-wrap",
      ".right-content",
      ".match-content-right",
      ".match-play",
      ".match-main-wrap",
      "body",
    ];

    const labelForSel =
      req.outcome_name?.trim() ||
      (req.selection_type === 1 ? homeTeam : req.selection_type === 2 ? awayTeam : req.selection_type === 3 ? "和" : "");
    if (labelForSel) {
      const nameTokens = new Set<string>();
      nameTokens.add(labelForSel);
      for (const part of labelForSel.split(/\s+/)) {
        if (part.length >= 3) nameTokens.add(part);
      }
      if (req.selection_type === 3) {
        nameTokens.add("和");
        nameTokens.add("平局");
        nameTokens.add("Draw");
      }
      for (const scopeSel of scopes) {
        const scope = this.page.locator(scopeSel).first();
        if (!(await scope.isVisible({ timeout: 200 }).catch(() => false))) continue;
        for (const kw of keywords) {
          const blocks = scope.locator("[class*='market'], [class*='play'], section, .collapse-item").filter({
            hasText: kw,
          });
          const bc = await blocks.count().catch(() => 0);
          for (let bi = 0; bi < bc; bi++) {
            const block = blocks.nth(bi);
            await block.scrollIntoViewIfNeeded().catch(() => {});
            for (const tok of nameTokens) {
              const cell = block.locator(".team-odds-item, .match-odd-item, [class*='odd-item']").filter({
                hasText: tok,
              });
              if ((await cell.count().catch(() => 0)) === 0) continue;
              const pick = cell.first();
              if (!(await pick.isVisible({ timeout: 700 }).catch(() => false))) continue;
              await pick.click({ delay: jitter(25, 60), force: true, timeout: 4000 });
              await sleep(350);
              if ((await this.betSlipItemCount()) > 0) return true;
            }
          }
        }
      }
    }

    for (let scrollRound = 0; scrollRound < 5; scrollRound++) {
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

  private async clickSelectionOdds(req: FBPlaceBetReq, matchRow: Locator | null): Promise<boolean> {
    if (!this.page) return false;

    await this.dismissBlockingOverlays();

    // Strategy 1: Match detail panel — 独赢 (1X2); avoids list rows blocked by search drawer overlays
    if (await this.click1X2OnDetailPage(req)) {
      return true;
    }

    // Strategy 2: .match-main row 1X2 columns: [0]=Home, [1]=Draw, [2]=Away
    if (matchRow && (await matchRow.isVisible({ timeout: 1000 }).catch(() => false))) {
      const idx = req.selection_type === 1 ? 0 : req.selection_type === 3 ? 1 : req.selection_type === 2 ? 2 : -1;
      if (idx >= 0) {
        const cell = matchRow.locator(".team-odds-item").nth(idx);
        if (await cell.isVisible({ timeout: 1500 }).catch(() => false)) {
          await cell.scrollIntoViewIfNeeded().catch(() => {});
          await cell.click({ delay: jitter(25, 60), force: true });
          return true;
        }
      }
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
    const slip = this.page.locator(".menu-betting-box").first();
    await slip.scrollIntoViewIfNeeded().catch(() => {});

    const input = await this.firstVisible(this.selectors.selectors.stakeInput, 2500);
    if (!input) return false;

    const stakeText = Number.isInteger(stake) ? String(stake) : stake.toFixed(2);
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
