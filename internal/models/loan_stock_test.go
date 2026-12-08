package models

import "testing"

func TestAllocateLoanUnitsTakesGoodFirst(t *testing.T) {
	cases := []struct {
		qty, good, damaged, wantGood, wantDamaged int
		ok                                        bool
	}{
		{2, 5, 1, 2, 0, true},
		{3, 2, 4, 2, 1, true},
		{4, 0, 4, 0, 4, true},
		{6, 2, 3, 0, 0, false},
		{0, 2, 3, 0, 0, false},
	}
	for _, c := range cases {
		g, d, ok := AllocateLoanUnits(c.qty, c.good, c.damaged)
		if g != c.wantGood || d != c.wantDamaged || ok != c.ok {
			t.Errorf("AllocateLoanUnits(%d, %d, %d) = %d, %d, %v", c.qty, c.good, c.damaged, g, d, ok)
		}
	}
}

func TestReleaseLoanUnitsReturnsOutstandingUnits(t *testing.T) {
	b := Booking{Quantity: 5, QtyDamagedLent: 2, ReturnedGood: 1, ReturnedDamaged: 1}
	if out := b.OutstandingUnits(); out != 3 {
		t.Fatalf("outstanding = %d, want 3", out)
	}
	if g, d := b.ReleaseLoanUnits(); g != 1 || d != 2 {
		t.Fatalf("release = %d good, %d damaged; want 1, 2", g, d)
	}
	if g, d := (Booking{Quantity: 1}).ReleaseLoanUnits(); g != 1 || d != 0 {
		t.Fatalf("single unit release = %d, %d", g, d)
	}
}
