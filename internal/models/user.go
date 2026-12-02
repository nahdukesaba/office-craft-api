package models

import "time"

// AppUser is the SILAPET-facing user representation.
//
// Identity comes from public.app_users; employee profile fields come from
// public.app_pegawai.
// Role and Status come from the user's SILAPET app_membership.
//
type AppUser struct {
	ID              string    `json:"id" db:"id"`
	Email           string    `json:"email" db:"email"`
	FullName        string    `json:"fullName" db:"full_name"`
	Phone           *string   `json:"phone" db:"phone"`
	ProfileComplete bool      `json:"profileComplete" db:"profile_complete"`
	Role            string    `json:"role" db:"role"`
	Status          string    `json:"status" db:"status"`
	CreatedAt       time.Time `json:"createdAt" db:"created_at"`
	UpdatedAt       time.Time `json:"updatedAt" db:"updated_at"`
}

const ApplicationCodeSilapet = "silapet"

const (
	RoleUser  = "user"
	RoleAdmin = "admin"
)

// These values now describe the SILAPET membership lifecycle rather than
// the legacy app_users.status column.
const (
	UserStatusPending  = "pending"
	UserStatusApproved = "approved"
	UserStatusRejected = "rejected"
	UserStatusDisabled = "disabled"
)

type ApprovedApplication struct {
	Code      string `json:"code"`
	Name      string `json:"name"`
	LaunchURL string `json:"launchUrl"`
	LogoURL   string `json:"logoUrl"`
}
