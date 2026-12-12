package strategyentry

import "testing"

func TestParseFBUserToken(t *testing.T) {
	sess := parseFBUserToken(`{"token":"abc","api_base":"https://a.example.com/"}`)
	if !sess.Ready() || sess.Token != "abc" || sess.APIBase != "https://a.example.com" {
		t.Fatalf("session=%+v", sess)
	}
	if parseFBUserToken("").Ready() || parseFBUserToken("not-json").Ready() {
		t.Fatal("empty or raw text must not become a session")
	}
}
