package noderelay

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"time"
)

const maxFrame = 4 << 20

type Envelope struct {
	Type string `json:"type"`
}

const BookHTTPRound = "http_round"

// BookPayload mirrors market data over TCP. HTTP rounds carry a whole platform snapshot.
// ID = 平台盘口键（Poly token / Kalshi ticker / Predict hash 等），非 DB 自增 id。
type BookPayload struct {
	HTTPBooks               []BookPayload `json:"http_books,omitempty"`
	Type                    string  `json:"type"`
	MapKey                  string  `json:"map_key"`
	Platform                string  `json:"platform"`
	Kind                    string  `json:"kind"`
	ID                      string  `json:"id"` // 与对端内存簿 bookStore 键一致
	PlatformMarketOutcomeID string  `json:"platform_market_outcome_id,omitempty"`
	Bids                    []Level `json:"bids,omitempty"`
	Asks                    []Level `json:"asks,omitempty"`
	NotAsks                 []Level `json:"not_asks,omitempty"`
	NoBids                  []Level `json:"no_bids,omitempty"`
	Tick                    float64 `json:"tick,omitempty"`
	MinSize                 float64 `json:"min_size,omitempty"`
	TSUnixMs                int64   `json:"ts_unix_ms,omitempty"`
}

type Level struct {
	Price float64 `json:"p"`
	Size  float64 `json:"s"`
}

// HedgeCmd cross-node leg (peer executes local broker)。仅用交易平台 ID，不用 DB market_outcome.id。
type HedgeCmd struct {
	Type                    string  `json:"type"`
	ArbID                   string  `json:"arb_id,omitempty"`
	// ArbOppNo Fire 前内存单号（与 arb_id 同值）；对端 RELAY 落库关联，不等 DB 自增 id。
	ArbOppNo                string  `json:"arb_opp_no,omitempty"`
	MapKey                  string  `json:"map_key"`
	Platform                string  `json:"platform"`
	BookID                  string  `json:"book_id"` // 与 BOOK.ID / 内存簿键一致
	LegTokenID              string  `json:"leg_token_id,omitempty"` // Poly 吃单侧 token
	PlatformMarketOutcomeID string  `json:"platform_market_outcome_id,omitempty"`
	BuyYes                  bool    `json:"buy_yes"`
	Px                      float64 `json:"px"`
	Qty                     float64 `json:"qty"`
	StrategyType            string  `json:"strategy_type,omitempty"` // BINARY_YES_NO / ONE_X2_* 
	SideNo                  uint8   `json:"side_no,omitempty"`       // 组合内腿序号 1–3
	ClientOrderID           string  `json:"client_order_id,omitempty"`
	// InitiatorArbOppID 发起方 Fire 前写入共享库的 arb_binary_opportunity.id；对端 RELAY_IN 复用。
	InitiatorArbOppID uint `json:"initiator_arb_opp_id,omitempty"`
	// HedgeRecvUnixMs 对端 TCP 收到 HEDGE 帧的本地毫秒时间戳（落库 time_list.trigger_ms）。
	HedgeRecvUnixMs int64 `json:"hedge_recv_unix_ms,omitempty"`
}

// HedgeAck 历史帧类型；执单结果只写共享库 orders，不再经 TCP 回传。
type HedgeAck struct {
	Type              string  `json:"type"`
	ArbID             string  `json:"arb_id,omitempty"`
	MapKey            string  `json:"map_key"`
	Platform          string  `json:"platform"`
	BookID            string  `json:"book_id,omitempty"`
	BuyYes            bool    `json:"buy_yes,omitempty"`
	Px                float64 `json:"px,omitempty"`
	Qty               float64 `json:"qty,omitempty"`
	Status            string  `json:"status"` // FILLED / NO_FILL / PARTIAL / ERROR / DUPLICATE
	ErrMsg            string  `json:"err_msg,omitempty"`
	Fill              float64 `json:"fill"`
	Fee               float64 `json:"fee,omitempty"`
	ClientOrderID     string  `json:"client_order_id,omitempty"`
	PlatformOrderID   string  `json:"platform_order_id,omitempty"`
	TSUnixMs          int64   `json:"ts_unix_ms,omitempty"`
}

func DuplicateHedgeAck(cmd HedgeCmd) HedgeAck {
	return HedgeAck{
		Type:     "HEDGE_ACK",
		ArbID:    cmd.ArbID,
		MapKey:   cmd.MapKey,
		Platform: cmd.Platform,
		BookID:   cmd.BookID,
		BuyYes:   cmd.BuyYes,
		Px:       cmd.Px,
		Qty:      cmd.Qty,
		Status:          "DUPLICATE",
		ErrMsg:          "duplicate hedge leg",
		ClientOrderID:   LegClientOrderID(cmd.ArbID, cmd),
		TSUnixMs:        time.Now().UnixMilli(),
	}
}

func writeFrame(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(raw) > maxFrame {
		return io.ErrShortBuffer
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

func readFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > maxFrame {
		return nil, io.ErrUnexpectedEOF
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}