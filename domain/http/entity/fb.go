package entity

import "encoding/json"

// FBSession is a player session returned by the configured token endpoint.
type FBSession struct {
	Token        string `json:"token"`
	FBLaunchURL  string `json:"fbLaunchUrl"`
	ServerInfo   struct {
		APIServerAddress string `json:"apiServerAddress"`
	} `json:"serverInfo"`
}

type FBListMatchesParams struct {
	SportID      int    `json:"sportId"`
	LeagueID     int64  `json:"leagueId,omitempty"`
	Type         int    `json:"type"`
	Current      int    `json:"current"`
	Size         int    `json:"size"`
	LanguageType string `json:"languageType"`
	OddsType     int    `json:"oddsType"`
}

type FBSelection struct {
	MatchID  int64 `json:"matchId"`
	MarketID int64 `json:"marketId"`
	Type     int   `json:"type"`
	OddsType int   `json:"oddsType"`
}

type FBSelectionQuote struct {
	MarketID   int64       `json:"mid"`
	PreviousID int64       `json:"omid"`
	SaleStatus *int        `json:"ss"`
	MinStake   json.Number `json:"smin"`
	MaxStake   json.Number `json:"smax"`
	Option     *FBOption   `json:"op"`
}

type FBMatchPage struct {
	Current   int       `json:"current"`
	Size      int       `json:"size"`
	Total     *int      `json:"total"`
	PageTotal *int      `json:"pageTotal"`
	Records   []FBMatch `json:"records"`
}

type FBMatch struct {
	ID          int64           `json:"id"`
	SportID     int             `json:"sid"`
	StartsAtMS  int64           `json:"bt"`
	Type        int             `json:"ty"`
	MatchStatus *int            `json:"ms"`
	SaleStatus  *int            `json:"ss"`
	League      FBName          `json:"lg"`
	Teams       []FBName        `json:"ts"`
	Groups      []FBMarketGroup `json:"mg"`
}

type FBName struct {
	ID   int64  `json:"id"`
	Name string `json:"na"`
}

type FBMarketGroup struct {
	MarketType int        `json:"mty"`
	Period     int        `json:"pe"`
	Name       string     `json:"nm"`
	Markets    []FBMarket `json:"mks"`
}

type FBMarket struct {
	ID         int64      `json:"id"`
	SaleStatus *int       `json:"ss"`
	Line       string     `json:"li"`
	Options    []FBOption `json:"op"`
}

type FBOption struct {
	Type  int         `json:"ty"`
	Name  string      `json:"na"`
	Label string      `json:"nm"`
	Odds  json.Number `json:"od"`
	Line  string      `json:"li"`
}
