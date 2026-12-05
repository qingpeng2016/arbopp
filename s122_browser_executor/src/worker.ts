import fs from "node:fs";
import path from "node:path";
import type { BrowserContext, Frame, Locator, Page } from "patchright";
import { chromium } from "patchright";
import { loadSelectors, type AppConfig, type SelectorConfig } from "./config.js";
import { readLineCache, resolveLine, writeLineCache, type ResolvedLine } from "./line.js";
import type { HealthResp, OpenMarketReq, OpenMarketResp, WorkerState } from "./types.js";

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

function splitTeams(matchName: string): [string, string] {
  const parts = matchName.split(/\s+vs\.?\s+/i).map((s) => s.trim()).filter(Boolean);
  if (parts.length >= 2) return [parts[0], parts[1]];
  return [matchName.trim(), ""];
}

export class S122Worker {
  private cfg: AppConfig;
  private selectors: SelectorConfig;
  private context: BrowserContext | null = null;
  private page: Page | null = null;
  private fb: Page | Frame | null = null;
  private state: WorkerState = "BOOTING";
  private loggedIn = false;
  private fbReady = false;
  private busy = false;
  private booting: Promise<void> | null = null;
  private lastError = "";
  private line: ResolvedLine | null = null;

  constructor(cfg: AppConfig) {
    this.cfg = cfg;
    this.selectors = loadSelectors(cfg.selectorsPath);
  }

  health(): HealthResp {
    return {
      ok: this.state === "READY" || this.state === "BUSY",
      state: this.state,
      logged_in: this.loggedIn,
      current_url: this.fb?.url() || this.page?.url() || "",
      origin: this.fbOrigin() || this.line?.origin || "",
      busy: this.busy,
      last_error: this.lastError || undefined,
    };
  }

  async resolve(force: boolean): Promise<ResolvedLine> {
    if (!force) {
      const cached = readLineCache(this.cfg.lineCachePath, this.cfg.lineMaxAgeMs);
      if (cached) {
        this.line = cached;
        return cached;
      }
    }
    const line = await resolveLine(this.cfg.entryURL);
    writeLineCache(this.cfg.lineCachePath, line);
    this.line = line;
    return line;
  }

  private leagueURL(origin: string, leagueID: number): string {
    return origin.replace(/\/$/, "") + this.selectors.leagueHash.replaceAll("{leagueId}", String(leagueID));
  }

  private fbOrigin(): string {
    const raw = this.fb?.url() || "";
    try {
      return new URL(raw).origin;
    } catch {
      return "";
    }
  }

  private root(): Page | Frame | null {
    return this.fb ?? this.page;
  }

  private inputPage(): Page | null {
    if (this.fb && "keyboard" in this.fb) return this.fb;
    return this.fb?.page() || this.page;
  }

  async boot(): Promise<void> {
    if (this.booting) return this.booting;
    this.booting = this.bootOnce().finally(() => {
      this.booting = null;
    });
    return this.booting;
  }

  private async bootOnce(): Promise<void> {
    this.state = "BOOTING";
    this.lastError = "";
    try {
      await this.launch();
      if (!this.page) throw new Error("浏览器没有页面");
      console.log("[s122] 浏览器已打开，正在进入 122");
      await this.page.goto(this.cfg.entryURL, { waitUntil: "domcontentloaded", timeout: 45000 });
      await this.page.bringToFront().catch(() => {});
      await this.waitForSite(60000);
      if (await this.findFbSurface(1000)) {
        this.loggedIn = true;
        this.fbReady = true;
        this.state = "READY";
        console.log("[s122] 已在 FB 首页，等待打开盘口的指令。这个窗口不要关。");
        return;
      }
      await this.waitUntilLoggedIn();
      this.state = "ENTERING";
      console.log("[s122] 已登录，正在进入 FB体育");
      await this.enterFbHome();
      this.fbReady = true;
      this.state = "READY";
      console.log("[s122] 已在 FB 首页，等待打开盘口的指令。这个窗口不要关。");
    } catch (err) {
      this.lastError = err instanceof Error ? err.message : String(err);
      this.state = "DEGRADED";
      console.error("[s122] 进首页失败:", this.lastError);
      await this.shot("boot_error");
    }
  }

  private async launch(): Promise<void> {
    if (this.page) return;
    fs.mkdirSync(this.cfg.profileDir, { recursive: true });
    fs.mkdirSync(this.cfg.forensicsDir, { recursive: true });
    const args = ["--disable-blink-features=AutomationControlled", "--no-first-run", "--no-default-browser-check"];
    if (process.platform === "linux" && (process.getuid?.() === 0 || process.env.S122_NO_SANDBOX === "true")) {
      args.push("--no-sandbox", "--disable-setuid-sandbox", "--disable-dev-shm-usage");
    }
    const launch: Parameters<typeof chromium.launchPersistentContext>[1] = {
      headless: this.cfg.headless,
      viewport: { width: 1600, height: 1000 },
      locale: "zh-CN",
      args,
    };
    if (this.cfg.chromeExecutablePath) launch.executablePath = this.cfg.chromeExecutablePath;
    else if (this.cfg.chromeChannel) launch.channel = this.cfg.chromeChannel;
    if (this.cfg.proxyServer) launch.proxy = { server: this.cfg.proxyServer };
    this.context = await chromium.launchPersistentContext(this.cfg.profileDir, launch);
    this.page = this.context.pages()[0] || (await this.context.newPage());
  }

  private async waitForSite(timeoutMs: number): Promise<void> {
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
      if (!this.page) return;
      const text = await this.page.locator("body").innerText({ timeout: 1000 }).catch(() => "");
      if (/登录|注册|存款|体育|首页|FB体育/.test(text)) return;
      await sleep(500);
    }
  }

  private async waitUntilLoggedIn(): Promise<void> {
    let announced = false;
    while (this.page && !this.page.isClosed()) {
      if (await this.lobbyLoggedIn()) {
        this.loggedIn = true;
        return;
      }
      this.loggedIn = false;
      this.state = "NEED_AUTH";
      if (!announced) {
        console.log("[s122] 请在这个浏览器窗口登录。登完会自动点进 FB体育，不用重启。");
        announced = true;
      }
      await sleep(2000);
    }
    throw new Error("浏览器窗口被关掉了");
  }

  private async lobbyLoggedIn(): Promise<boolean> {
    if (!this.page) return false;
    const texts = this.selectors.selectors.lobbyLoggedInTexts;
    const loginTexts = this.selectors.selectors.lobbyLoginTexts;
    for (const word of texts) {
      const visible = await this.page.getByText(word, { exact: true }).first().isVisible({ timeout: 400 }).catch(() => false);
      if (!visible) continue;
      for (const login of loginTexts) {
        const blocking = await this.page.getByText(login, { exact: true }).first().isVisible({ timeout: 200 }).catch(() => false);
        if (blocking) return false;
      }
      return true;
    }
    return false;
  }

  private async enterFbHome(): Promise<void> {
    if (await this.findFbSurface(1500)) return;
    if (!this.page) throw new Error("浏览器没有页面");
    const fbText = this.selectors.selectors.fbCardText;
    const seen = await this.page.getByText(fbText, { exact: true }).first().isVisible({ timeout: 1500 }).catch(() => false);
    if (!seen) {
      const sportHref = this.page.locator("a[href*='game/SPORT']").first();
      const href = await sportHref.getAttribute("href").catch(() => null);
      if (href) {
        await this.page.goto(new URL(href, this.page.url()).toString(), { waitUntil: "domcontentloaded", timeout: 20000 });
      } else {
        const nav = this.page.getByText(this.selectors.selectors.sportsNavText, { exact: true }).first();
        await nav.click({ timeout: 8000 });
      }
      await sleep(800);
    }
    const label = this.page.getByText(fbText, { exact: true }).first();
    await label.waitFor({ state: "visible", timeout: 15000 });
    await label.scrollIntoViewIfNeeded().catch(() => {});
    const enterText = this.selectors.selectors.enterGameText;
    const button = label.locator(`xpath=ancestor::*[.//*[normalize-space(.)='${enterText}']][1]`).getByText(enterText, { exact: true }).first();
    const popupPromise = this.context?.waitForEvent("page", { timeout: 12000 }).catch(() => null) ?? Promise.resolve(null);
    await button.click({ timeout: 8000 });
    const popup = await popupPromise;
    if (popup) {
      await popup.waitForLoadState("domcontentloaded", { timeout: 20000 }).catch(() => {});
      this.page = popup;
      this.fb = popup;
      await popup.bringToFront().catch(() => {});
    }
    if (!(await this.findFbSurface(20000))) {
      throw new Error("点了 FB体育 的进入游戏，但没有进入 FB 页面");
    }
  }

  private async findFbSurface(timeoutMs: number): Promise<boolean> {
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
      const pages = this.context?.pages() || [];
      for (const candidate of pages) {
        if (await this.looksLikeFb(candidate, candidate.url())) {
          this.page = candidate;
          this.fb = candidate;
          return true;
        }
        for (const frame of candidate.frames()) {
          if (frame === candidate.mainFrame()) continue;
          if (await this.looksLikeFb(frame, frame.url())) {
            this.page = candidate;
            this.fb = frame;
            return true;
          }
        }
      }
      await sleep(400);
    }
    return false;
  }

  private async looksLikeFb(surface: Page | Frame, url: string): Promise<boolean> {
    if (/\/pc\/index\.html/i.test(url)) return true;
    for (const sel of this.selectors.selectors.fbHomeMarkers) {
      const visible = await surface.locator(sel).first().isVisible({ timeout: 300 }).catch(() => false);
      if (visible && !/\/game\/SPORT/i.test(url)) return true;
    }
    return false;
  }

  private async refreshLogin(): Promise<void> {
    const surface = this.root();
    if (!surface) return;
    const modal = await this.firstVisible(this.selectors.selectors.loginModalIndicators, 400);
    const marker = await this.firstVisible(this.selectors.selectors.loggedInIndicators, 800);
    this.loggedIn = (Boolean(marker) && !modal) || (await this.lobbyLoggedIn());
    if (!this.busy) this.state = this.fbReady && this.loggedIn ? "READY" : this.loggedIn ? "ENTERING" : "NEED_AUTH";
  }

  private async firstVisible(selectors: string[], timeout: number): Promise<Locator | null> {
    const surface = this.root();
    if (!surface) return null;
    const each = Math.max(200, Math.floor(timeout / Math.max(1, selectors.length)));
    for (const sel of selectors) {
      const loc = surface.locator(sel).first();
      if (await loc.isVisible({ timeout: each }).catch(() => false)) return loc;
    }
    return null;
  }

  async openMarket(req: OpenMarketReq): Promise<OpenMarketResp> {
    if (this.busy) {
      return this.result(req, "NOT_FOUND", false, "上一次打开还没结束");
    }
    this.busy = true;
    this.state = "BUSY";
    try {
      if (this.booting) await this.booting;
      if (!this.fbReady || !this.fb) {
        const shot = await this.shot("need_auth");
        const message = !this.loggedIn
          ? "还没登录。请在已打开的窗口登录，进到 FB 首页后再发一次。"
          : "还没进入 FB 首页。看启动这个服务的窗口。";
        return this.result(req, "NEED_AUTH", false, message, shot);
      }

      const origin = this.fbOrigin();
      const target = this.leagueURL(origin, req.league_id);
      if (!this.fb.url().includes(`leagueId=${req.league_id}`)) {
        await this.fb.goto(target, { waitUntil: "domcontentloaded", timeout: 20000 }).catch(() => {});
        await sleep(600);
      }
      let row = this.matchRow(req.match_name);
      if (!row || !(await row.isVisible({ timeout: 8000 }).catch(() => false))) {
        await this.search(req.match_name);
        row = this.matchRow(req.match_name);
      }
      if (!row || !(await row.isVisible({ timeout: 4000 }).catch(() => false))) {
        const shot = await this.shot("not_found");
        return this.result(req, "NOT_FOUND", false, "联赛页上没有找到这场比赛", shot);
      }
      const clicked = await this.clickOdds(row, req.selection_type);
      const slip = await this.firstVisible(this.selectors.selectors.betSlipContainer, 2500);
      const shot = await this.shot("opened");
      this.state = "READY";
      if (clicked && slip) {
        return this.result(req, "OPENED", true, "盘口已打开，停在下单前，没有填金额，也没有点确认投注。", shot);
      }
      return this.result(
        req,
        "OPENED",
        false,
        "比赛页面已打开。这个选项不是主胜、和、客胜三格，没有点赔率，也没有填金额。",
        shot,
      );
    } catch (err) {
      this.lastError = String(err);
      this.state = "DEGRADED";
      const shot = await this.shot("error");
      return this.result(req, "NOT_FOUND", false, this.lastError, shot);
    } finally {
      this.busy = false;
      if (this.state === "BUSY") this.state = this.fbReady && this.loggedIn ? "READY" : this.loggedIn ? "ENTERING" : "NEED_AUTH";
    }
  }

  private matchRow(matchName: string): Locator | null {
    const surface = this.root();
    if (!surface) return null;
    const [home, away] = splitTeams(matchName);
    if (!home) return null;
    let loc = surface.locator(".match-main", { hasText: home });
    if (away) loc = loc.filter({ hasText: away });
    return loc.first();
  }

  private async search(matchName: string): Promise<void> {
    const surface = this.root();
    const keyboardPage = this.inputPage();
    if (!surface || !keyboardPage) return;
    const [home] = splitTeams(matchName);
    if (!home) return;
    const trigger = await this.firstVisible(this.selectors.selectors.searchTrigger, 800);
    if (trigger) await trigger.click().catch(() => {});
    const input = await this.firstVisible(this.selectors.selectors.searchInput, 1200);
    if (!input) return;
    await input.click();
    await keyboardPage.keyboard.press(process.platform === "darwin" ? "Meta+A" : "Control+A");
    await keyboardPage.keyboard.type(home, { delay: 30 });
    await sleep(1000);
    const item = surface.locator(".search-content", { hasText: home }).locator("li").first();
    if (await item.isVisible({ timeout: 2000 }).catch(() => false)) {
      await item.click().catch(() => {});
      await sleep(800);
    }
  }

  private async clickOdds(row: Locator, selection: number): Promise<boolean> {
    const idx = selection === 1 ? 0 : selection === 3 ? 1 : selection === 2 ? 2 : -1;
    if (idx < 0) return false;
    const cell = row.locator(".team-odds-item").nth(idx);
    if (!(await cell.isVisible({ timeout: 2000 }).catch(() => false))) return false;
    await cell.scrollIntoViewIfNeeded().catch(() => {});
    await cell.click();
    return true;
  }

  private async shot(tag: string): Promise<string> {
    const target = this.inputPage();
    if (!target) return "";
    fs.mkdirSync(this.cfg.forensicsDir, { recursive: true });
    const file = path.join(this.cfg.forensicsDir, `${Date.now()}_${tag}.jpg`);
    await target.screenshot({ path: file, type: "jpeg", quality: 70 }).catch(() => {});
    return file;
  }

  private result(req: OpenMarketReq, status: OpenMarketResp["status"], slip: boolean, message: string, shot = ""): OpenMarketResp {
    return {
      status,
      outcome_id: req.outcome_id,
      yes_token: req.yes_token,
      shares: req.shares,
      origin: this.line?.origin || "",
      page_url: this.fb?.url() || this.page?.url() || "",
      match_name: req.match_name,
      outcome_name: req.outcome_name,
      league_id: req.league_id,
      match_id: req.match_id,
      market_id: req.market_id,
      selection_type: req.selection_type,
      logged_in: this.loggedIn,
      slip_open: slip,
      screenshot_path: shot || undefined,
      message,
    };
  }

  async close(): Promise<void> {
    if (this.context) await this.context.close().catch(() => {});
    this.context = null;
    this.page = null;
    this.fb = null;
    this.fbReady = false;
  }
}
