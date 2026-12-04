package session

import (
	"testing"
	"time"
)

func TestHostPoolRRAndCooldown(t *testing.T) {
	p := NewHostPool(30 * time.Second)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return base }

	hosts := []string{"a", "b", "c"}
	o1, _, f1 := p.PickOrder(hosts, 5138)
	if f1 || len(o1) != 3 || o1[0] != "a" {
		t.Fatalf("first pick %#v forced=%v", o1, f1)
	}
	o2, _, _ := p.PickOrder(hosts, 5138)
	if o2[0] != "b" {
		t.Fatalf("rr start want b got %#v", o2)
	}

	p.MarkFail("a", 5138)
	o3, _, f3 := p.PickOrder(hosts, 5138)
	if f3 {
		t.Fatal("should not force while b,c available")
	}
	for _, h := range o3 {
		if h == "a" {
			t.Fatalf("cooled a still in %#v", o3)
		}
	}
	if !p.Cooling("a", 5138) {
		t.Fatal("a should cool")
	}

	p.MarkFail("b", 5138)
	p.MarkFail("c", 5138)
	o4, _, f4 := p.PickOrder(hosts, 5138)
	if !f4 || len(o4) != 3 {
		t.Fatalf("forced %#v f=%v", o4, f4)
	}

	p.MarkOK("b", 5138)
	if p.Cooling("b", 5138) {
		t.Fatal("b cleared")
	}
}

func TestHostPoolCooldownExpiry(t *testing.T) {
	p := NewHostPool(30 * time.Second)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := base
	p.now = func() time.Time { return now }
	p.MarkFail("a", 1)
	now = base.Add(31 * time.Second)
	if p.Cooling("a", 1) {
		t.Fatal("cooldown should expire")
	}
}
