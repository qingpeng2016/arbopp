export type FBBetStatus =
  | "CONFIRMED"
  | "DRY_RUN_READY"
  | "REJECTED_PRECHECK"
  | "REJECTED_EXCHANGE"
  | "PENDING_CONFIRM"
  | "UNKNOWN";

export type WorkerState = "BOOTING" | "READY" | "BUSY" | "NEED_AUTH" | "DEGRADED";

export interface FBPlaceBetReq {
  client_order_id: string;
  arb_opp_no?: string;
  map_key?: string;
  league_id?: number;
  match_id: number;
  market_id: number;
  market_type: number;
  period: number;
  selection_type: number; // 1=Home(主), 2=Away(客), 3=Draw(和)
  stake: number;
  expected_odds: number;
  min_odds: number;
  currency?: string;
  odds_accept_policy?: "NONE" | "HIGHER_ONLY";
  deadline_ms?: number;
  dry_run?: boolean;
  /** 测试用：填完金额后停住，即使在 fb.vip 也不点确认投注 */
  stop_before_submit?: boolean;
  match_name?: string;
  outcome_name?: string;
  league_name?: string;
}

export interface FBPlaceBetTiming {
  recv_ms: number;
  nav_done_ms: number;
  quote_verified_ms: number;
  submit_click_ms: number;
  exchange_ms: number;
  known_ms: number;
}

export interface FBLiveQuoteSnap {
  market_id: number;
  selection_type: number;
  sale_status: number;
  odds: number;
  min_stake: number;
  max_stake: number;
  raw_url: string;
}

export interface FBBetSlipVerify {
  match_text: string;
  league_text: string;
  market_text: string;
  option_text: string;
  odds: number;
  min_stake: number;
  max_stake: number;
  item_count: number;
}

export interface FBPlaceBetResp {
  client_order_id: string;
  status: FBBetStatus;
  platform_order_id: string;
  accepted_odds: number;
  accepted_stake: number;
  potential_payout: number;
  reject_code?: string;
  reject_reason?: string;
  live_quote?: FBLiveQuoteSnap;
  betslip_verify?: FBBetSlipVerify;
  timing: FBPlaceBetTiming;
  forensics_path?: string;
  screenshot_path?: string;
}

export interface FBOrderStatusResp {
  client_order_id: string;
  platform_order_id: string;
  status: FBBetStatus;
  accepted_odds: number;
  accepted_stake: number;
  reject_reason?: string;
  updated_at_ms: number;
}

export interface FBTrioPage {
  selection_type: number;
  /** YES=主，NO=客，和=平 */
  label: "YES" | "NO" | "和";
  side: "主" | "客" | "和";
  ok: boolean;
  odds: string;
  reason?: string;
}

export interface FBTrioResp {
  ok: boolean;
  match_id: number;
  pages: FBTrioPage[];
  reason?: string;
}

export interface FBFavoriteCalibSlot {
  selection_type: number;
  label: "YES" | "NO" | "和";
  side: "主" | "客" | "和";
  kind: "odds" | "lock" | "miss";
  locked: boolean;
  odds?: string;
  click_x?: number;
  click_y?: number;
}

export interface FBFavoriteCalibMatch {
  match_id: number;
  home: string;
  away: string;
  league?: string;
  on_screen: boolean;
  /** 关注列表主滚动容器的 scrollTop，与 click_x/y 成对使用 */
  list_scroll_top?: number;
  slots: FBFavoriteCalibSlot[];
  reason?: string;
}

export interface FBCalibrateFavoritesResp {
  ok: boolean;
  url?: string;
  matches: FBFavoriteCalibMatch[];
  /** 已写入 executor 缓存、可下单的场次数（不含锁盘跳过） */
  cached_count: number;
  /** localStorage 收藏总数 */
  favorites_total?: number;
  /** 独赢全锁、未计入 cached 的场次数 */
  locked_skip_count?: number;
  reason?: string;
}

export interface FBFavoriteMatchesReq {
  match_ids?: number[];
  /** 从 MySQL market 表解析未来 N 小时内 FB 场次，与 match_ids 二选一 */
  hours?: number;
  /** 收藏后打开「我的关注」逐场校验行是否在屏上 */
  verify?: boolean;
}

export interface FBFavoriteMatchResult {
  match_id: number;
  home?: string;
  away?: string;
  league?: string;
  sport_id?: number;
  league_id?: number;
  ok: boolean;
  already_in_storage?: boolean;
  storage_updated?: boolean;
  store_updated?: boolean;
  starred_on_list?: boolean;
  on_favorites_page?: boolean;
  reason?: string;
}

export interface FBFavoriteMatchesResp {
  ok: boolean;
  results: FBFavoriteMatchResult[];
  verified_on_favorites_page: boolean;
  favorites_page_count: number;
  reason?: string;
  db_match_count?: number;
  resolved_match_ids?: number[];
}

export interface FBMarketLockReq {
  match_id: number;
  market_id?: number;
  market_type?: number;
  period?: number;
  selection_type: number;
}

export interface FBMarketLockResp {
  ok: boolean;
  match_id: number;
  selection_type: number;
  locked: boolean;
  home?: string;
  away?: string;
  market_id?: number;
  sale_status?: number;
  odds?: number;
  api_locked?: boolean;
  ui_locked?: boolean;
  reason?: string;
}

export interface FBPrewarmReq {
  match_id: number;
  league_id?: number;
  match_name?: string;
  outcome_name?: string;
  league_name?: string;
  market_id?: number;
  selection_type?: number;
  /** 导航到本场后点选 1X2，注单栏留单注项，供下次 place-bet 走 stake-only 快路径 */
  pin_selection?: boolean;
}

export interface FBHealthResp {
  ok: boolean;
  state: WorkerState;
  logged_in: boolean;
  account_name: string;
  balance_text: string;
  current_url: string;
  active_match_id: number;
  match_tabs?: number;
  match_tab_ids?: number[];
  busy: boolean;
  idempotency_size: number;
  recent_sniff_count: number;
  last_error?: string;
  updated_at_ms: number;
}

export interface SniffRecord {
  ts_ms: number;
  method: string;
  url: string;
  status: number;
  category: "quote" | "bet" | "order_status" | "match_detail" | "balance" | "other";
  request_body?: unknown;
  response_body?: unknown;
}
