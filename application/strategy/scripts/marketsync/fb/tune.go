package fb

import "time"

// SyncTune FB market_sync 轮询节奏（config_strategy group market_sync）。
type SyncTune struct {
	DetailTTLHotSec         int
	DetailTTLColdSec        int
	DetailMinInterval       time.Duration
	ColdDetailMaxPerRound   int
	PreEventPriorityMinutes int
}

func DefaultSyncTune() SyncTune {
	return SyncTune{
		DetailTTLHotSec:         90,
		DetailTTLColdSec:        300,
		DetailMinInterval:       100 * time.Millisecond,
		ColdDetailMaxPerRound:   250,
		PreEventPriorityMinutes: 60,
	}
}

func (t SyncTune) merged() SyncTune {
	d := DefaultSyncTune()
	if t.DetailTTLHotSec > 0 {
		d.DetailTTLHotSec = t.DetailTTLHotSec
	}
	if t.DetailTTLColdSec > 0 {
		d.DetailTTLColdSec = t.DetailTTLColdSec
	}
	if t.DetailMinInterval > 0 {
		d.DetailMinInterval = t.DetailMinInterval
	}
	if t.ColdDetailMaxPerRound > 0 {
		d.ColdDetailMaxPerRound = t.ColdDetailMaxPerRound
	}
	if t.PreEventPriorityMinutes > 0 {
		d.PreEventPriorityMinutes = t.PreEventPriorityMinutes
	}
	return d
}

func (t SyncTune) ttlMS(priority bool) int64 {
	sec := t.DetailTTLColdSec
	if priority {
		sec = t.DetailTTLHotSec
	}
	return int64(sec) * 1000
}