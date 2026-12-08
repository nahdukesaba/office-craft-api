package models

// StockDetail is the error payload when a loan asks for more units than are in stock.
type StockDetail struct {
	Available int `json:"available"`
	Good      int `json:"good"`
}

// ReturnInput is the shape accepted on PUT /bookings/:id/return.
type ReturnInput struct {
	Good    int `json:"good"`
	Damaged int `json:"damaged"`
}

// AllocateLoanUnits hands out good units first and damaged ones only when
// good ones run out. ok is false when the stock cannot cover quantity.
func AllocateLoanUnits(quantity, good, damaged int) (takeGood, takeDamaged int, ok bool) {
	if quantity < 1 || quantity > good+damaged {
		return 0, 0, false
	}
	takeGood = min(quantity, good)
	return takeGood, quantity - takeGood, true
}

// OutstandingUnits is how many units of a loan are still with the borrower.
func (b Booking) OutstandingUnits() int {
	return b.Quantity - b.ReturnedGood - b.ReturnedDamaged
}

// ReleaseLoanUnits splits the units still out when a loan is cancelled.
// shortcut: assumes the damaged units lent are still out; track per-unit condition if that ever matters.
func (b Booking) ReleaseLoanUnits() (good, damaged int) {
	out := b.OutstandingUnits()
	damaged = min(out, b.QtyDamagedLent)
	return out - damaged, damaged
}
