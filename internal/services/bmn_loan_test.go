package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"office-craft-api/internal/models"
)

func TestLoanSettingsApplyOnlyToEquipment(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name               string
		in                 models.ResourceInput
		wantDoc, wantRetur bool
	}{
		{"equipment without return", models.ResourceInput{Type: "equipment", RequiresLoanDocument: &yes, LoanReturnRequired: &no}, true, false},
		{"equipment with return", models.ResourceInput{Type: "equipment", RequiresLoanDocument: &yes, LoanReturnRequired: &yes}, true, true},
		{"equipment, return flag omitted", models.ResourceInput{Type: "equipment", RequiresLoanDocument: &yes}, true, true},
		{"room cannot need a loan document", models.ResourceInput{Type: "room", RequiresLoanDocument: &yes, LoanReturnRequired: &no}, false, true},
		{"no document means return required", models.ResourceInput{Type: "equipment", LoanReturnRequired: &no}, false, true},
	}
	for _, c := range cases {
		doc, ret := c.in.LoanSettings()
		if doc != c.wantDoc || ret != c.wantRetur {
			t.Errorf("%s: got doc=%v return=%v", c.name, doc, ret)
		}
	}
	if !(models.Resource{RequiresLoanDocument: true}).NoReturnLoan() {
		t.Error("document without return must be an open-ended loan")
	}
}

func TestSignedLoanDocumentUploadRules(t *testing.T) {
	past := time.Now().AddDate(0, 0, -30)
	for status, ok := range map[string]bool{
		models.BookingStatusPending:   true,
		models.BookingStatusApproved:  true,
		models.BookingStatusClosed:    true,
		models.BookingStatusRejected:  false,
		models.BookingStatusCancelled: false,
	} {
		b := models.Booking{ID: "b1", Status: status, StartTime: past, EndTime: past}
		_, err := NewProofService(stubProofBooking{b}).ValidateUpload(context.Background(), "b1", models.ProofKindLoanDocument)
		if (err == nil) != ok {
			t.Errorf("status %s: ok=%v, err=%v", status, ok, err)
		}
	}
}

func TestNoReturnLoanMessageHasNoEndTime(t *testing.T) {
	start := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	got := formatBookingRange(models.Booking{StartTime: start, EndTime: start, NoReturn: true})
	if !strings.Contains(got, "tanpa pengembalian") || strings.Count(got, "09:00") != 1 {
		t.Fatalf("unexpected range: %q", got)
	}
}
