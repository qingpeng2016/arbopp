package makerarb

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// journalQuote 进程活着时记下的一笔实盘 SX 挂单。重启后用它找回已经成交、但交易所活跃列表里已经消失的单。
type journalQuote struct {
	OrderID          string    `json:"order_id"`
	ClientOrderID    string    `json:"client_order_id"`
	MarketHash       string    `json:"market_hash"`
	BuyYes           bool      `json:"buy_yes"`
	Price            float64   `json:"price"`
	PolyMaxSignPrice float64   `json:"poly_max_sign_price,omitempty"`
	PlacedAt         time.Time `json:"placed_at"`
	Pair             QuotePair `json:"pair"`
}

const quoteJournalCap = 200

type quoteJournal struct {
	mu   sync.Mutex
	path string
	byID map[string]journalQuote
}

func defaultQuoteJournalPath() string {
	if p := strings.TrimSpace(os.Getenv("MAKER_ARB_OPEN_QUOTES")); p != "" {
		return p
	}
	return "maker_arb_open_quotes.json"
}

func newQuoteJournal(path string) *quoteJournal {
	j := &quoteJournal{
		path: strings.TrimSpace(path),
		byID: map[string]journalQuote{},
	}
	if j.path == "" {
		j.path = defaultQuoteJournalPath()
	}
	j.load()
	return j
}

func (j *quoteJournal) load() {
	b, err := os.ReadFile(j.path)
	if err != nil || len(b) == 0 {
		return
	}
	var list []journalQuote
	if json.Unmarshal(b, &list) != nil {
		return
	}
	for _, q := range list {
		id := strings.TrimSpace(q.OrderID)
		if id == "" {
			continue
		}
		q.OrderID = id
		j.byID[id] = q
	}
}

func (j *quoteJournal) Upsert(q journalQuote) {
	if j == nil {
		return
	}
	id := strings.TrimSpace(q.OrderID)
	if id == "" {
		return
	}
	q.OrderID = id
	j.mu.Lock()
	defer j.mu.Unlock()
	j.byID[id] = q
	j.trimLocked()
	j.writeLocked()
}

func (j *quoteJournal) List() []journalQuote {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]journalQuote, 0, len(j.byID))
	for _, q := range j.byID {
		out = append(out, q)
	}
	return out
}

// Retain 只留下还没确认成交回补的单；其余从文件删掉。
func (j *quoteJournal) Retain(keep map[string]struct{}) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for id := range j.byID {
		if _, ok := keep[id]; !ok {
			delete(j.byID, id)
		}
	}
	j.writeLocked()
}

func (j *quoteJournal) trimLocked() {
	for len(j.byID) > quoteJournalCap {
		var oldestID string
		var oldest time.Time
		for id, q := range j.byID {
			if oldestID == "" || q.PlacedAt.Before(oldest) {
				oldestID = id
				oldest = q.PlacedAt
			}
		}
		if oldestID == "" {
			return
		}
		delete(j.byID, oldestID)
	}
}

func (j *quoteJournal) writeLocked() {
	list := make([]journalQuote, 0, len(j.byID))
	for _, q := range j.byID {
		list = append(list, q)
	}
	b, err := json.Marshal(list)
	if err != nil {
		return
	}
	dir := filepath.Dir(j.path)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, j.path)
}
