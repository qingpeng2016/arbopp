package entity

import "testing"

func TestBotScheduleConfig_RunsOnNode(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		node    string
		wantRun bool
	}{
		{"empty all", "", "PRED", true},
		{"null all", "null", "POLY", true},
		{"match", `["POLY","PRED"]`, "poly", true},
		{"no match", `["POLY"]`, "PRED", false},
		{"ALL", `["POLY"]`, "ALL", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := BotScheduleConfig{RunPlatform: tt.json}
			if got := c.RunsOnNode(tt.node); got != tt.wantRun {
				t.Fatalf("RunsOnNode(%q) = %v, want %v", tt.node, got, tt.wantRun)
			}
		})
	}
}