import fs from "node:fs";
import path from "node:path";
import { parse as parseYaml } from "yaml";
import { ROOT_DIR } from "./config.js";

export interface ArboppMysqlBlock {
  user: string;
  password: string;
  host: string;
  db_name: string;
}

let cached: { file: string; db: ArboppMysqlBlock } | null = null;

function arboppRoot(): string {
  const fromEnv = (process.env.ARBOPP_ROOT || "").trim();
  if (fromEnv) return path.resolve(fromEnv);
  return path.resolve(ROOT_DIR, "..");
}

/** 仓库内零配置：读 conf/test.conf.yaml（与线上一致） */
export function resolveRunConfPath(): string {
  const explicit = (process.env.ARBOPP_RUN_CONF_PATH || "").trim();
  if (explicit) {
    return path.isAbsolute(explicit) ? explicit : path.resolve(arboppRoot(), explicit);
  }
  const file = path.join(arboppRoot(), "conf/test.conf.yaml");
  if (!fs.existsSync(file)) {
    throw new Error(
      `找不到 ../conf/test.conf.yaml（请在 arbopp 仓库里 npm run start，或设置 ARBOPP_MYSQL_DSN）`,
    );
  }
  return file;
}

function readMysqlMasterBlock(filePath: string): ArboppMysqlBlock {
  const raw = fs.readFileSync(filePath, "utf-8");
  const doc = parseYaml(raw) as { db?: Record<string, unknown> };
  const block = doc?.db;
  if (!block || typeof block !== "object") {
    throw new Error(`config ${filePath}: missing db section`);
  }
  const user = String(block.user ?? "").trim();
  const password = String(block.password ?? "");
  const host = String(block.host ?? "").trim();
  const db_name = String(block.db_name ?? "").trim();
  if (!user || !host || !db_name) {
    throw new Error(`config ${filePath}: db.user/host/db_name required`);
  }
  return { user, password, host, db_name };
}

/** 业务主库 db（与 Go conf db / market 表一致） */
export function loadArboppMysqlMaster(): ArboppMysqlBlock {
  if (cached) return cached.db;
  const file = resolveRunConfPath();
  const db = readMysqlMasterBlock(file);
  cached = { file, db };
  return db;
}

export function arboppMysqlConfigSource(): string {
  const dsn = (
    process.env.ARBOPP_MYSQL_DSN ||
    process.env.MYSQL_DSN ||
    process.env.DATABASE_URL ||
    ""
  ).trim();
  if (dsn) return "env:DSN";
  const file = cached?.file ?? resolveRunConfPath();
  return file;
}

export function splitMysqlHostPort(hostField: string): { host: string; port: number } {
  const raw = hostField.trim();
  if (!raw) return { host: "127.0.0.1", port: 3306 };
  const m = raw.match(/^(.*):(\d+)$/);
  if (m) return { host: m[1], port: Number(m[2]) };
  return { host: raw, port: 3306 };
}