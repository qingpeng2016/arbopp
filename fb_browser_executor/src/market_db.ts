import mysql from "mysql2/promise";
import {
  arboppMysqlConfigSource,
  loadArboppMysqlMaster,
  splitMysqlHostPort,
  type ArboppMysqlBlock,
} from "./arbopp_mysql.js";

const FB_PLATFORM = "FB";

function mysqlOptionsFromEnvDsn(dsn: string): mysql.ConnectionOptions | null {
  const trimmed = dsn.trim();
  if (!trimmed) return null;
  try {
    const u = new URL(trimmed.startsWith("mysql://") ? trimmed : `mysql://${trimmed}`);
    const database = u.pathname.replace(/^\//, "");
    return {
      host: u.hostname,
      port: u.port ? Number(u.port) : 3306,
      user: decodeURIComponent(u.username),
      password: decodeURIComponent(u.password),
      database,
      timezone: "+00:00",
    };
  } catch {
    throw new Error("invalid ARBOPP_MYSQL_DSN / MYSQL_DSN");
  }
}

function mysqlOptionsFromArboppConf(block: ArboppMysqlBlock): mysql.ConnectionOptions {
  const { host, port } = splitMysqlHostPort(block.host);
  return {
    host,
    port,
    user: block.user,
    password: block.password,
    database: block.db_name,
    timezone: "+00:00",
  };
}

export function mysqlConnectionOptions(): mysql.ConnectionOptions {
  const dsn = (
    process.env.ARBOPP_MYSQL_DSN ||
    process.env.MYSQL_DSN ||
    process.env.DATABASE_URL ||
    ""
  ).trim();
  const fromEnv = mysqlOptionsFromEnvDsn(dsn);
  if (fromEnv) return fromEnv;
  return mysqlOptionsFromArboppConf(loadArboppMysqlMaster());
}

function parseHours(hours: number): { ok: boolean; seconds?: number; reason?: string } {
  if (!Number.isFinite(hours) || hours <= 0 || hours > 168) {
    return { ok: false, reason: "hours must be in (0, 168]" };
  }
  return { ok: true, seconds: Math.floor(hours * 3600) };
}

/** 与 arbopp market.ListEventStartWithinUTC + platform=FB 一致 */
export async function listFBMatchIDsWithinHours(hours: number): Promise<number[]> {
  const p = parseHours(hours);
  if (!p.ok || p.seconds == null) throw new Error(p.reason || "invalid hours");
  const opts = mysqlConnectionOptions();
  const conn = await mysql.createConnection(opts);
  try {
    const [rows] = await conn.execute(
      `
SELECT DISTINCT TRIM(m.platform_market_id) AS platform_market_id
FROM market m
WHERE m.status = 'ACTIVE'
  AND UPPER(TRIM(m.platform)) = ?
  AND m.platform_market_id IS NOT NULL
  AND TRIM(m.platform_market_id) <> ''
  AND TRIM(m.platform_market_id) REGEXP '^[0-9]+$'
  AND m.event_start_time IS NOT NULL
  AND TRIM(m.event_start_time) <> ''
  AND (
    COALESCE(
      STR_TO_DATE(
        REPLACE(REPLACE(SUBSTRING_INDEX(TRIM(m.event_start_time), '.', 1), 'Z', ''), 'T', ' '),
        '%Y-%m-%d %H:%i:%s'
      ),
      STR_TO_DATE(TRIM(m.event_start_time), '%Y-%m-%d %H:%i:%s')
    )
  ) > UTC_TIMESTAMP()
  AND (
    COALESCE(
      STR_TO_DATE(
        REPLACE(REPLACE(SUBSTRING_INDEX(TRIM(m.event_start_time), '.', 1), 'Z', ''), 'T', ' '),
        '%Y-%m-%d %H:%i:%s'
      ),
      STR_TO_DATE(TRIM(m.event_start_time), '%Y-%m-%d %H:%i:%s')
    )
  ) <= UTC_TIMESTAMP() + INTERVAL ? SECOND
ORDER BY platform_market_id ASC`,
      [FB_PLATFORM, p.seconds],
    );
    const ids: number[] = [];
    for (const row of rows as Array<{ platform_market_id?: string }>) {
      const n = Number(String(row.platform_market_id || "").trim());
      if (n > 0) ids.push(n);
    }
    return [...new Set(ids)];
  } finally {
    await conn.end();
  }
}

type RunningStrategyDesc = {
  groups?: Array<{ markets?: Record<string, number | string> }>;
};

/** 策略心跳在跑场次：stat_kv map_key_audit / market_running_count_strategy 里的 FB market.id → platform_market_id */
export async function listRunningFBMatchIDs(): Promise<number[]> {
  const opts = mysqlConnectionOptions();
  const conn = await mysql.createConnection(opts);
  try {
    const [rows] = await conn.execute(
      `SELECT description FROM stat_kv WHERE group_name = ? AND item_key = ? LIMIT 1`,
      ["map_key_audit", "market_running_count_strategy"],
    );
    const desc = String((rows as Array<{ description?: string | null }>)[0]?.description || "").trim();
    if (!desc) return [];
    const parsed = JSON.parse(desc) as RunningStrategyDesc;
    const rowIDs: number[] = [];
    for (const g of parsed.groups || []) {
      for (const [platform, raw] of Object.entries(g.markets || {})) {
        if (platform.toUpperCase() !== FB_PLATFORM) continue;
        const id = Number(raw);
        if (id > 0) rowIDs.push(id);
      }
    }
    const uniqueRows = [...new Set(rowIDs)];
    if (!uniqueRows.length) return [];
    const placeholders = uniqueRows.map(() => "?").join(",");
    const [markets] = await conn.execute(
      `SELECT TRIM(platform_market_id) AS platform_market_id
       FROM market
       WHERE id IN (${placeholders})
         AND UPPER(TRIM(platform)) = ?`,
      [...uniqueRows, FB_PLATFORM],
    );
    const ids: number[] = [];
    for (const row of markets as Array<{ platform_market_id?: string }>) {
      const n = Number(String(row.platform_market_id || "").trim());
      if (n > 0) ids.push(n);
    }
    return [...new Set(ids)];
  } finally {
    await conn.end();
  }
}

export function parseUpcomingHoursParam(raw: string | null | undefined): { hours: number } | { error: string } {
  const text = String(raw ?? "").trim();
  if (!text) return { error: "query hours required, (0,168]" };
  const hours = Number(text);
  const p = parseHours(hours);
  if (!p.ok) return { error: p.reason || "invalid hours" };
  return { hours };
}

export function logMysqlConfigHint(): void {
  try {
    const src = arboppMysqlConfigSource();
    const opts = mysqlConnectionOptions();
    console.log(`[fb-server] mysql: database=${opts.database} source=${src}`);
  } catch (err) {
    console.warn(`[fb-server] mysql config: ${String(err)}`);
  }
}