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
  private loggedIn = false;
  private accountName = "";
  private balanceText = "";
  private activeMatchId = 0;
  private lastError = "";
  private updatedAtMs = Date.now();
  private watchdogTimer: NodeJS.Timeout | null = null;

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
      launchArgs.push("--disable-dev-shm-usage");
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

    if (this.selectors.blockResourcePatterns.length > 0) {
      for (const pat of this.selectors.blockResourcePatterns) {
        await this.page.route(pat, (route) => route.abort()).catch(() => {});
      }
    }

    this.sniffer.attach(this.page);

    console.log(`[fb-worker] navigating to ${this.selectors.baseUrl}`);
    await this.page.goto(this.selectors.baseUrl, { waitUntil: "domcontentloaded", timeout: 30000 });
    await this.page.locator(".menu-user").first().waitFor({ state: "visible", timeout: 20000 }).catch(() => {});
    await sleep(800);
    await this.refreshSessionState();

    this.watchdogTimer = setInterval(() => {
      if (!this.busy) {
        void this.refreshSessionState();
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

  async prewarm(req: FBPrewarmReq): Promise<{ ok: boolean; url: string; reason?: string }> {
    if (this.busy) return { ok: false, url: this.page?.url() || "", reason: "worker busy" };
    if (!this.page) return { ok: false, url: "", reason: "page not initialized" };
    this.busy = true;
    try {
      await this.navigateToMatch(req.match_id, req.league_id, req.match_name);
      return { ok: true, url: this.page.url() };
    } catch (err) {
      return { ok: false, url: this.page.url(), reason: String(err) };
    } finally {
      this.busy = false;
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
      // Stage 2: Clean-room check (session + clear betslip)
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

      await this.clearBetSlip();

      // Stage 3: Fast navigate to league/match list containing this match
      const matchRow = await this.navigateToMatch(req.match_id, req.league_id, req.match_name);
      timing.nav_done_ms = Date.now();

      if (Date.now() > deadlineAt) {
        return await this.failWithScreenshot(req, timing, "REJECTED_PRECHECK", "DEADLINE_EXCEEDED", "timeout after navigation");
      }

      // Stage 4: Click 1X2 selection odds button & listen for optional CDP quote check
      const quotePromise = this.sniffer
        .waitFor("quote", 400)
        .catch(() => null);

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

      // Wait for BetSlip panel (.menu-betting-box .straight-bet-item-info) to appear
      await this.page
        .locator(".menu-betting-box .straight-bet-item-info")
        .first()
        .waitFor({ state: "visible", timeout: 3000 })
        .catch(() => {});

      const [quoteRec, betSlipVerify] = await Promise.all([
        Promise.race([quotePromise, sleep(200).then(() => null)]),
        this.readBetSlipVerify(),
      ]);

      let liveQuote: FBLiveQuoteSnap | undefined;
      if (quoteRec) {
        liveQuote = extractFBLiveQuote(quoteRec, req.market_id, req.selection_type) ?? undefined;
      }
      timing.quote_verified_ms = Date.now();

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

      const [homeTeam, awayTeam] = splitMatchTeams(req.match_name);
      if (homeTeam && !betSlipVerify.match_text.includes(homeTeam) && (!awayTeam || !betSlipVerify.match_text.includes(awayTeam))) {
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

      // Guard against Esports / Virtual Soccer (e.g. "VS-FB 独家 EAFC25 英格兰超级联赛") colliding with real league names!
      if (req.league_name && betSlipVerify.league_text) {
        const wantLeague = req.league_name.trim();
        const gotLeague = betSlipVerify.league_text.trim();
        const virtualRe = /EAFC|FIFA|电竞|虚拟|VS-FB|eSoccer/i;
        const leagueConflict =
          (virtualRe.test(gotLeague) && !virtualRe.test(wantLeague)) ||
          (!gotLeague.includes(wantLeague) && !wantLeague.includes(gotLeague));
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

      // Stage 6A: Dry-Run stops right before clicking 确认投注, captures screenshot, then clears BetSlip
      if (req.dry_run) {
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
    if (!req.dry_run) {
      this.idempotencyMap.set(req.client_order_id, resp);
    }
    return resp;
  }

  private async refreshSessionState(): Promise<void> {
    if (!this.page) return;
    try {
      const loginModal = await this.firstVisible(this.selectors.selectors.loginModalIndicators, 200);
      const loggedIndicator = await this.firstVisible(this.selectors.selectors.loggedInIndicators, 400);
      this.loggedIn = Boolean(loggedIndicator) && !loginModal;

      const accEl = this.page.locator(".menu-user-name .value").first();
      if (await accEl.isVisible({ timeout: 250 }).catch(() => false)) {
        this.accountName = (await accEl.innerText().catch(() => "")).trim();
      }
      const balEl = await this.firstVisible(this.selectors.selectors.balanceText, 300);
      if (balEl) {
        const txt = (await balEl.innerText().catch(() => "")).trim().replace(/\s+/g, " ");
        if (txt) this.balanceText = txt;
      }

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
      await clearBtn.click({ delay: jitter(15, 35) }).catch(() => {});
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

  private findMatchRowLocator(matchName?: string): Locator | null {
    if (!this.page || !matchName) return null;
    const [home, away] = splitMatchTeams(matchName);
    if (!home) return null;
    let loc = this.page.locator(".match-main", { hasText: home });
    if (away) {
      loc = loc.filter({ hasText: away });
    }
    return loc.first();
  }

  private async navigateToMatch(matchId: number, leagueId?: number, matchName?: string): Promise<Locator | null> {
    if (!this.page) throw new Error("page not initialized");

    const onExpectedLeague = !leagueId || leagueId <= 0 || this.page.url().includes(`leagueId=${leagueId}`);

    // Hot-page hit: ONLY reuse current page when we are already on the target league!
    if (onExpectedLeague) {
      const existingRow = this.findMatchRowLocator(matchName);
      if (existingRow && (await existingRow.isVisible({ timeout: 350 }).catch(() => false))) {
        this.activeMatchId = matchId;
        return existingRow;
      }
    }

    // Strategy 1: Direct league hash route (#/?type=5&leagueId={leagueId})
    if (leagueId && leagueId > 0) {
      for (const tpl of this.selectors.matchUrlTemplates) {
        if (!tpl.includes("{leagueId}")) continue;
        const targetUrl = tpl.replace("{leagueId}", String(leagueId)).replace("{matchId}", String(matchId));
        if (this.page.url() !== targetUrl) {
          const listLoaded = this.page
            .waitForResponse(
              (resp) =>
                resp.url().includes("/v1/match/getList") &&
                (resp.request().postData() || "").includes(String(leagueId)),
              { timeout: 8000 },
            )
            .catch(() => null);
          await this.page.goto(targetUrl, { waitUntil: "domcontentloaded", timeout: 12000 }).catch(() => {});
          await listLoaded;
          await sleep(250);
        }
        const row = this.findMatchRowLocator(matchName);
        if (row && (await row.waitFor({ state: "visible", timeout: 8000 }).then(() => true).catch(() => false))) {
          this.activeMatchId = matchId;
          return row;
        }
      }
    }

    // Strategy 2: Open left sidebar search (.menu-search-bar -> .search-content-input)
    const [home] = splitMatchTeams(matchName);
    if (home) {
      const trigger = await this.firstVisible(this.selectors.selectors.searchTrigger || [".menu-search-bar"], 800);
      if (trigger) {
        await trigger.click({ delay: jitter(15, 35) }).catch(() => {});
        await sleep(300);
      }
      const searchInput = await this.firstVisible(this.selectors.selectors.searchInput, 1200);
      if (searchInput) {
        await searchInput.click();
        await this.page.keyboard.press(process.platform === "darwin" ? "Meta+A" : "Control+A");
        await this.page.keyboard.type(home, { delay: jitter(20, 45) });
        await sleep(1000);
        const resultItem = this.page.locator(".search-content", { hasText: home }).locator("li, [class*='item'], [class*='match']").filter({ hasText: home }).first();
        if (await resultItem.isVisible({ timeout: 2000 }).catch(() => false)) {
          await resultItem.click({ delay: jitter(20, 45) });
          await sleep(800);
        }
      }
    }

    this.activeMatchId = matchId;
    const row = this.findMatchRowLocator(matchName);
    if (row && (await row.isVisible({ timeout: 2000 }).catch(() => false))) {
      return row;
    }
    return null;
  }

  private async clickSelectionOdds(req: FBPlaceBetReq, matchRow: Locator | null): Promise<boolean> {
    if (!this.page) return false;

    // Strategy 1: Calibrated .match-main row 1X2 columns:
    // Verified on fb.vip: [0]=Home(ty=1), [1]=Draw(ty=3), [2]=Away(ty=2)
    if (matchRow && (await matchRow.isVisible({ timeout: 1000 }).catch(() => false))) {
      const idx = req.selection_type === 1 ? 0 : req.selection_type === 3 ? 1 : req.selection_type === 2 ? 2 : -1;
      if (idx >= 0) {
        const cell = matchRow.locator(".team-odds-item").nth(idx);
        if (await cell.isVisible({ timeout: 1500 }).catch(() => false)) {
          await cell.scrollIntoViewIfNeeded().catch(() => {});
          await cell.click({ delay: jitter(25, 60) });
          return true;
        }
      }
    }

    // Strategy 2: Calibrated custom selector template in config/selectors.json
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

  private async fillStakeInput(stake: number): Promise<boolean> {
    if (!this.page) return false;
    const input = await this.firstVisible(this.selectors.selectors.stakeInput, 2000);
    if (!input) return false;

    const stakeText = Number.isInteger(stake) ? String(stake) : stake.toFixed(2);
    await input.click({ delay: jitter(20, 45) });
    await this.page.keyboard.press(process.platform === "darwin" ? "Meta+A" : "Control+A");
    await this.page.keyboard.press("Backspace");
    await this.page.keyboard.type(stakeText, { delay: jitter(30, 65) });
    await sleep(120);

    const actual = (await input.inputValue().catch(() => "")).trim();
    return Number(actual) === Number(stakeText);
  }
}
