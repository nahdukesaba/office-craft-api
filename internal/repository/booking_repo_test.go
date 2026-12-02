package repository

import (
	"strings"
	"testing"
)

func TestLikeContainsEscapesWildcards(t *testing.T) {
	cases := map[string]string{
		"budi":       "%budi%",
		"100%":       `%100\%%`,
		"a_b":        `%a\_b%`,
		`back\slash`: `%back\\slash%`,
	}
	for input, want := range cases {
		if got := likeContains(input); got != want {
			t.Errorf("likeContains(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBookingUserSearchReadsNameFromAppPegawai(t *testing.T) {
	for _, expected := range []string{
		"LEFT JOIN public.app_pegawai p",
		"p.app_user_id = u.id",
		"p.deleted_at IS NULL",
		"p.full_name ILIKE",
	} {
		if !strings.Contains(bookingUserSearchFilter, expected) {
			t.Fatalf("booking user search missing %q", expected)
		}
	}
	if strings.Contains(bookingUserSearchFilter, "u.full_name") {
		t.Fatal("booking user search still reads name from app_users")
	}
}
