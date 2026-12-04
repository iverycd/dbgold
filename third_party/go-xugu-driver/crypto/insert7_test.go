package crypto

import "testing"

func TestInsert7Boundaries(t *testing.T) {
	cases := []struct {
		n, extra int
	}{
		{29, 0}, {30, 2}, {31, 2}, {59, 2}, {60, 4}, {61, 4},
	}
	for _, c := range cases {
		in := make([]byte, c.n)
		for i := range in {
			in[i] = byte(i)
		}
		out := Insert7(in)
		if len(out) != c.n+c.extra {
			t.Fatalf("len=%d: got %d want %d", c.n, len(out), c.n+c.extra)
		}
		if c.n >= 30 && (out[30] != 0x07 || out[31] != 0x07) {
			t.Fatalf("len=%d: missing first marker pair", c.n)
		}
	}
}
