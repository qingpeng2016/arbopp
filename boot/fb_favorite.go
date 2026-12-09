package boot

import (
	fbapp "github.com/gph-tech/fgmm-strategy-bitfinex/application/fb"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// NewFavoriteService wires DB + long-timeout fb_browser_executor client.
func NewFavoriteService(markets persistentrepo.MarketRepo, catalog *PlatformCatalog) *fbapp.FavoriteService {
	return fbapp.NewFavoriteService(markets, NewFBExecutorLongFromPlatform(catalog))
}