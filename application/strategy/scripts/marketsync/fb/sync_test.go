package fb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"go.uber.org/zap/zapcore"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/batch"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	fbhttp "github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/http/crypto/prediction/fb"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (rt roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "fb_sync_test_log_*")
	logger.NewLogger("fb_sync_test", dir, zapcore.InfoLevel)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

type memoryWriter struct {
	persistentrepo.FBMarketSnapshotRepo
	batches []batch.FixtureOutcome
	closed  bool
}

func (w *memoryWriter) SaveFixture(_ context.Context, fixture *persistententity.Market, options []*persistententity.MarketOutcome, observedAtMS int64) error {
	if observedAtMS <= 0 {
		return errors.New("FB fixture snapshot has no time")
	}
	w.batches = append(w.batches, batch.FixtureOutcome{Fixtures: []*persistententity.Market{fixture}, Outcomes: options})
	return nil
}

func (w *memoryWriter) CloseMissingFixtures(_ context.Context, category, sub string, fixtures map[string]struct{}, startedAtMS int64) error {
	if category != "Sports" || sub != "Football" || len(fixtures) != 1 || startedAtMS <= 0 {
		return errors.New("unexpected FB stale reconciliation scope")
	}
	w.closed = true
	return nil
}

func (w *memoryWriter) FixtureRefreshMeta(_ context.Context, _, _ string, platformMarketIDs []string) (map[string]persistentrepo.FixtureRefreshMeta, error) {
	return map[string]persistentrepo.FixtureRefreshMeta{}, nil
}

func (w *memoryWriter) PriorityFixtureIDs(_ context.Context, _, _ string, _ int) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

func TestMarketSyncWithFBResponses(t *testing.T) {
	for _, tc := range []struct {
		name               string
		detailError        bool
		detailLimited      bool
		missingSnapshot    bool
		detailInaccessible bool
	}{
		{name: "records fixtures and decimal odds"},
		{name: "detail failure skips stale reconciliation", detailError: true},
		{name: "rate limiting skips stale reconciliation", detailLimited: true},
		{name: "omitted markets do not invalidate existing options", missingSnapshot: true},
		{name: "inaccessible detail does not close stale markets", detailInaccessible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tokenURL = "https://token.example/splive/app/getProdFbToken"
			const appBase = "https://app.example"
			var requests []string
			client, err := fbhttp.New(tokenURL, appBase, &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				if req.URL.String() == tokenURL {
					if req.Method != http.MethodGet || req.Header.Get("Authorization") != "" {
						t.Error("invalid token request")
					}
					return jsonResponse(`{"code":0,"data":{"token":"test-token","serverInfo":{"apiServerAddress":"https://app.example/"}}}`), nil
				}
				if req.URL.Host != "app.example" || req.Method != http.MethodPost || req.Header.Get("Authorization") != "test-token" {
					t.Error("invalid app request")
				}
				var args struct {
					MatchID  int64 `json:"matchId"`
					Current  int   `json:"current"`
					SportID  int   `json:"sportId"`
					Type     int   `json:"type"`
					LeagueID int64 `json:"leagueId"`
				}
				if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
					return nil, err
				}
				switch req.URL.Path {
				case "/v1/match/getList":
					if args.SportID != 1 || args.LeagueID != 0 || args.Type != 3 || args.Current < 1 || args.Current > 2 {
						t.Error("invalid list parameters")
					}
					// One fixture may appear twice if a live list shifts across pages.
					return jsonResponse(`{"code":0,"success":true,"data":{"size":1,"total":2,"pageTotal":2,"records":[{"id":42,"sid":1,"ty":2,"bt":1796054400000,"lg":{"id":11,"na":"League"},"ts":[{"na":"Home"},{"na":"Away"}]}]}}`), nil
				case "/v1/match/getMatchDetail":
					if args.MatchID != 42 {
						t.Error("invalid detail matchId")
					}
					if tc.detailLimited {
						resp := jsonResponse("")
						resp.StatusCode = http.StatusTooManyRequests
						resp.Header = http.Header{"Retry-After": {"120"}}
						return resp, nil
					}
					if tc.detailInaccessible {
						resp := jsonResponse("")
						resp.StatusCode = http.StatusForbidden
						return resp, nil
					}
					if tc.detailError {
						return jsonResponse(`{"code":99,"success":false}`), nil
					}
					if tc.missingSnapshot {
						return jsonResponse(`{"code":0,"data":{"id":42}}`), nil
					}
					return jsonResponse(`{"code":0,"data":{"id":42,"mg":[{"mty":1005,"pe":1001,"nm":"Full Time Result","mks":[{"id":123,"ss":1,"op":[{"ty":1,"na":"Home","od":2.25},{"ty":2,"na":"Away","od":-999},{"ty":3,"na":"Draw"}]}]}]}}`), nil
				default:
					return nil, errors.New("unexpected request")
				}
			})})
			if err != nil {
				t.Fatal(err)
			}
			session, err := client.GetSession(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			writer := &memoryWriter{}
			stats, err := (Syncer{API: client, Snapshots: writer}).SyncCategory(t.Context(), session, persistententity.ConfigMarketCategory{
				SubCategory: "Football", SportCN: "足球",
				ConfigJSON: `{"sport_id":1,"match_types":[3],"league_aliases":[{"league_id":11,"name":"英超","name_en":"Premier League"}]}`,
			}, 1)
			if len(requests) != 4 {
				t.Fatalf("requests = %v, want one token, two list pages, one detail", requests)
			}
			if tc.detailInaccessible {
				if err != nil || writer.closed || len(writer.batches) != 0 || stats.Fixtures != 0 {
					t.Fatalf("inaccessible details must skip close: err=%v closed=%t batches=%d stats=%+v",
						err, writer.closed, len(writer.batches), stats)
				}
				return
			}
			if tc.detailError || tc.detailLimited || tc.missingSnapshot {
				if tc.detailLimited && !errors.Is(err, httprepo.ErrFBRateLimited) {
					t.Fatalf("expected pause to preserve HTTP 429: %v", err)
				}
				if err == nil || writer.closed || len(writer.batches) != 0 {
					t.Fatalf("failure must leave markets untouched, err=%v, closed=%t", err, writer.closed)
				}
				return
			}
			if err != nil || !writer.closed || stats.Fixtures != 1 || stats.Outcomes != 3 || len(writer.batches) != 1 {
				t.Fatalf("stats=%+v err=%v closed=%t", stats, err, writer.closed)
			}
			b := writer.batches[0]
			if got := b.Fixtures[0]; got.Platform != "FB" || got.PlatformMarketID != "42" || *got.Name != "Home vs Away" ||
				*got.League != "League" || *got.Competition != "英超" || *got.CompetitionEn != "Premier League" || !got.HasAlignedFBLeague() {
				t.Fatalf("unexpected fixture: %+v", got)
			}
			for i, want := range []string{"2.25", "-999", ""} {
				got := b.Outcomes[i]
				var cfg snapshot
				if err := json.Unmarshal([]byte(*got.Config), &cfg); err != nil {
					t.Fatal(err)
				}
				if cfg.DecimalOdds.String() != want || cfg.MarketType != 1005 || cfg.Period != 1001 || cfg.ObservedMS == 0 ||
					cfg.QuoteAvailable != (i == 0) || cfg.SaleStatus != []int{1, 0, 0}[i] || cfg.SourceSaleStatus == nil || *cfg.SourceSaleStatus != 1 ||
					got.PlatformMarketOutcomeID != []string{"123:1", "123:2", "123:3"}[i] || got.OutcomeType != "fb_odds" ||
					*got.Competition != "英超" || *got.CompetitionEn != "Premier League" {
					t.Fatalf("unexpected option: id=%s snapshot=%+v", got.PlatformMarketOutcomeID, cfg)
				}
			}
		})
	}
}

func TestGetSessionAcceptsSessionSpecificAppHost(t *testing.T) {
	client, err := fbhttp.New("https://token.example/token", "https://app.example", &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "token.example" {
			t.Errorf("unexpected request to %s", req.URL.Host)
		}
		return jsonResponse(`{"code":0,"data":{"token":"test-token","serverInfo":{"apiServerAddress":"https://other.example"}}}`), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.GetSession(t.Context())
	if err != nil || session.Token != "test-token" || session.ServerInfo.APIServerAddress != "https://other.example" {
		t.Fatalf("session-specific APP API address should be accepted: session=%+v err=%v", session, err)
	}
}
