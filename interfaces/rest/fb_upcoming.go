package rest

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

func (r *Router) registerFBUpcoming(engine *gin.Engine) {
	if r == nil || r.fbUpcoming == nil {
		return
	}
	engine.GET("/v1/fb/upcoming-matches", r.handleFBUpcoming)
	engine.POST("/v1/fb/upcoming-matches", r.handleFBUpcomingPOST)
}

func (r *Router) handleFBUpcoming(c *gin.Context) {
	hours, ok := parseUpcomingHours(c.Query("hours"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "query hours required, (0,168]"})
		return
	}
	r.serveFBUpcoming(c, hours)
}

func (r *Router) handleFBUpcomingPOST(c *gin.Context) {
	var body struct {
		Hours float64 `json:"hours"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "invalid JSON body"})
		return
	}
	hours, ok := parseUpcomingHoursFloat(body.Hours)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "hours required, (0,168]"})
		return
	}
	r.serveFBUpcoming(c, hours)
}

func (r *Router) serveFBUpcoming(c *gin.Context, hours float64) {
	out, err := r.fbUpcoming.List(c.Request.Context(), hours)
	if err != nil && !out.OK {
		c.JSON(http.StatusBadGateway, out)
		return
	}
	if !out.OK {
		code := http.StatusServiceUnavailable
		if out.Reason == "hours must be in (0, 168]" {
			code = http.StatusBadRequest
		}
		c.JSON(code, out)
		return
	}
	c.JSON(http.StatusOK, out)
}

func parseUpcomingHours(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return parseUpcomingHoursFloat(f)
}

func parseUpcomingHoursFloat(h float64) (float64, bool) {
	if h <= 0 || h > 168 {
		return 0, false
	}
	return h, true
}
