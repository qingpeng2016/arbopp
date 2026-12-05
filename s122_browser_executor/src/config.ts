import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
export const ROOT_DIR = path.resolve(__dirname, "..");

export interface SelectorConfig {
  spaPath: string;
  leagueHash: string;
  selectors: {
    lobbyLoggedInTexts: string[];
    lobbyLoginTexts: string[];
    sportsNavText: string;
    fbCardText: string;
    enterGameText: string;
    fbHomeMarkers: string[];
    loggedInIndicators: string[];
    loginModalIndicators: string[];
    searchTrigger: string[];
    searchInput: string[];
    betSlipContainer: string[];
  };
}

export interface AppConfig {
  host: string;
  port: number;
  headless: boolean;
  chromeChannel: string;
  chromeExecutablePath: string;
  proxyServer: string;
  profileDir: string;
  forensicsDir: string;
  selectorsPath: string;
  entryURL: string;
  lineCachePath: string;
  lineMaxAgeMs: number;
  loginWaitMs: number;
}

function parseBool(v: string | undefined, fallback: boolean): boolean {
  if (v === undefined || v.trim() === "") return fallback;
  return ["1", "true", "yes", "on"].includes(v.trim().toLowerCase());
}

export function loadAppConfig(): AppConfig {
  return {
    host: process.env.S122_HOST?.trim() || "127.0.0.1",
    port: Number(process.env.S122_PORT || "18081"),
    headless: parseBool(process.env.S122_HEADLESS, false),
    chromeChannel: process.env.S122_CHROME_CHANNEL?.trim() ?? "chrome",
    chromeExecutablePath: process.env.S122_CHROME_EXECUTABLE?.trim() || "",
    proxyServer: process.env.S122_PROXY?.trim() || "",
    profileDir: path.resolve(ROOT_DIR, process.env.S122_PROFILE_DIR?.trim() || "profile/default"),
    forensicsDir: path.resolve(ROOT_DIR, "forensics"),
    selectorsPath: path.resolve(ROOT_DIR, "config/selectors.json"),
    entryURL: process.env.S122_ENTRY?.trim() || "https://122.com/",
    lineCachePath: path.resolve(ROOT_DIR, "line_state.json"),
    lineMaxAgeMs: Number(process.env.S122_LINE_MAX_AGE_MS || String(30 * 60 * 1000)),
    loginWaitMs: Number(process.env.S122_LOGIN_WAIT_MS || String(10 * 60 * 1000)),
  };
}

export function loadSelectors(file: string): SelectorConfig {
  return JSON.parse(fs.readFileSync(file, "utf8")) as SelectorConfig;
}
