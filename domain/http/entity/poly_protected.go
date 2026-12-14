package entity

import (
	"errors"
	"math/big"

	"github.com/shopspring/decimal"
)

// ProtectedAmounts returns six-decimal shares and USDC. Round BUY spend up
// to cents so it reaches the marginal ask; SELL proceeds down to 4 decimals.
// The caller must bound the actual ratio, not the displayed book price.
func ProtectedAmounts(size, price string, buy bool) (*big.Int, *big.Int, error) {
	q, eq := decimal.NewFromString(size)
	p, ep := decimal.NewFromString(price)
	if eq != nil || ep != nil || !q.IsPositive() || !q.Equal(q.Truncate(2)) ||
		!p.IsPositive() || !p.LessThan(decimal.NewFromInt(1)) || !p.Equal(p.Truncate(4)) {
		return nil, nil, errors.New("invalid protected FAK size or price")
	}
	amount := p.Mul(q).Truncate(4)
	if buy {
		amount = p.Mul(q).RoundCeil(2)
	}
	if !amount.IsPositive() || !amount.LessThan(q) {
		return nil, nil, errors.New("invalid protected FAK notional")
	}
	return q.Shift(6).BigInt(), amount.Shift(6).BigInt(), nil
}
