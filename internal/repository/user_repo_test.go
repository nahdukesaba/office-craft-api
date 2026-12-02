package repository

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSilapetUserProjectionUsesAppPegawai(t *testing.T) {
	for _, expected := range []string{
		"LEFT JOIN public.app_pegawai p",
		"p.app_user_id = u.id",
		"p.deleted_at IS NULL",
		"p.full_name",
		"p.phone",
		"p.golongan",
		"p.nip",
		"p.nik",
	} {
		if !strings.Contains(silapetUserColumns+silapetUserJoin, expected) {
			t.Fatalf("user projection missing %q", expected)
		}
	}
	if strings.Contains(silapetUserColumns, "u.full_name") || strings.Contains(silapetUserColumns, "u.phone") {
		t.Fatal("user projection still reads profile fields from app_users")
	}
}

func TestAppUserWritesDoNotMutateProfileFields(t *testing.T) {
	if strings.Contains(upsertAppUserSQL, "full_name") || strings.Contains(upsertAppUserSQL, "phone") {
		t.Fatal("app_users upsert still writes employee profile fields")
	}

	repo := &UserRepository{}
	if _, err := repo.UpdatePhone(context.Background(), "user-id", "628123"); !errors.Is(err, ErrProfileManagedBySSO) {
		t.Fatalf("UpdatePhone error = %v, want ErrProfileManagedBySSO", err)
	}
}
