export type WorkerState = "BOOTING" | "NEED_AUTH" | "ENTERING" | "READY" | "BUSY" | "DEGRADED";

export interface OpenMarketReq {
  outcome_id: number;
  yes_token: string;
  shares: number;
  league_id: number;
  match_id: number;
  market_id: number;
  market_type: number;
  period: number;
  selection_type: number;
  match_name: string;
  outcome_name: string;
  league_name: string;
  expected_odds: number;
  force_resolve?: boolean;
  login_wait_ms?: number;
}

export interface OpenMarketResp {
  status: "OPENED" | "NEED_AUTH" | "NOT_FOUND";
  outcome_id: number;
  yes_token: string;
  shares: number;
  origin: string;
  page_url: string;
  match_name: string;
  outcome_name: string;
  league_id: number;
  match_id: number;
  market_id: number;
  selection_type: number;
  logged_in: boolean;
  slip_open: boolean;
  screenshot_path?: string;
  message: string;
}

export interface HealthResp {
  ok: boolean;
  state: WorkerState;
  logged_in: boolean;
  current_url: string;
  origin: string;
  busy: boolean;
  last_error?: string;
}
