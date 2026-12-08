import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
export const ROOT_DIR = path.resolve(__dirname, "..");

export interface SelectorConfig {
  baseUrl: string;
  matchUrlTemplates: string[];
  apiMatchers: {
    quoteCheckPaths: string[];
    betSubmitPaths: string[];
    orderStatusPaths: string[];
    matchDetailPaths: string[];
    balancePaths: string[];
  };
  selectors: {
    loggedInIndicators: string[];
    loginModalIndicators: string[];
    balanceText: string[];
    searchTrigger?: string[];
    searchInput: string[];
    betSlipContainer: string[];
    betSlipItem: string[];
    betSlipClearAll: string[];
    singleTab: string[];
    stakeInput: string[];
    submitButton: string[];
    acceptOddsConfirmButton: string[];
    market1X2HeadingKeywords: string[];
    customOddsButtonTemplate: string;
  };
  blockResourcePatterns: string[];
}

export interface AppConfig {
  host: string;
  port: number;
  secret: string;
  headless: boolean;
  chromeChannel: string;
  chromeExecutablePath: string;
  proxyServer: string;
  profileDir: string;
  forensicsDir: string;
  forensicsMaxMB: number;
  forensicsMaxDays: number;
  selectorsPath: string;
  defaultDeadlineMs: number;
  watchdogIntervalMs: number;
  maxMatchTabs: number;
}

function parseBool(v: string | undefined, fallback: boolean): boolean {
  if (v === undefined || v.trim() === "") return fallback;
  return ["1", "true", "yes", "on"].includes(v.trim().toLowerCase());
}

export function loadAppConfig(): AppConfig {
  const defaultChannel = "chrome";
  return {
    host: process.env.FB_HOST?.trim() || "127.0.0.1",
    port: Number(process.env.FB_PORT || "18080"),
    secret: process.env.FB_SECRET?.trim() || "",
    headless: parseBool(process.env.FB_HEADLESS, false),
    chromeChannel: process.env.FB_CHROME_CHANNEL?.trim() ?? defaultChannel,
    chromeExecutablePath: process.env.FB_CHROME_EXECUTABLE?.trim() || "",
    proxyServer: process.env.FB_PROXY?.trim() || "",
    profileDir: path.resolve(ROOT_DIR, process.env.FB_PROFILE_DIR?.trim() || "profile/default"),
    forensicsDir: path.resolve(ROOT_DIR, process.env.FB_FORENSICS_DIR?.trim() || "forensics"),
    forensicsMaxMB: Number(process.env.FB_FORENSICS_MAX_MB || "300"),
    forensicsMaxDays: Number(process.env.FB_FORENSICS_MAX_DAYS || "3"),
    selectorsPath: path.resolve(ROOT_DIR, process.env.FB_SELECTORS_PATH?.trim() || "config/selectors.json"),
    defaultDeadlineMs: Number(process.env.FB_DEFAULT_DEADLINE_MS || "6000"),
    watchdogIntervalMs: Number(process.env.FB_WATCHDOG_INTERVAL_MS || "45000"),
    maxMatchTabs: Math.max(2, Number(process.env.FB_MAX_MATCH_TABS || "6")),
  };
}

export function loadSelectorConfig(filePath: string): SelectorConfig {
  const raw = fs.readFileSync(filePath, "utf-8");
  return JSON.parse(raw) as SelectorConfig;
}
