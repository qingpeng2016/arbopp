package fb

import (
	"sort"
	"strconv"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

type detailPlan struct {
	FetchIndices []int
	TTLKeepIDs   []string
	TTLSkipped   int
	ColdCapped   int
}

func buildDetailPlan(
	fixtures []httpentity.FBMatch,
	meta map[string]persistentrepo.FixtureRefreshMeta,
	priority map[string]struct{},
	nowMS int64,
	tune SyncTune,
) detailPlan {
	tune = tune.merged()
	active := string(prediction.MarketStatusActive)

	var ttlKeep []string
	var hot, newly, cold []int

	for i, f := range fixtures {
		id := strconv.FormatInt(f.ID, 10)
		m, known := meta[id]
		_, pri := priority[id]

		needsFetch := !known || m.Status != active
		if !needsFetch {
			ttl := tune.ttlMS(pri)
			if nowMS-m.ObservedAtMS < ttl {
				ttlKeep = append(ttlKeep, id)
				continue
			}
		}

		if pri {
			hot = append(hot, i)
		} else if needsFetch {
			newly = append(newly, i)
		} else {
			cold = append(cold, i)
		}
	}

	sort.Slice(cold, func(a, b int) bool {
		ida := strconv.FormatInt(fixtures[cold[a]].ID, 10)
		idb := strconv.FormatInt(fixtures[cold[b]].ID, 10)
		return meta[ida].ObservedAtMS < meta[idb].ObservedAtMS
	})

	capped := 0
	if tune.ColdDetailMaxPerRound > 0 && len(cold) > tune.ColdDetailMaxPerRound {
		capped = len(cold) - tune.ColdDetailMaxPerRound
		cold = cold[:tune.ColdDetailMaxPerRound]
	}

	fetch := make([]int, 0, len(hot)+len(newly)+len(cold))
	fetch = append(fetch, hot...)
	fetch = append(fetch, newly...)
	fetch = append(fetch, cold...)

	return detailPlan{
		FetchIndices: fetch,
		TTLKeepIDs:   ttlKeep,
		TTLSkipped:   len(ttlKeep),
		ColdCapped:   capped,
	}
}