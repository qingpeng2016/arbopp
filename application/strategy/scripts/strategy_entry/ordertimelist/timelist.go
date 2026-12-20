// Package ordertimelist 定义 orders.time_list JSON（全流程毫秒时间戳）。
package ordertimelist

import (
	"encoding/json"
	"strings"
)

const Version = 1

const (
	TriggerWS    = "ws"
	TriggerHTTP  = "http"
	TriggerHedge = "hedge"
)

// TerminalPair 交易所终态时刻 vs 本进程获知终态时刻。
type TerminalPair struct {
	ExchangeMS *int64 `json:"exchange_ms,omitempty"`
	KnownMS    int64  `json:"known_ms,omitempty"`
}

// TimeList 单次 Fire / 单次 HEDGE 腿的时间线（发起方多平台 key，对端单 key）。
type TimeList struct {
	V           int                     `json:"v"`
	TriggerMS   int64                   `json:"trigger_ms"`
	TriggerKind string                  `json:"trigger_kind"` // ws | http | hedge
	PreAPIMS    map[string]int64        `json:"pre_api_ms"`
	WaitMS      map[string]int64        `json:"wait_ms,omitempty"`
	TerminalMS  map[string]TerminalPair `json:"terminal_ms"`
}

func NewWS(triggerMS int64) *TimeList {
	return newList(triggerMS, TriggerWS)
}

func NewHTTP(triggerMS int64) *TimeList {
	return newList(triggerMS, TriggerHTTP)
}

func NewHedge(triggerMS int64) *TimeList {
	return newList(triggerMS, TriggerHedge)
}

func newList(triggerMS int64, kind string) *TimeList {
	if triggerMS < 0 {
		triggerMS = 0
	}
	return &TimeList{
		V:           Version,
		TriggerMS:   triggerMS,
		TriggerKind: strings.TrimSpace(kind),
		PreAPIMS:    map[string]int64{},
		WaitMS:      map[string]int64{},
		TerminalMS:  map[string]TerminalPair{},
	}
}

// SetWait records time spent in a local submission gate before the exchange
// request was started. It keeps replay and latency analysis honest when an
// account-level throttle deliberately delays one leg.
func (t *TimeList) SetWait(platform string, waitMS int64) {
	if t == nil || waitMS <= 0 {
		return
	}
	p := normPlatform(platform)
	if p == "" {
		return
	}
	if t.WaitMS == nil {
		t.WaitMS = map[string]int64{}
	}
	t.WaitMS[p] = waitMS
}

func normPlatform(platform string) string {
	return strings.ToUpper(strings.TrimSpace(platform))
}

// SetPreAPI 请求发出前（TCP HEDGE 写出前 / 交易所 POST 前）。
func (t *TimeList) SetPreAPI(platform string, ms int64) {
	if t == nil {
		return
	}
	p := normPlatform(platform)
	if p == "" || ms <= 0 {
		return
	}
	if t.PreAPIMS == nil {
		t.PreAPIMS = map[string]int64{}
	}
	t.PreAPIMS[p] = ms
}

// SetTerminal 记录终态；exchangeMS 为空表示发起方 relay 等场景无交易所回报时刻。
func (t *TimeList) SetTerminal(platform string, exchangeMS *int64, knownMS int64) {
	if t == nil {
		return
	}
	p := normPlatform(platform)
	if p == "" {
		return
	}
	if t.TerminalMS == nil {
		t.TerminalMS = map[string]TerminalPair{}
	}
	pair := TerminalPair{KnownMS: knownMS}
	if exchangeMS != nil && *exchangeMS > 0 {
		pair.ExchangeMS = exchangeMS
	}
	t.TerminalMS[p] = pair
}

// JSON 序列化为 orders.time_list 列。
func (t *TimeList) JSON() string {
	if t == nil {
		return ""
	}
	b, err := json.Marshal(t)
	if err != nil {
		return ""
	}
	return string(b)
}

// MergeSendTiming 将单腿 Timing 合并进 Fire 时间线。
func (t *TimeList) MergeSendTiming(platform string, preAPI, exchangeMS, knownMS int64) {
	if t == nil {
		return
	}
	p := normPlatform(platform)
	if p == "" {
		return
	}
	if preAPI > 0 {
		if t.PreAPIMS == nil {
			t.PreAPIMS = map[string]int64{}
		}
		if _, exists := t.PreAPIMS[p]; !exists {
			t.SetPreAPI(p, preAPI)
		}
	}
	var ex *int64
	if exchangeMS > 0 {
		ex = &exchangeMS
	}
	if knownMS > 0 {
		t.SetTerminal(p, ex, knownMS)
	}
}
