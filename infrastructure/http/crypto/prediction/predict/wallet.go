package predict

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"go.uber.org/zap"
)

const walletWSURL = "wss://ws.predict.fun/ws"

var errWalletInvalidJWT = errors.New("invalid_credentials")

// WatchWalletOrders 监听实盘钱包事件，供订单诊断使用。
func (c *Client) WatchWalletOrders(ctx context.Context, acc entity.PredictAccount) {
	if c.baseURL != defaultBaseURL {
		return
	}
	apiKey := strings.TrimSpace(acc.APIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	for ctx.Err() == nil {
		authCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		jwt, err := c.ensureJWT(authCtx, acc)
		cancel()
		if err == nil {
			connCtx, cancel := context.WithTimeout(ctx, 23*time.Hour)
			err = streamWalletOrders(connCtx, walletWSURL, apiKey, jwt, logWalletOrderEvent)
			cancel()
			if errors.Is(err, errWalletInvalidJWT) {
				c.jwtMu.Lock()
				for key, slot := range c.jwtByKey {
					if slot.token == jwt {
						delete(c.jwtByKey, key)
					}
				}
				c.jwtMu.Unlock()
			}
		} else {
			err = errors.New("authentication failed")
		}
		if ctx.Err() != nil {
			return
		}
		if log := logger.GetLogger(); log != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Warn("predict-wallet-ws-reconnect", zap.Error(err))
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type walletOrderEvent struct {
	Type      string `json:"type"`
	OrderID   string `json:"orderId"`
	OrderHash string `json:"orderHash"`
	Reason    string `json:"reason"`
	Timestamp int64  `json:"timestamp"`
	Details   struct {
		MarketID       int64  `json:"marketId"`
		Outcome        string `json:"outcome"`
		QuantityFilled string `json:"quantityFilled"`
	} `json:"details"`
}

func logWalletOrderEvent(event walletOrderEvent) {
	if log := logger.GetLogger(); log != nil {
		log.Info("predict-wallet-order-event",
			zap.String("event", event.Type),
			zap.String("order_id", event.OrderID),
			zap.String("order_hash", strings.ToLower(event.OrderHash)),
			zap.String("reason", event.Reason),
			zap.Int64("exchange_ms", event.Timestamp),
			zap.Int64("received_ms", time.Now().UnixMilli()),
			zap.Int64("market_id", event.Details.MarketID),
			zap.String("outcome", event.Details.Outcome),
			zap.String("quantity_filled", event.Details.QuantityFilled),
		)
	}
}

func streamWalletOrders(ctx context.Context, endpoint, apiKey, jwt string, onEvent func(walletOrderEvent)) error {
	header := http.Header{}
	header.Set(apiKeyHeader, apiKey)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, response, err := dialer.DialContext(ctx, endpoint, header)
	if err != nil {
		if response != nil {
			response.Body.Close()
			return fmt.Errorf("wallet websocket handshake HTTP %d", response.StatusCode)
		}
		return errors.New("wallet websocket handshake failed")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	topic := "predictWalletEvents/" + jwt
	conn.SetReadLimit(1 << 20)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := conn.WriteJSON(map[string]any{"method": "subscribe", "requestId": 1, "params": []string{topic}}); err != nil {
		return errors.New("wallet websocket subscribe write failed")
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		var message struct {
			Type    string          `json:"type"`
			Topic   string          `json:"topic"`
			Success *bool           `json:"success"`
			Data    json.RawMessage `json:"data"`
			Error   struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := conn.ReadJSON(&message); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("wallet websocket read failed")
		}
		switch {
		case message.Type == "R" && message.Success != nil:
			if !*message.Success {
				if message.Error.Code == errWalletInvalidJWT.Error() {
					return errWalletInvalidJWT
				}
				return errors.New("wallet websocket subscribe rejected")
			}
			if log := logger.GetLogger(); log != nil {
				log.Info("predict-wallet-ws-subscribed")
			}
		case message.Type == "M" && message.Topic == "heartbeat":
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteJSON(map[string]any{"method": "heartbeat", "data": message.Data}); err != nil {
				return errors.New("wallet websocket heartbeat write failed")
			}
		case message.Type == "M" && message.Topic == topic:
			var event walletOrderEvent
			if json.Unmarshal(message.Data, &event) == nil && event.Type != "" && event.OrderHash != "" {
				onEvent(event)
			}
		}
	}
}
