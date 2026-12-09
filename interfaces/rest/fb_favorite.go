package rest

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

func (r *Router) registerFBFavorite(engine *gin.Engine) {
	if r == nil || r.fbFavorite == nil {
		return
	}
	engine.GET("/v1/fb/upcoming-match-ids", r.handleFBUpcomingMatchIDs)
	engine.POST("/v1/fb/favorite-matches", r.handleFBFavoriteMatches)
}

func (r *Router) handleFBUpcomingMatchIDs(c *gin.Context) {
	hours, ok := parseUpcomingHours(c.Query("hours"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "query hours required, (0,168]"})
		return
	}
	ids, err := r.fbFavorite.FBMatchIDsInDB(c.Request.Context(), hours)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "hours": hours, "reason": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "hours": hours, "count": len(ids), "match_ids": ids})
}

func (r *Router) handleFBFavoriteMatches(c *gin.Context) {
	var body struct {
		Hours    float64 `json:"hours"`
		Verify   bool    `json:"verify"`
		MatchIDs []int64 `json:"match_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "invalid JSON body"})
		return
	}
	if len(body.MatchIDs) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "use match_ids on executor :18080; here only hours is supported"})
		return
	}
	hours, ok := parseUpcomingHoursFloat(body.Hours)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "reason": "hours required, (0,168]"})
		return
	}
	out, err := r.fbFavorite.FavoriteByHours(c.Request.Context(), hours, body.Verify)
	if err != nil && !out.OK && out.Reason == "" {
		out.Reason = err.Error()
	}
	code := http.StatusOK
	if err != nil {
		code = http.StatusBadGateway
	} else if !out.OK {
		code = http.StatusConflict
	}
	c.JSON(code, out)
}