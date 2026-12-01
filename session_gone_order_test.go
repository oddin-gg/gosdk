package gosdk

import "testing"

// Either order of the two exits tells the end once, after both.
func TestSessionGone_TellsOnceAfterBothExits(t *testing.T) {
	for _, consumerFirst := range []bool{true, false} {
		n := 0
		g := &sessionGone{post: func() { n++ }}
		first, second := g.loopExited, g.consumerExited
		if consumerFirst {
			first, second = g.consumerExited, g.loopExited
		}
		first()
		if n != 0 {
			t.Fatalf("consumer first %v: told after one exit", consumerFirst)
		}
		second()
		if n != 1 {
			t.Fatalf("consumer first %v: told %d times after both, want once", consumerFirst, n)
		}
	}
	var none *sessionGone
	none.consumerExited()
	none.loopExited()
}
