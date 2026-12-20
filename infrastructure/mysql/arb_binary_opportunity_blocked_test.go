package mysql

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestBlockedOpportunityScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		ext  string
		want bool
	}{
		{"legacy FB closed", `{"ordered":false,"skip_order_reason":"fb_sale_closed"}`, true},
		{"legacy FB check failed", `{"ordered":false,"skip_order_reason":"fb_sale_check_failed"}`, true},
		{"FB failed before Poly", `{"ordered":false,"selected_for_order":true,"skip_order_reason":"fb_order_failed_poly_not_sent"}`, true},
		{"legacy jump", `{"ordered":false,"selected_for_order":true,"skip_order_reason":"fb_poly_jump_short_window"}`, false},
		{"legacy REST", `{"ordered":false,"selected_for_order":true,"skip_order_reason":"fb_poly_rest_cost_limit"}`, false},
		{"size check", `{"ordered":false,"skip_order_reason":"size_check_failed"}`, false},
		{"open orders", `{"ordered":false,"skip_order_reason":"non_terminal_orders"}`, false},
		{"order count", `{"ordered":false,"selected_for_order":true,"skip_order_reason":"max_order_count_reached"}`, false},
		{"unknown FB reason", `{"ordered":false,"skip_order_reason":"fb_account_unavailable"}`, false},
		{"unselected", `{"ordered":false,"skip_order_reason":"not_selected_for_order"}`, false},
		{"ordered", `{"ordered":true,"skip_order_reason":"fb_sale_closed"}`, false},
		{"missing ordered", `{"skip_order_reason":"fb_sale_closed"}`, false},
		{"invalid", `not-json`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := blockedOpportunity(&entity.ArbBinaryOpportunity{ExtData: &tc.ext}); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}
