package services

import (
	"encoding/json"
	"testing"
	"time"

	"office-craft-api/internal/models"
	"office-craft-api/internal/utils"
)

func TestBookingInsightsEmptyCollections(t *testing.T) {
	from := time.Date(2026, 11, 11, 0, 0, 0, 0, utils.JakartaLocation())
	to := from.AddDate(0, 1, 1)
	insights := buildBookingInsights(nil, from, to)
	payload, err := json.Marshal(insights)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"byResource", "topUsers"} {
		if string(fields[key]) != "[]" {
			t.Errorf("%s must serialize as [], got %s", key, fields[key])
		}
	}
	if insights.TotalBookings != 0 || insights.AverageDurationMinutes != 0 || len(insights.ByDay) != 31 {
		t.Fatalf("unexpected empty report: %+v", insights)
	}
	for _, day := range insights.ByDay {
		if day.Count != 0 {
			t.Fatalf("unexpected nonzero day: %+v", day)
		}
	}
}

func TestBookingInsightsPopulatedCollections(t *testing.T) {
	from := time.Date(2026, 12, 11, 0, 0, 0, 0, utils.JakartaLocation())
	rows := []enrichedRow{{
		booking: models.Booking{
			ResourceID: "resource", UserID: "user", Status: models.BookingStatusApproved,
			StartTime: from.Add(8 * time.Hour), EndTime: from.Add(10 * time.Hour),
		},
		resourceName: "Room", resourceType: "room", userFullName: "Test User",
	}}
	insights := buildBookingInsights(rows, from, from.AddDate(0, 0, 1))
	if insights.TotalBookings != 1 || insights.AverageDurationMinutes != 120 ||
		insights.ByStatus[models.BookingStatusApproved] != 1 || insights.ByResourceType["room"] != 1 {
		t.Fatalf("unexpected aggregates: %+v", insights)
	}
	if len(insights.ByResource) != 1 || insights.ByResource[0].ResourceID != "resource" ||
		len(insights.TopUsers) != 1 || insights.TopUsers[0].UserID != "user" ||
		len(insights.ByDay) != 1 || insights.ByDay[0].Count != 1 {
		t.Fatalf("unexpected collections: %+v", insights)
	}
}
