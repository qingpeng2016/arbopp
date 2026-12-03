package sxbet

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

func (c *Client) GetBestOdds(ctx context.Context, marketHashes []string) ([]entity.SxbetBestOdds, error) {
	if len(marketHashes) == 0 {
		return nil, nil
	}
	if len(marketHashes) > 100 {
		return nil, fmt.Errorf("sxbet best odds: max 100 market hashes")
	}
	var response struct {
		Status string `json:"status"`
		Data   struct {
			BestOdds []entity.SxbetBestOdds `json:"bestOdds"`
		} `json:"data"`
	}
	// The shared orderbook converter expects the default maker perspective.
	query := url.Values{"marketHashes": {strings.Join(marketHashes, ",")}}
	if err := c.doGET(ctx, "/orders-v3/odds/best", query, &response); err != nil {
		return nil, err
	}
	if !strings.EqualFold(response.Status, "success") {
		return nil, fmt.Errorf("sxbet best odds: status=%s", response.Status)
	}
	return response.Data.BestOdds, nil
}
