package entity

import (
	"encoding/json"
	"strings"
)

// RunsOnNode run_platform JSON 是否包含当前 --node；空/NULL/[] 或未识别 JSON 视为全部节点。
func (c BotScheduleConfig) RunsOnNode(node string) bool {
	node = strings.ToUpper(strings.TrimSpace(node))
	if node == "" || node == "ALL" {
		return true
	}
	raw := strings.TrimSpace(c.RunPlatform)
	if raw == "" || raw == "null" || raw == "[]" {
		return true
	}
	var nodes []string
	if err := json.Unmarshal([]byte(raw), &nodes); err != nil {
		return true
	}
	if len(nodes) == 0 {
		return true
	}
	for _, n := range nodes {
		if strings.EqualFold(strings.TrimSpace(n), node) {
			return true
		}
	}
	return false
}