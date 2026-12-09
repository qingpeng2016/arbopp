package fb

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCalibrateFavoritesSendsRunningMatchIDs(t *testing.T) {
	var got []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/fb/calibrate-favorites" || r.Method != http.MethodPost {
			t.Errorf("path=%s method=%s", r.URL.Path, r.Method)
		}
		var body struct {
			MatchIDs []int64 `json:"match_ids"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		got = body.MatchIDs
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"cached_count":1,"matches":[]}`))
	}))
	defer srv.Close()

	c, err := NewExecutorClient(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.CalibrateFavorites(context.Background(), []int64{11, 22})
	if err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.CachedCount != 1 {
		t.Fatalf("out=%+v", out)
	}
	if len(got) != 2 || got[0] != 11 || got[1] != 22 {
		t.Fatalf("match_ids=%v", got)
	}
}
