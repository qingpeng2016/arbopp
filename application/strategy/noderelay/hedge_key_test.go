package noderelay

import "testing"

func TestHedgeLegDedupeKeyDistinctBooks(t *testing.T) {
	arb := "arb-1"
	a := HedgeCmd{ArbID: arb, BookID: "book-a"}
	b := HedgeCmd{ArbID: arb, BookID: "book-b"}
	if HedgeLegDedupeKey(a) == HedgeLegDedupeKey(b) {
		t.Fatalf("expected different dedupe keys for two books")
	}
}

func TestLegClientOrderID(t *testing.T) {
	cmd := HedgeCmd{ArbID: "arb-1", BookID: "tok-yes"}
	want := "arb-1|tok-yes"
	if got := LegClientOrderID(cmd.ArbID, cmd); got != want {
		t.Fatalf("LegClientOrderID=%q want %q", got, want)
	}
}