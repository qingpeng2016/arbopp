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

function wlog(msg: string): void {
  const line = `[fb-worker] ${msg}`;
  console.log(line);
  try {
    fs.appendFileSync("/tmp/fb-worker.log", `${Date.now()} ${line}\n`);
  } catch {
    // ignore
  }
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

  private idempotencyMap = new Map<string, FBPlaceBetResp>();
  /** matchId -> 页面上的中文主客队名。英文队名对不上列表。 */
  private jumpTeamNames = new Map<number, [string, string]>();
  private jumpLeagueNames = new Map<number, string>();
  private jumpBeginAt = new Map<number, number>();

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
      if (this.page && p !== this.page) {
        void p.close().catch(() => {});
      }
    });
    await this.closeExtraPages();
    await this.bindPageRoutes(this.page);

    console.log(`[fb-worker] navigating to ${this.selectors.baseUrl}`);
    await Promise.race([
      this.page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 12000 }).catch((err) => {
        console.warn(`[fb-worker] home goto failed: ${String(err)}`);
      }),
      sleep(13000),
    ]);
    await Promise.race([
      this.page.locator(".menu-user").first().waitFor({ state: "visible", timeout: 8000 }).catch(() => {}),
      sleep(8000),
    ]);
    await sleep(400);
    await Promise.race([this.closeExtraPages(), sleep(2000)]);
    await Promise.race([this.refreshSessionState(), sleep(2500)]);
    this.state = this.loggedIn || this.accountName.length > 0 ? "READY" : "NEED_AUTH";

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
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(15000);
    if (this.selectors.blockResourcePatterns.length > 0) {
      for (const pat of this.selectors.blockResourcePatterns) {
        await page.route(pat, (route) => route.abort()).catch(() => {});
      }
    }
    this.sniffer.attach(page);
  }

  /** 始终只用一个 Chrome 页：关掉多余 tab，避免多场比赛各开一页抢注单。 */
  private async closeExtraPages(): Promise<void> {
    if (!this.context) return;
    const keep = this.page && !this.page.isClosed() ? this.page : null;
    for (const p of this.context.pages()) {
      if (keep && p === keep) continue;
      await p.close().catch(() => {});
    }
    if (!this.page || this.page.isClosed()) {
      this.page = this.context.pages()[0] || (await this.context.newPage());
      await this.bindPageRoutes(this.page);
    }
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
      if (this.loggedIn && prevUrl.includes("fb.vip") && !prevUrl.includes("leagueId=") && !prevUrl.includes("matchId=")) {
        return { ok: true, logged_in: true, url: prevUrl };
      }

      this.activeMatchId = 0;
      await page.bringToFront();
      if (!page.url().includes("fb.vip") || !page.url().includes("#/") || page.url().includes("leagueId=") || page.url().includes("type=5")) {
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
    if (this.state === "BOOTING" || this.busy) {
      return {
        ok: this.loggedIn,
        url: this.page?.url() || "",
        reason: this.busy ? "worker busy" : "worker booting",
      };
    }
    return this.prewarmInner(req);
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
      const nPages = this.context.pages().filter((p) => !p.isClosed()).length;
      if (nPages > 1) {
        await this.closeExtraPages();
      }
      // 单页模式：预热只保登录。切比赛 / 点 1X2 放到 place-bet，避免两场互相抢页面。
      return { ok: true, url: this.page?.url() || "" };
    } catch (err) {
      return { ok: false, url: this.page?.url() || "", reason: String(err) };
    }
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
      if (this.accountName) this.loggedIn = true;

      // Stage 2: session + optional stake-only fast path (match tab prewarmed / 注单已定位)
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

      let liveQuote: FBLiveQuoteSnap | undefined;
      let quoteRec: SniffRecord | null = null;
      // 不在点击前读右侧 menu-betting-box。那次 evaluate 一旦被 race 丢掉，
      // 会占住 CDP，后面的找赔率脚本全部超时，订单就变成 ODDS_BUTTON_NOT_FOUND。
      let betSlipVerify: FBBetSlipVerify | null = null;
      const slipReady = false;

      if (slipReady) {
        timing.nav_done_ms = recvMs;
        timing.quote_verified_ms = Date.now();
      } else {
        const quotePromise = this.sniffer.waitFor("quote", 400).catch(() => null);
        wlog(`click-first match=${req.match_id} league=${req.league_id || 0} sel=${req.selection_type} url=${this.page?.url() || ""}`);
        let clickDetail = await this.placeOnPage(req);
        timing.nav_done_ms = Date.now();
        wlog(`placeOnPage=${clickDetail} match=${req.match_id}`);
        if (clickDetail === "yes") {
          timing.submit_click_ms = Date.now();
          wlog(`left slip 投注成功 client=${req.client_order_id}`);
          return this.finish(req, timing, {
            status: "CONFIRMED",
            platform_order_id: `DOM_${req.client_order_id}`,
            accepted_odds: req.expected_odds,
            accepted_stake: req.stake,
          });
        }
        let clicked = clickDetail.startsWith("clicked=");
        if (!clicked) {
          return this.finish(req, timing, {
            status: "REJECTED_PRECHECK",
            platform_order_id: "",
            accepted_odds: 0,
            accepted_stake: 0,
            reject_code: "ODDS_BUTTON_NOT_FOUND",
            reject_reason: `could not locate 1X2 odds button (match=${req.match_name || req.match_id}, selection=${req.selection_type}, ${clickDetail})`,
          });
        }
        if (await this.submitLeftSlip(req.stake, req.selection_type)) {
          timing.submit_click_ms = Date.now();
          wlog(`left slip 投注成功 client=${req.client_order_id}`);
          return this.finish(req, timing, {
            status: "CONFIRMED",
            platform_order_id: `DOM_${req.client_order_id}`,
            accepted_odds: req.expected_odds,
            accepted_stake: req.stake,
          });
        }
        // 点到了但注单没开：再点一次。已经选中的格子再点会取消，所以只在提交失败时重试。
        clickDetail = await this.clickOddsByKeyword(req);
        clicked = clickDetail.startsWith("clicked=");
        wlog(`retry clicked=${clicked} detail=${clickDetail}`);
        if (clicked && (await this.submitLeftSlip(req.stake, req.selection_type))) {
          timing.submit_click_ms = Date.now();
          wlog(`left slip 投注成功 client=${req.client_order_id}`);
          return this.finish(req, timing, {
            status: "CONFIRMED",
            platform_order_id: `DOM_${req.client_order_id}`,
            accepted_odds: req.expected_odds,
            accepted_stake: req.stake,
          });
        }
        if (!clicked) {
          return this.finish(req, timing, {
            status: "REJECTED_PRECHECK",
            platform_order_id: "",
            accepted_odds: 0,
            accepted_stake: 0,
            reject_code: "ODDS_BUTTON_NOT_FOUND",
            reject_reason: `could not locate 1X2 odds button (match=${req.match_name || req.match_id}, selection=${req.selection_type}, ${clickDetail})`,
          });
        }
        return this.finish(req, timing, {
          status: "REJECTED_PRECHECK",
          platform_order_id: "",
          accepted_odds: 0,
          accepted_stake: 0,
          reject_code: "SUBMIT_BUTTON_NOT_FOUND",
          reject_reason: "clicked 1X2 but 确认投注 was not on the left slip",
        });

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

      // Stage 6A: 只有 stop_before_submit 才停。fb.vip 是模拟盘也要真点「确认投注」。
      const pageUrl = this.page.url();
      const onFbVip = this.isFbVipHost(pageUrl);
      const deferSubmit = Boolean(req.stop_before_submit) || (Boolean(req.dry_run) && !onFbVip);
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

      const submitBtn = await Promise.race([
        this.firstVisible(this.selectors.selectors.submitButton, 1200),
        sleep(1500).then(() => null),
      ]);
      if (!submitBtn) {
        const clickedSubmit = await Promise.race([
          this.page.evaluate(() => {
            const btn = document.querySelector(".menu-betting-box .submit-btn") as HTMLElement | null;
            if (!btn) return false;
            btn.click();
            return true;
          }),
          sleep(800).then(() => false),
        ]).catch(() => false);
        if (!clickedSubmit) {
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
        wlog(`clicking 确认投注 via evaluate client=${req.client_order_id}`);
      } else {
        timing.submit_click_ms = Date.now();
        wlog(
          `clicking 确认投注 client=${req.client_order_id} stake=${req.stake} dry_run=${Boolean(req.dry_run)} fb.vip=${onFbVip}`,
        );
        await submitBtn.click({ delay: jitter(25, 65) });
      }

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
      wlog(`eval still running after ${capMs}ms, waiting for it to finish`);
      settled = await job;
    }
    return settled || raced;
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
    const timer = setTimeout(() => ctrl.abort(), 4000);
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
      const json = (await resp.json()) as {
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

  /**
   * 早盘比赛不在滚球列表里。一次页面脚本里点开早盘、联赛、独赢并提交，
   * 避免每次 evaluate 都在 CDP 上排队把 55 秒上限耗光。
   */
  private async placeOnPage(req: FBPlaceBetReq): Promise<string> {
    if (!this.page || req.match_id <= 0) return "err no page";
    const wantId = req.match_id;
    let fetched = this.jumpTeamNames.get(wantId) || this.teamsFromRecentMatchDetail(wantId);
    if (!fetched || !this.jumpBeginAt.has(wantId)) {
      const got = await this.fetchChineseNames(wantId);
      if (got) fetched = got;
    }
    if (!fetched) {
      wlog(`jump no chinese name match=${wantId}`);
      return "no chinese name";
    }
    this.jumpTeamNames.set(wantId, fetched);
    const beginAt = this.jumpBeginAt.get(wantId) || 0;
    // 开球仍在未来 → 早盘；已开赛 → 滚球（原先要求 >30min 才走早盘，开球前几分钟会误进滚球列表）
    const early = beginAt > 0 && beginAt > Date.now();
    const leagueFull = this.jumpLeagueNames.get(wantId) || "";
    const leagueShort = (req.league_name || "").trim();
    const leagues = [...new Set([leagueFull, leagueShort].filter((s) => s.length >= 2))];
    if (early) {
      await this.clickEarlyMarketTab();
      await sleep(900);
    } else {
      let tab = await this.clickExactText("滚球", { maxMs: 2000 });
      if (tab.startsWith("miss")) tab = await this.clickExactText("滚球盘", { maxMs: 2000 });
      wlog(`place tab=${tab} early=0 match=${wantId}`);
      await sleep(600);
    }
    for (const ln of leagues) {
      const hit = await this.clickExactText(ln, { maxMs: 2000 });
      if (!hit.startsWith("miss")) {
        wlog(`place league pre=${ln} ${hit} match=${wantId}`);
        await sleep(450);
        break;
      }
    }
    const stakeText = Number.isInteger(req.stake) ? String(req.stake) : req.stake.toFixed(2);
    const marker = req.selection_type === 2 ? "客" : req.selection_type === 3 ? "和" : "主";
    const arg = JSON.stringify({
      home: fetched[0].trim(),
      away: fetched[1].trim(),
      leagues,
      early,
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
        var leagueHit = "";
        if (a.early) {
          clickLabel("早盘", "");
          await sleep(900);
          var leagueList = a.leagues && a.leagues.length ? a.leagues : (a.league ? [a.league] : []);
          for (var li = 0; li < leagueList.length && !leagueHit; li++) {
            for (var i = 0; i < 16; i++) {
              leagueHit = clickLabel(leagueList[li], "");
              if (leagueHit) break;
              await sleep(200);
            }
          }
        } else {
          if (!clickLabel("滚球", "")) clickLabel("滚球盘", "");
          await sleep(500);
          if (onEarlyHash()) {
            for (var w = 0; w < 8 && onEarlyHash(); w++) await sleep(150);
          }
          var leagueListLive = a.leagues && a.leagues.length ? a.leagues : [];
          for (var lli = 0; lli < leagueListLive.length && !leagueHit; lli++) {
            for (var il = 0; il < 12; il++) {
              leagueHit = clickLabel(leagueListLive[lli], "");
              if (leagueHit) break;
              await sleep(150);
            }
          }
        }
        if (a.stop) return "stopped league=" + (leagueHit || "no");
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
        var oddsTries = a.early ? 8 : 6;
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
        await sleep(250);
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
      8000,
    );
    if (result === "yes" || result.startsWith("clicked=") || result.startsWith("stopped")) {
      return result;
    }
    wlog(`placeOnPage fallback match=${wantId} was=${result}`);
    let row = await this.scrollLeagueListFindMatch(wantId, req.match_name, req.outcome_name);
    if (!row && this.page) {
      for (let i = 0; i < 12 && !row; i++) {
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
      await this.clickEarlyMarketTab();
      await sleep(900);
      for (const ln of leagues) {
        const hit = await this.clickExactText(ln, { maxMs: 2000 });
        if (!hit.startsWith("miss")) {
          wlog(`place early retry league=${ln} ${hit}`);
          await sleep(450);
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
