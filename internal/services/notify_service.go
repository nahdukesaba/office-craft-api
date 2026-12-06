package services

import (
	"context"
	"fmt"
	"log"
	"office-craft-api/internal/apperror"
	"office-craft-api/internal/models"
	"office-craft-api/internal/repository"
	"office-craft-api/internal/utils"
	"strings"
	"sync/atomic"
	"time"
)

// overdueReminderGap spaces out bulk reminders so the WhatsApp gateway is not flooded.
const overdueReminderGap = 2 * time.Second

// notifiableStatuses gates the manual POST /bookings/:id/notify endpoint
// only - the internal NotifyForAction path (used for auto-notify on
// approve/reject/revoke) bypasses this, since "rejected" and "cancelled"
// (revoke's resulting status) aren't in this set but absolutely should
// still notify the owner.
var notifiableStatuses = map[string]bool{
	models.BookingStatusApproved:      true,
	models.BookingStatusInUse:         true,
	models.BookingStatusFinished:      true,
	models.BookingStatusNeedsRevision: true,
}

type NotifyService struct {
	bookings  *repository.BookingRepository
	users     *repository.UserRepository
	resources *repository.ResourceRepository
	email     *EmailService
	whatsapp  *WhatsAppService
	appURL    string
	reminding atomic.Bool
}

func NewNotifyService(bookings *repository.BookingRepository, users *repository.UserRepository, resources *repository.ResourceRepository, email *EmailService, whatsapp *WhatsAppService, appURL string) *NotifyService {
	return &NotifyService{bookings: bookings, users: users, resources: resources, email: email, whatsapp: whatsapp, appURL: appURL}
}

// bookingLink returns "" when PUBLIC_APP_URL is unset, so no message carries a broken link.
func bookingLink(appURL, path, bookingID string) string {
	if appURL == "" {
		return ""
	}
	return appURL + path + bookingID
}

// NotifyResult reports what actually got sent, so the caller (and
// ultimately an admin looking at the response) can see at a glance whether
// a channel was skipped (e.g. no phone on file) rather than assuming full
// delivery just because the HTTP call returned 200.
type NotifyResult struct {
	Booking       *models.Booking `json:"booking"`
	EmailSent     bool            `json:"emailSent"`
	EmailError    string          `json:"emailError,omitempty"`
	WhatsAppSent  bool            `json:"whatsAppSent"`
	WhatsAppError string          `json:"whatsAppError,omitempty"`
}

// Notify is the manual, admin/user-triggered endpoint's entry point: sends
// a notification for the booking's *current* status, but only when that
// status is approved/in_use/finished.
func (s *NotifyService) Notify(ctx context.Context, bookingID, note string) (*NotifyResult, error) {
	booking, err := s.bookings.GetByID(ctx, bookingID)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !notifiableStatuses[booking.Status] {
		return nil, apperror.BadRequest("NOTIFY_NOT_ALLOWED", "notifications are only allowed for approved, in_use, finished, or needs_revision bookings")
	}

	owner, err := s.users.GetByID(ctx, booking.UserID)
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return nil, apperror.NotFound("USER_NOT_FOUND", "booking owner not found")
	}

	return s.send(ctx, *booking, owner, s.resourceName(ctx, booking.ResourceID), booking.Status, note), nil
}

// NotifyForAction is the internal, best-effort entry point used by
// BookingService right after approve/reject/revoke succeed. Unlike Notify,
// it takes an explicit `kind` rather than deriving content from the
// booking's stored status - this matters because revoke's resulting status
// is "cancelled", identical to a plain self-cancel, so status alone can't
// distinguish "admin revoked this" from "user cancelled their own booking"
// (which intentionally does NOT notify). It never returns an error - the
// caller (an already-successful booking mutation) shouldn't fail or roll
// back because a notification couldn't be sent; problems are logged here
// and reflected in the returned result for anyone who wants to inspect it.
func (s *NotifyService) NotifyForAction(ctx context.Context, booking models.Booking, kind, note string) *NotifyResult {
	owner, err := s.users.GetByID(ctx, booking.UserID)
	if err != nil || owner == nil {
		log.Printf("notify: could not load owner for booking %s (kind=%s): %v", booking.ID, kind, err)
		return &NotifyResult{Booking: &booking}
	}
	return s.send(ctx, booking, owner, s.resourceName(ctx, booking.ResourceID), kind, note)
}

// NotifyAdminsForAction fans a notification out to every active admin -
// used for "new booking request" (on create), "started" (on start), and
// "finished" (on finish), so admins don't have to poll the dashboard to
// know a booking needs review or that an asset is now in use. Best-effort,
// like NotifyForAction: never returns an error, just logs problems.
func (s *NotifyService) NotifyAdminsForAction(ctx context.Context, booking models.Booking, kind, note string) {
	admins, err := s.users.ListAdmins(ctx)
	if err != nil {
		log.Printf("notify: could not list admins for booking %s (kind=%s): %v", booking.ID, kind, err)
		return
	}
	if len(admins) == 0 {
		return
	}

	ownerName := "A user"
	if owner, err := s.users.GetByID(ctx, booking.UserID); err == nil && owner != nil {
		ownerName = owner.FullName
	}
	resourceName := s.resourceName(ctx, booking.ResourceID)

	subject, htmlBody, textBody := buildAdminNotificationContent(kind, ownerName, resourceName, booking, note, s.appURL)

	for _, admin := range admins {
		if err := s.email.Send(admin.Email, admin.FullName, subject, htmlBody); err != nil {
			log.Printf("notify: admin email send failed (admin=%s, booking=%s, kind=%s): %v", admin.ID, booking.ID, kind, err)
		}
		phone := ""
		if admin.Phone != nil {
			phone = *admin.Phone
		}
		if err := s.whatsapp.Send(ctx, phone, textBody); err != nil {
			log.Printf("notify: admin whatsapp send failed (admin=%s, booking=%s, kind=%s): %v", admin.ID, booking.ID, kind, err)
		}
	}
}

func (s *NotifyService) resourceName(ctx context.Context, resourceID string) string {
	if res, err := s.resources.GetByID(ctx, resourceID); err == nil && res != nil {
		return res.Name
	}
	return "the resource"
}

func (s *NotifyService) send(ctx context.Context, booking models.Booking, owner *models.AppUser, resourceName, kind, note string) *NotifyResult {
	subject, htmlBody, textBody := buildNotificationContent(kind, owner.FullName, resourceName, booking, note, s.appURL)

	result := &NotifyResult{Booking: &booking}

	if err := s.email.Send(owner.Email, owner.FullName, subject, htmlBody); err != nil {
		log.Printf("notify: email send failed for booking %s (kind=%s): %v", booking.ID, kind, err)
		result.EmailError = err.Error()
	} else {
		result.EmailSent = true
	}

	phone := ""
	if owner.Phone != nil {
		phone = *owner.Phone
	}
	if err := s.whatsapp.Send(ctx, phone, textBody); err != nil {
		log.Printf("notify: whatsapp send failed for booking %s (kind=%s): %v", booking.ID, kind, err)
		result.WhatsAppError = err.Error()
	} else {
		result.WhatsAppSent = true
	}

	return result
}

// buildNotificationContent returns (subject, htmlBody, textBody) for the
// given notification kind ("approved", "rejected", "revoked", "in_use",
// "finished"). textBody doubles as the WhatsApp message (plain text);
// htmlBody is the email body. Both carry the same substance.
func buildNotificationContent(kind, ownerName, resourceName string, booking models.Booking, note, appURL string) (string, string, string) {
	timeRange := formatBookingRange(booking)

	var subject, mainText string
	switch kind {
	case "requested":
		subject = fmt.Sprintf("Booking Request Submitted: %s", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, your booking request for *%s* (%s) has been submitted successfully and is waiting for admin approval.",
			ownerName, resourceName, timeRange,
		)
	case models.BookingStatusApproved:
		subject = fmt.Sprintf("Booking Approved: %s", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, your booking for *%s* (%s) has been approved.\n\nPlease use the asset responsibly. Don't forget to upload the BEFORE photo when you start using it, and the AFTER photo once you're done.",
			ownerName, resourceName, timeRange,
		)
	case models.BookingStatusInUse:
		subject = fmt.Sprintf("Reminder: %s is currently in use", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, this is a reminder for your ongoing booking of *%s* (%s).\n\nPlease upload the AFTER proof photo once you're done, and be mindful of the time - another booking may be waiting for this asset right after yours.",
			ownerName, resourceName, timeRange,
		)
	case models.BookingStatusFinished:
		subject = fmt.Sprintf("Thank you for using %s", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, thank you for using *%s* (%s) responsibly! Your booking has been marked as finished.",
			ownerName, resourceName, timeRange,
		)
	case models.BookingStatusRejected:
		subject = fmt.Sprintf("Booking Rejected: %s", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, unfortunately your booking request for *%s* (%s) has been rejected.",
			ownerName, resourceName, timeRange,
		)
	case "revoked":
		subject = fmt.Sprintf("Booking Cancelled by Admin: %s", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, your approved booking for *%s* (%s) has been cancelled by an admin.",
			ownerName, resourceName, timeRange,
		)
	case models.EventRevisionRequested:
		subject = fmt.Sprintf("Reminder: Your Booking for %s needs attention!", resourceName)
		mainText = fmt.Sprintf(
			"Hi %s, your booking for *%s* (%s) needs more attention! Please read the admin notes for further information.",
			ownerName, resourceName, timeRange,
		)
	default:
		subject = fmt.Sprintf("Update on your booking of %s", resourceName)
		mainText = fmt.Sprintf("Hi %s, your booking of *%s* (%s) status is now: %s.", ownerName, resourceName, timeRange, kind)
	}

	if note != "" {
		mainText += fmt.Sprintf("\n\nNote from admin: %s", note)
	}
	if link := bookingLink(appURL, "/my-bookings/", booking.ID); link != "" {
		switch kind {
		case models.BookingStatusApproved:
			mainText += "\n\nUpload the BEFORE photo here: " + link
		case models.BookingStatusRejected:
			mainText += "\n\nView your booking: " + link
		}
	}

	textBody := mainText // WhatsApp: plain text, *asterisks* render as bold in the WhatsApp client itself.
	htmlBody := "<p>" + htmlEscapeNewlines(mainText) + "</p>"

	return subject, htmlBody, textBody
}

// buildAdminNotificationContent is the admin-facing counterpart to
// buildNotificationContent - same signature shape, different audience and
// copy. kind is one of "requested" (new pending booking), "started", or
// "finished".
func buildAdminNotificationContent(kind, ownerName, resourceName string, booking models.Booking, note, appURL string) (string, string, string) {
	timeRange := formatBookingRange(booking)

	var subject, mainText string
	switch kind {
	case "requested":
		subject = fmt.Sprintf("New Booking Request: %s", resourceName)
		mainText = fmt.Sprintf(
			"%s requested *%s* (%s). Please review and approve or reject it.",
			ownerName, resourceName, timeRange,
		)
	case "started":
		subject = fmt.Sprintf("Booking Started: %s", resourceName)
		mainText = fmt.Sprintf(
			"%s has started using *%s* (%s).",
			ownerName, resourceName, timeRange,
		)
	case "finished":
		subject = fmt.Sprintf("Booking Finished: %s", resourceName)
		mainText = fmt.Sprintf(
			"%s has finished using *%s* (%s). Please review the after-photo proof for any missing or damaged items.",
			ownerName, resourceName, timeRange,
		)
	case "registered":
		subject = fmt.Sprintf("New User Registered: %s", ownerName)
		mainText = fmt.Sprintf("%s registered using *%s*. Please review the registered user.", ownerName, resourceName)
	default:
		subject = fmt.Sprintf("Booking Update: %s", resourceName)
		mainText = fmt.Sprintf("%s's booking of *%s* (%s) status is now: %s.", ownerName, resourceName, timeRange, kind)
	}

	if note != "" {
		mainText += fmt.Sprintf("\n\nNote: %s", note)
	}
	if link := bookingLink(appURL, "/admin/bookings/", booking.ID); link != "" && kind == "requested" {
		mainText += "\n\nApprove or reject here: " + link
	}

	textBody := mainText
	htmlBody := "<p>" + htmlEscapeNewlines(mainText) + "</p>"

	return subject, htmlBody, textBody
}

type overdueItem struct {
	booking      models.Booking
	resourceName string
}

type overdueRecipient struct {
	user  models.AppUser
	items []overdueItem
}

// groupOverdue builds one recipient per approved user, so each gets a single message.
func groupOverdue(bookings []models.Booking, users map[string]*models.AppUser, resources map[string]*models.Resource) ([]overdueRecipient, models.OverdueSummary) {
	var out []overdueRecipient
	var summary models.OverdueSummary
	index := map[string]int{}
	for _, b := range bookings {
		u := users[b.UserID]
		if u == nil || u.Status != models.UserStatusApproved {
			continue
		}
		i, seen := index[u.ID]
		if !seen {
			i = len(out)
			index[u.ID] = i
			out = append(out, overdueRecipient{user: *u})
			if u.Phone == nil || strings.TrimSpace(*u.Phone) == "" {
				summary.WithoutPhone++
			}
		}
		name := "aset"
		if r := resources[b.ResourceID]; r != nil {
			name = r.Name
		}
		out[i].items = append(out[i].items, overdueItem{booking: b, resourceName: name})
		summary.Bookings++
	}
	summary.Users = len(out)
	return out, summary
}

func (s *NotifyService) overdueRecipients(ctx context.Context) ([]overdueRecipient, models.OverdueSummary, error) {
	overdue, err := s.bookings.ListOverdue(ctx)
	if err != nil || len(overdue) == 0 {
		return nil, models.OverdueSummary{}, err
	}
	userIDs := make([]string, 0, len(overdue))
	resourceIDs := make([]string, 0, len(overdue))
	for _, b := range overdue {
		userIDs = append(userIDs, b.UserID)
		resourceIDs = append(resourceIDs, b.ResourceID)
	}
	users, err := s.users.GetByIDs(ctx, userIDs)
	if err != nil {
		return nil, models.OverdueSummary{}, err
	}
	resources, err := s.resources.GetByIDs(ctx, resourceIDs)
	if err != nil {
		return nil, models.OverdueSummary{}, err
	}
	recipients, summary := groupOverdue(overdue, users, resources)
	return recipients, summary, nil
}

// OverdueSummary reports who a reminder would reach, for the admin's confirmation.
func (s *NotifyService) OverdueSummary(ctx context.Context) (*models.OverdueSummary, error) {
	_, summary, err := s.overdueRecipients(ctx)
	if err != nil {
		return nil, err
	}
	return &summary, nil
}

// RemindOverdue queues one reminder per user and returns immediately: a full
// run can outlast the proxy timeout when the WhatsApp gateway is slow.
func (s *NotifyService) RemindOverdue(ctx context.Context) (*models.OverdueSummary, error) {
	if s.appURL == "" {
		return nil, apperror.New(503, "APP_URL_NOT_CONFIGURED", "PUBLIC_APP_URL is required to send booking links")
	}
	if !s.reminding.CompareAndSwap(false, true) {
		return nil, apperror.Conflict("REMINDER_RUNNING", "overdue reminders are already being sent")
	}
	recipients, summary, err := s.overdueRecipients(ctx)
	if err != nil || len(recipients) == 0 {
		s.reminding.Store(false)
		if err != nil {
			return nil, err
		}
		return &summary, nil
	}

	go func() {
		defer s.reminding.Store(false)
		for i, r := range recipients {
			if i > 0 {
				time.Sleep(overdueReminderGap)
			}
			s.sendOverdueReminder(context.Background(), r)
		}
		log.Printf("notify: overdue reminders finished (users=%d, bookings=%d)", summary.Users, summary.Bookings)
	}()
	return &summary, nil
}

func (s *NotifyService) sendOverdueReminder(ctx context.Context, r overdueRecipient) {
	subject, htmlBody, textBody := buildOverdueReminder(r.user.FullName, r.items, s.appURL)
	if err := s.email.Send(r.user.Email, r.user.FullName, subject, htmlBody); err != nil {
		log.Printf("notify: overdue email failed (user=%s): %v", r.user.ID, err)
	}
	phone := ""
	if r.user.Phone != nil {
		phone = *r.user.Phone
	}
	if err := s.whatsapp.Send(ctx, phone, textBody); err != nil {
		log.Printf("notify: overdue whatsapp failed (user=%s): %v", r.user.ID, err)
	}
}

// buildOverdueReminder numbers the bookings only when a user has more than one.
func buildOverdueReminder(fullName string, items []overdueItem, appURL string) (string, string, string) {
	var body strings.Builder
	hasUnstarted := false
	if len(items) == 1 {
		item := items[0]
		fmt.Fprintf(&body, "Halo %s, peminjaman *%s* (%s) sudah melewati batas pemakaian dan belum diselesaikan.\n\nSelesaikan di sini: %s",
			fullName, item.resourceName, formatBookingRange(item.booking), bookingLink(appURL, "/my-bookings/", item.booking.ID))
		hasUnstarted = item.booking.Status == models.BookingStatusApproved
	} else {
		fmt.Fprintf(&body, "Halo %s, Anda memiliki %d peminjaman yang sudah melewati batas pemakaian dan belum diselesaikan:\n", fullName, len(items))
		for i, item := range items {
			fmt.Fprintf(&body, "\n%d. *%s*\n   %s\n   %s\n", i+1, item.resourceName, formatBookingRange(item.booking), bookingLink(appURL, "/my-bookings/", item.booking.ID))
			hasUnstarted = hasUnstarted || item.booking.Status == models.BookingStatusApproved
		}
		body.WriteString("\nMohon segera selesaikan di sistem.")
	}
	if hasUnstarted {
		body.WriteString("\n\nJika booking belum dimulai dan aset tidak jadi dipakai, mohon batalkan booking tersebut.")
	}

	text := body.String()
	return "Pengingat: selesaikan peminjaman aset SILAPET", "<p>" + htmlEscapeNewlines(text) + "</p>", text
}

func formatBookingRange(b models.Booking) string {
	loc := utils.JakartaLocation()
	start := b.StartTime.In(loc)
	end := b.EndTime.In(loc)
	if b.NoReturn {
		return fmt.Sprintf("%s, %s WIB, tanpa pengembalian", start.Format("Jan 2, 2006"), start.Format("15:04"))
	}
	if start.Format("2006-01-02") == end.Format("2006-01-02") {
		return fmt.Sprintf("%s, %s - %s WIB", start.Format("Jan 2, 2006"), start.Format("15:04"), end.Format("15:04"))
	}
	return fmt.Sprintf("%s - %s WIB", start.Format("Jan 2, 2006 15:04"), end.Format("Jan 2, 2006 15:04"))
}

// htmlEscapeNewlines is a tiny helper - real HTML escaping of user-supplied
// text (the admin note) plus turning \n into <br> for email rendering.
// Kept deliberately minimal since this is internal notification copy, not
// arbitrary untrusted HTML rendering.
func htmlEscapeNewlines(s string) string {
	escaped := ""
	for _, r := range s {
		switch r {
		case '<':
			escaped += "&lt;"
		case '>':
			escaped += "&gt;"
		case '&':
			escaped += "&amp;"
		case '\n':
			escaped += "<br>"
		default:
			escaped += string(r)
		}
	}
	return escaped
}

// NotifyAdminsForUserEvent fans a notification out to every active admin
// for a user-account event ("registered", "approved", "rejected") - lets
// the admin team see new signups needing review, and each other's
// approve/reject decisions, without polling the Manage Users screen.
// Best-effort, like NotifyForAction: never returns an error, just logs
// problems.
func (s *NotifyService) NotifyAdminsForUserEvent(ctx context.Context, user models.AppUser, kind, note string) {
	admins, err := s.users.ListAdmins(ctx)
	if err != nil {
		log.Printf("notify: could not list admins for user event (user=%s, kind=%s): %v", user.ID, kind, err)
		return
	}
	if len(admins) == 0 {
		return
	}

	subject, htmlBody, textBody := buildAdminUserNotificationContent(kind, user.FullName, user.Email, note)

	for _, admin := range admins {
		if err := s.email.Send(admin.Email, admin.FullName, subject, htmlBody); err != nil {
			log.Printf("notify: admin email send failed (admin=%s, user=%s, kind=%s): %v", admin.ID, user.ID, kind, err)
		}
		phone := ""
		if admin.Phone != nil {
			phone = *admin.Phone
		}
		if err := s.whatsapp.Send(ctx, phone, textBody); err != nil {
			log.Printf("notify: admin whatsapp send failed (admin=%s, user=%s, kind=%s): %v", admin.ID, user.ID, kind, err)
		}
	}
}

// buildAdminUserNotificationContent is the user-account-event counterpart
// to buildAdminNotificationContent (which is for booking events) - kept
// separate rather than shared, since forcing a user event through the
// booking-shaped builder is exactly the bug this replaces: it required a
// fake zero-duration "booking" just to satisfy the signature, producing
// garbled message text like "...'s booking of *email@x.com* (Jul 6, 2026,
// 14:32 - 14:32 WIB) status is now: registered."
func buildAdminUserNotificationContent(kind, userFullName, userEmail, note string) (string, string, string) {
	var subject, mainText string
	switch kind {
	case "registered":
		subject = fmt.Sprintf("New User Registration: %s", userFullName)
		mainText = fmt.Sprintf(
			"%s (%s) just registered and is awaiting approval. Please review and approve or reject the account.",
			userFullName, userEmail,
		)
	case models.UserStatusApproved:
		subject = fmt.Sprintf("User Approved: %s", userFullName)
		mainText = fmt.Sprintf("%s (%s) has been approved and can now log in.", userFullName, userEmail)
	case models.UserStatusRejected:
		subject = fmt.Sprintf("User Rejected: %s", userFullName)
		mainText = fmt.Sprintf("%s (%s) has been rejected and cannot log in.", userFullName, userEmail)
	default:
		subject = fmt.Sprintf("User Account Update: %s", userFullName)
		mainText = fmt.Sprintf("%s's (%s) account status is now: %s.", userFullName, userEmail, kind)
	}

	if note != "" {
		mainText += fmt.Sprintf("\n\nNote: %s", note)
	}

	textBody := mainText
	htmlBody := "<p>" + htmlEscapeNewlines(mainText) + "</p>"

	return subject, htmlBody, textBody
}

// buildUserRegistrationNotificationContent creates the email content
// sent to users after successful registration.
// The user should only be informed that registration is received
// and waiting for admin approval.
func buildUserRegistrationNotificationContent(userFullName, userEmail string) (string, string, string) {
	subject := "SILAPET Registration Received"

	mainText := fmt.Sprintf(
		"Hello %s,\n\nYour SILAPET account registration has been received successfully.\n\nYour account is currently waiting for admin approval. You will receive another notification once your account has been reviewed.\n\nThank you.",
		userFullName,
	)

	textBody := mainText
	htmlBody := "<p>" + htmlEscapeNewlines(mainText) + "</p>"

	return subject, htmlBody, textBody
}

// NotifyRegistrationReceived sends confirmation email
// when a new user completes registration.
func (s *NotifyService) NotifyRegistrationReceived(user models.AppUser) {

	subject, htmlBody, _ := buildUserRegistrationNotificationContent(
		user.FullName,
		user.Email,
	)

	if err := s.email.Send(
		user.Email,
		user.FullName,
		subject,
		htmlBody,
	); err != nil {
		log.Printf(
			"notify: registration email send failed (user=%s): %v",
			user.FullName,
			err,
		)
	}
}

// NotifyUser notify user about the decision admin takes regarding the
// user registration. Called when admin accept / reject registration
func (s *NotifyService) NotifyUser(ctx context.Context, user models.AppUser, status string) {
	subject, htmlBody, textBody := buildAdminUserNotificationContent(status, user.FullName, user.Email, "")

	if err := s.email.Send(user.Email, user.FullName, subject, htmlBody); err != nil {
		log.Printf("notify: user email send failed (user=%s, kind=%s): %v", user.FullName, status, err)
	}
	phone := ""
	if user.Phone != nil {
		phone = *user.Phone
	}
	if err := s.whatsapp.Send(ctx, phone, textBody); err != nil {
		log.Printf("notify: user whatsapp send failed (user=%s, kind=%s): %v", user.FullName, status, err)
	}
}
