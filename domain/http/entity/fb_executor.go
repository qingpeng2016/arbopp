package entity

// FBPlaceBetReq is sent from arbopp to the persistent fb_browser_executor daemon.
type FBPlaceBetReq struct {
	ClientOrderID    string  `json:"client_order_id"`
	ArbOppNo         string  `json:"arb_opp_no,omitempty"`
	MapKey           string  `json:"map_key,omitempty"`
	LeagueID         int64   `json:"league_id,omitempty"`
	MatchID          int64   `json:"match_id"`
	MarketID         int64   `json:"market_id"`
	MarketType       int     `json:"market_type"`
	Period           int     `json:"period"`
	SelectionType    int     `json:"selection_type"` // 1=Home(主), 2=Away(客), 3=Draw(和)
	Stake            float64 `json:"stake"`
	ExpectedOdds     float64 `json:"expected_odds"`
	MinOdds          float64 `json:"min_odds"`
	Currency         string  `json:"currency,omitempty"`
	OddsAcceptPolicy string  `json:"odds_accept_policy,omitempty"` // NONE | HIGHER_ONLY
	DeadlineMS       int64   `json:"deadline_ms,omitempty"`
	DryRun           bool    `json:"dry_run"`
	MatchName        string  `json:"match_name,omitempty"`
	OutcomeName      string  `json:"outcome_name,omitempty"`
	LeagueName       string  `json:"league_name,omitempty"`
}

type FBPlaceBetTiming struct {
	RecvMS          int64 `json:"recv_ms"`
	NavDoneMS       int64 `json:"nav_done_ms"`
	QuoteVerifiedMS int64 `json:"quote_verified_ms"`
	SubmitClickMS   int64 `json:"submit_click_ms"`
	ExchangeMS      int64 `json:"exchange_ms"`
	KnownMS         int64 `json:"known_ms"`
}

type FBLiveQuoteSnap struct {
	MarketID      int64   `json:"market_id"`
	SelectionType int     `json:"selection_type"`
	SaleStatus    int     `json:"sale_status"`
	Odds          float64 `json:"odds"`
	MinStake      float64 `json:"min_stake"`
	MaxStake      float64 `json:"max_stake"`
	RawURL        string  `json:"raw_url"`
}

type FBBetSlipVerify struct {
	MatchText  string  `json:"match_text"`
	LeagueText string  `json:"league_text"`
	MarketText string  `json:"market_text"`
	OptionText string  `json:"option_text"`
	Odds       float64 `json:"odds"`
	MinStake   float64 `json:"min_stake"`
	MaxStake   float64 `json:"max_stake"`
	ItemCount  int     `json:"item_count"`
}

type FBPlaceBetResp struct {
	ClientOrderID   string           `json:"client_order_id"`
	Status          string           `json:"status"` // CONFIRMED | DRY_RUN_READY | REJECTED_PRECHECK | REJECTED_EXCHANGE | PENDING_CONFIRM | UNKNOWN
	PlatformOrderID string           `json:"platform_order_id"`
	AcceptedOdds    float64          `json:"accepted_odds"`
	AcceptedStake   float64          `json:"accepted_stake"`
	PotentialPayout float64          `json:"potential_payout"`
	RejectCode      string           `json:"reject_code,omitempty"`
	RejectReason    string           `json:"reject_reason,omitempty"`
	LiveQuote       *FBLiveQuoteSnap `json:"live_quote,omitempty"`
	BetSlipVerify   *FBBetSlipVerify `json:"betslip_verify,omitempty"`
	Timing          FBPlaceBetTiming `json:"timing"`
	ForensicsPath   string           `json:"forensics_path,omitempty"`
	ScreenshotPath  string           `json:"screenshot_path,omitempty"`
}

type FBOrderStatusResp struct {
	ClientOrderID   string  `json:"client_order_id"`
	PlatformOrderID string  `json:"platform_order_id"`
	Status          string  `json:"status"`
	AcceptedOdds    float64 `json:"accepted_odds"`
	AcceptedStake   float64 `json:"accepted_stake"`
	RejectReason    string  `json:"reject_reason,omitempty"`
	UpdatedAtMS     int64   `json:"updated_at_ms"`
}

type FBPrewarmReq struct {
	MatchID       int64  `json:"match_id"`
	LeagueID      int64  `json:"league_id,omitempty"`
	MatchName     string `json:"match_name,omitempty"`
	OutcomeName   string `json:"outcome_name,omitempty"`
	LeagueName    string `json:"league_name,omitempty"`
	MarketID      int64  `json:"market_id,omitempty"`
	SelectionType int    `json:"selection_type,omitempty"`
	PinSelection  bool   `json:"pin_selection,omitempty"`
}

type FBFavoriteCalibSlot struct {
	SelectionType int     `json:"selection_type"`
	Label         string  `json:"label"`
	Side          string  `json:"side"`
	Kind          string  `json:"kind"`
	Locked        bool    `json:"locked"`
	Odds          string  `json:"odds,omitempty"`
	ClickX        int     `json:"click_x,omitempty"`
	ClickY        int     `json:"click_y,omitempty"`
}

type FBFavoriteCalibMatch struct {
	MatchID  int64                  `json:"match_id"`
	Home     string                 `json:"home"`
	Away     string                 `json:"away"`
	League   string                 `json:"league,omitempty"`
	OnScreen bool                   `json:"on_screen"`
	Slots    []FBFavoriteCalibSlot  `json:"slots"`
	Reason   string                 `json:"reason,omitempty"`
}

type FBMarketLockReq struct {
	MatchID       int64 `json:"match_id"`
	MarketID      int64 `json:"market_id,omitempty"`
	MarketType    int   `json:"market_type,omitempty"`
	Period        int   `json:"period,omitempty"`
	SelectionType int   `json:"selection_type"`
}

type FBMarketLockResp struct {
	OK            bool    `json:"ok"`
	MatchID       int64   `json:"match_id"`
	SelectionType int     `json:"selection_type"`
	Locked        bool    `json:"locked"`
	Home          string  `json:"home,omitempty"`
	Away          string  `json:"away,omitempty"`
	MarketID      int64   `json:"market_id,omitempty"`
	SaleStatus    int     `json:"sale_status,omitempty"`
	Odds          float64 `json:"odds,omitempty"`
	APILocked     bool    `json:"api_locked,omitempty"`
	UILocked      bool    `json:"ui_locked,omitempty"`
	Reason        string  `json:"reason,omitempty"`
}

type FBCalibrateFavoritesResp struct {
	OK          bool                   `json:"ok"`
	URL         string                 `json:"url,omitempty"`
	Matches     []FBFavoriteCalibMatch `json:"matches"`
	CachedCount int                    `json:"cached_count"`
	Reason      string                 `json:"reason,omitempty"`
}

type FBFavoriteMatchesReq struct {
	MatchIDs []int64 `json:"match_ids,omitempty"`
	Hours    float64 `json:"hours,omitempty"`
	Verify   bool    `json:"verify,omitempty"`
}

type FBFavoriteMatchResult struct {
	MatchID          int64  `json:"match_id"`
	Home             string `json:"home,omitempty"`
	Away             string `json:"away,omitempty"`
	League           string `json:"league,omitempty"`
	SportID          int    `json:"sport_id,omitempty"`
	LeagueID         int64  `json:"league_id,omitempty"`
	OK               bool   `json:"ok"`
	AlreadyInStorage bool   `json:"already_in_storage,omitempty"`
	StorageUpdated   bool   `json:"storage_updated,omitempty"`
	StoreUpdated     bool   `json:"store_updated,omitempty"`
	StarredOnList    bool   `json:"starred_on_list,omitempty"`
	OnFavoritesPage  bool   `json:"on_favorites_page,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

type FBFavoriteMatchesResp struct {
	OK                      bool                    `json:"ok"`
	Results                 []FBFavoriteMatchResult `json:"results"`
	VerifiedOnFavoritesPage bool                    `json:"verified_on_favorites_page"`
	FavoritesPageCount      int                     `json:"favorites_page_count"`
	Reason                  string                  `json:"reason,omitempty"`
	DBMatchCount            int                     `json:"db_match_count,omitempty"`
	ResolvedMatchIDs        []int64                 `json:"resolved_match_ids,omitempty"`
}

type FBExecutorHealthResp struct {
	OK               bool   `json:"ok"`
	State            string `json:"state"`
	LoggedIn         bool   `json:"logged_in"`
	AccountName      string `json:"account_name"`
	BalanceText      string `json:"balance_text"`
	CurrentURL       string `json:"current_url"`
	ActiveMatchID    int64  `json:"active_match_id"`
	Busy             bool   `json:"busy"`
	IdempotencySize  int    `json:"idempotency_size"`
	RecentSniffCount int    `json:"recent_sniff_count"`
	LastError        string `json:"last_error,omitempty"`
	UpdatedAtMS      int64  `json:"updated_at_ms"`
}
