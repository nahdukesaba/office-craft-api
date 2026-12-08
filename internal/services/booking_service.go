package services

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"office-craft-api/internal/apperror"
	"office-craft-api/internal/models"
	"office-craft-api/internal/repository"
	"office-craft-api/internal/utils"
)

const (
	maxBookingDuration = 4 * time.Hour
	intervalStep       = 30 * time.Minute
)

type BookingService struct {
	bookings  *repository.BookingRepository
	resources *repository.ResourceRepository
	users     *repository.UserRepository
	proofs    *repository.ProofRepository
	events    *repository.BookingEventRepository
	rules     *repository.BookingRulesRepository
	notify    *NotifyService
}

func NewBookingService(bookings *repository.BookingRepository, resources *repository.ResourceRepository, users *repository.UserRepository, proofs *repository.ProofRepository, events *repository.BookingEventRepository, rules *repository.BookingRulesRepository, notify *NotifyService) *BookingService {
	return &BookingService{bookings: bookings, resources: resources, users: users, proofs: proofs, events: events, rules: rules, notify: notify}
}

func isOnInterval(t time.Time) bool {
	return t.Minute()%30 == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

// recordEvent writes to the audit trail and logs (but does not fail the
// request on) any write error - losing an audit-log write is not a reason
// to roll back or fail a booking action that already succeeded.
func (s *BookingService) recordEvent(ctx context.Context, bookingID, eventType string, fromStatus *string, toStatus, actorID, notes string) {
	_ = s.events.Create(ctx, bookingID, eventType, fromStatus, toStatus, actorID, notes)
}

// fireNotify sends an email/WhatsApp notification in the background so
// approve/reject/revoke responses aren't held up waiting on an SMTP dial or
// an HTTP call to the WhatsApp gateway. Uses context.Background() rather
// than the request context, which gets cancelled the moment the HTTP
// response is written - a notification that's mid-flight at that point
// should still complete, not get cut off.
func (s *BookingService) fireNotify(booking models.Booking, kind, note string) {
	go s.notify.NotifyForAction(context.Background(), booking, kind, note)
}

// fireAdminNotify is fireNotify's counterpart for the admin-facing
// direction (new request / started / finished) - same background-goroutine
// rationale, different recipient set.
func (s *BookingService) fireAdminNotify(booking models.Booking, kind, note string) {
	go s.notify.NotifyAdminsForAction(context.Background(), booking, kind, note)
}

// buildConflictDetail loads the booking owner's name to populate the
// conflictWith payload the frontend uses for its toast.
func (s *BookingService) buildConflictDetail(ctx context.Context, b models.Booking) models.ConflictDetail {
	fullName := ""
	if u, err := s.users.GetByID(ctx, b.UserID); err == nil && u != nil {
		fullName = u.FullName
	}
	return models.ConflictDetail{
		ID:           b.ID,
		UserFullName: fullName,
		StartTime:    b.StartTime.Format(time.RFC3339),
		EndTime:      b.EndTime.Format(time.RFC3339),
		Date:         b.Date,
		EndDate:      b.EndDate,
	}
}

// Validate applies the business rules for a new booking request. A booking
// is only blocked by an overlapping approved/in_use/finished booking -
// other pending requests may coexist (they get resolved at approval time).
// It also marks open-ended BMN loans, so callers must pass a pointer.
func (s *BookingService) Validate(ctx context.Context, in *models.BookingInput) error {
	resource, err := s.resources.GetByID(ctx, in.ResourceID)
	if err != nil {
		return err
	}
	if resource == nil {
		return apperror.NotFound("RESOURCE_NOT_FOUND", "resource not found")
	}

	if resource.NoReturnLoan() {
		// Stock loan without return: end_time mirrors start_time, units come from stock.
		in.EndTime, in.NoReturn, in.Quantity = in.StartTime, true, max(in.Quantity, 1)
	} else if !in.EndTime.After(in.StartTime) {
		return apperror.BadRequest("INVALID_RANGE", "end time must be after start time")
	} else {
		in.Quantity = 1
	}
	//if !isOnInterval(in.StartTime) || !isOnInterval(in.EndTime) {
	//	return apperror.BadRequest("INVALID_INTERVAL", "booking times must fall on 30-minute intervals")
	//}
	//if in.EndTime.Sub(in.StartTime) > maxBookingDuration {
	//	return apperror.BadRequest("TOO_LONG", "bookings cannot exceed 4 hours")
	//}
	if in.StartTime.Before(time.Now()) {
		return apperror.BadRequest("PAST_BOOKING", "booking start time must be in the future")
	}
	if !resource.IsAvailable {
		return apperror.Conflict("RESOURCE_UNAVAILABLE", "resource is not available for booking")
	}
	if in.NoReturn {
		// Approval re-checks under a row lock; this only warns early.
		if available := resource.StockGood + resource.StockDamaged; in.Quantity > available {
			return apperror.WithDetails(409, "NOT_ENOUGH_STOCK",
				"Stok tidak cukup: tersedia "+strconv.Itoa(available)+" unit.",
				models.StockDetail{Available: available, Good: resource.StockGood})
		}
	}

	conflicts, err := s.bookings.FindOverlapping(ctx, nil, in.ResourceID, in.StartTime, in.EndTime, models.StatusesBlockingNewBooking, "")
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return apperror.WithDetails(409, "BOOKING_CONFLICT", "Slot already approved for another user", s.buildConflictDetail(ctx, conflicts[0]))
	}

	return nil
}

// checkBookingRules applies the admin-toggled borrowing rules. It runs on
// create and again on approve, so requests made before a rule was enabled
// cannot slip through.
func (s *BookingService) checkBookingRules(ctx context.Context, actorID, ownerID, resourceID string) error {
	rules, err := s.rules.Get(ctx)
	if err != nil {
		return err
	}
	if rules.BlockUserUnfinished {
		unfinished, err := s.bookings.ListUnfinishedByUser(ctx, ownerID)
		if err != nil {
			return err
		}
		if len(unfinished) > 0 {
			return unfinishedBookingError(actorID, ownerID, s.userName(ctx, ownerID), s.resourceNames(ctx, unfinished))
		}
	}
	if rules.BlockResourceOpenUsage {
		holder, err := s.bookings.FindOpenUsage(ctx, resourceID)
		if err != nil {
			return err
		}
		if holder != nil {
			return resourceInUseError(actorID, holder.UserID, s.userName(ctx, holder.UserID))
		}
	}
	return nil
}

func unfinishedBookingError(actorID, ownerID, ownerName string, resourceNames []string) error {
	isSelf := actorID == ownerID
	who := ownerName
	if isSelf {
		who = "Anda"
	}
	return apperror.WithDetails(409, "USER_HAS_UNFINISHED_BOOKING",
		who+" belum menyelesaikan peminjaman aset "+strings.Join(resourceNames, ", ")+".",
		models.BookingRuleDetail{IsSelf: isSelf, UserFullName: ownerName, ResourceNames: resourceNames})
}

func resourceInUseError(actorID, holderID, holderName string) error {
	isSelf := actorID == holderID
	who := holderName
	if isSelf {
		who = "Anda"
	}
	return apperror.WithDetails(409, "RESOURCE_IN_USE",
		"Aset ini masih dipakai oleh "+who+" dan belum ditutup admin.",
		models.BookingRuleDetail{IsSelf: isSelf, UserFullName: holderName})
}

func (s *BookingService) userName(ctx context.Context, userID string) string {
	if u, err := s.users.GetByID(ctx, userID); err == nil && u != nil {
		return u.FullName
	}
	return "pegawai lain"
}

func (s *BookingService) resourceNames(ctx context.Context, bookings []models.Booking) []string {
	ids := make([]string, 0, len(bookings))
	for _, b := range bookings {
		ids = append(ids, b.ResourceID)
	}
	// A failed lookup only makes the warning less specific; the rule still blocks.
	byID, _ := s.resources.GetByIDs(ctx, ids)
	names := make([]string, 0, len(bookings))
	for _, b := range bookings {
		if r := byID[b.ResourceID]; r != nil && !slices.Contains(names, r.Name) {
			names = append(names, r.Name)
		}
	}
	return names
}

func (s *BookingService) Create(ctx context.Context, userID string, in models.BookingInput) (*models.Booking, error) {
	if err := s.Validate(ctx, &in); err != nil {
		return nil, err
	}
	if err := s.checkBookingRules(ctx, userID, userID, in.ResourceID); err != nil {
		return nil, err
	}
	booking, err := s.bookings.Create(ctx, userID, in)
	if err != nil {
		return nil, err
	}
	s.recordEvent(ctx, booking.ID, models.EventCreated, nil, models.BookingStatusPending, userID, "")
	s.fireAdminNotify(*booking, "requested", "")
	s.fireNotify(*booking, "requested", "")
	return booking, nil
}

// Approve approves a pending booking and auto-rejects any other pending
// booking that overlaps the same window. Returns the approved booking and
// the ids of anything auto-rejected. Notifies the owner of the approval
// (not the auto-rejected bookings' owners - that's surfaced to the admin
// via autoRejectedIds instead).
func (s *BookingService) Approve(ctx context.Context, actorID, id string) (*models.Booking, []string, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if booking == nil {
		return nil, nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if booking.Status == models.BookingStatusPending {
		if err := s.checkBookingRules(ctx, actorID, booking.UserID, booking.ResourceID); err != nil {
			return nil, nil, err
		}
	}

	var approved *models.Booking
	var autoRejectedIDs []string
	if booking.NoReturn {
		// Stock loans share the asset, so they take units instead of a time slot.
		approved, err = s.bookings.ApproveStockLoan(ctx, id)
	} else {
		approved, autoRejectedIDs, err = s.bookings.ApproveWithAutoReject(ctx, id)
	}
	if err != nil {
		switch err {
		case repository.ErrBookingNotPending:
			return nil, nil, apperror.Conflict("NOT_PENDING", "booking is not pending")
		case repository.ErrNotEnoughStock:
			return nil, nil, apperror.Conflict("NOT_ENOUGH_STOCK", "not enough units in stock to approve this loan")
		case repository.ErrApprovalConflict:
			conflicts, cErr := s.bookings.FindOverlapping(ctx, nil, booking.ResourceID, booking.StartTime, booking.EndTime, models.StatusesBlockingNewBooking, booking.ID)
			if cErr == nil && len(conflicts) > 0 {
				return nil, nil, apperror.WithDetails(409, "BOOKING_CONFLICT", "Slot already approved for another user", s.buildConflictDetail(ctx, conflicts[0]))
			}
			return nil, nil, apperror.Conflict("BOOKING_CONFLICT", "Slot already approved for another user")
		default:
			return nil, nil, err
		}
	}
	if approved == nil {
		return nil, nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}

	s.recordEvent(ctx, approved.ID, models.EventApproved, strPtr(models.BookingStatusPending), models.BookingStatusApproved, actorID, "")
	for _, rejectedID := range autoRejectedIDs {
		s.recordEvent(ctx, rejectedID, models.EventAutoRejected, strPtr(models.BookingStatusPending), models.BookingStatusRejected, actorID, "Auto-rejected: slot approved for another request")
	}

	s.fireNotify(*approved, models.BookingStatusApproved, "")

	return approved, autoRejectedIDs, nil
}

// Reject transitions a pending booking to rejected and notifies the owner,
// including the admin's optional note (e.g. explaining why).
func (s *BookingService) Reject(ctx context.Context, actorID, id, note string) (*models.Booking, error) {
	updated, err := s.transition(ctx, actorID, id, []string{models.BookingStatusPending}, models.BookingStatusRejected, models.EventRejected, note)
	if err != nil {
		return nil, err
	}
	s.fireNotify(*updated, models.BookingStatusRejected, note)
	return updated, nil
}

// Cancel transitions a pending or approved booking to cancelled. This is
// the user's own self-service cancel - deliberately does NOT notify
// anyone, since the actor and the owner are the same person.
func (s *BookingService) Cancel(ctx context.Context, actorID, id string) (*models.Booking, error) {
	return s.transition(ctx, actorID, id, []string{models.BookingStatusPending, models.BookingStatusApproved}, models.BookingStatusCancelled, models.EventCancelled, "")
}

// Revoke transitions an approved/in_use booking to cancelled, as an admin
// override, stamping admin_notes with the supplied reason and notifying
// the owner - distinct from Cancel even though both end in the same
// "cancelled" status, because here the actor and the owner are different
// people and the owner needs to know their asset access was pulled.
func (s *BookingService) Revoke(ctx context.Context, actorID, id, adminNotes, reason string) (*models.Booking, error) {
	userNote := adminNotes
	if userNote == "" {
		userNote = reason
	}

	notes := "Revoked by admin"
	if userNote != "" {
		notes = "Revoked by admin: " + userNote
	}

	updated, err := s.transition(ctx, actorID, id, []string{models.BookingStatusApproved, models.BookingStatusInUse}, models.BookingStatusCancelled, models.EventRevoked, notes)
	if err != nil {
		return nil, err
	}
	s.fireNotify(*updated, "revoked", userNote)
	return updated, nil
}

// Start transitions an approved booking to in_use. Allowed from its start
// date (Asia/Jakarta) onward, so a late booking can still be completed.
func (s *BookingService) Start(ctx context.Context, actorID, id string) (*models.Booking, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if booking.Status != models.BookingStatusApproved {
		return nil, apperror.Conflict("INVALID_STATUS", "booking must be approved before it can be started")
	}
	if utils.TodayJakarta().Before(utils.DateOnlyJakarta(booking.StartTime)) {
		return nil, apperror.Forbidden("NOT_START_DAY", "booking can only be started from its start date")
	}

	// Mirrors the frontend's gate, enforced server-side too: a booking
	// can't move to in_use without a "before" proof already on file, so
	// hitting the API directly can't skip the photo step and leave the
	// audit trail inconsistent.
	hasBefore, err := s.hasProof(ctx, id, models.ProofKindBefore)
	if err != nil {
		return nil, err
	}
	if !hasBefore {
		return nil, apperror.BadRequest("PHOTO_REQUIRED", "a 'before' proof photo is required before starting")
	}

	updated, err := s.bookings.SetStatus(ctx, id, models.BookingStatusInUse)
	if err != nil {
		return nil, err
	}
	s.recordEvent(ctx, id, models.EventStarted, strPtr(models.BookingStatusApproved), models.BookingStatusInUse, actorID, "")
	s.fireAdminNotify(*updated, "started", "")
	return updated, nil
}

// hasProof reports whether booking id already has a recorded proof of the
// given kind ("before" or "after").
func (s *BookingService) hasProof(ctx context.Context, bookingID, kind string) (bool, error) {
	proofs, err := s.proofs.ListByBooking(ctx, bookingID)
	if err != nil {
		return false, err
	}
	for _, p := range proofs {
		if p.Kind == kind {
			return true, nil
		}
	}
	return false, nil
}

// Finish transitions an in_use or needs_revision booking to finished. Requires at least one
// "after" proof photo to already be recorded.
func (s *BookingService) Finish(ctx context.Context, actorID, id string) (*models.Booking, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if booking.Status != models.BookingStatusInUse && booking.Status != models.BookingStatusNeedsRevision {
		return nil, apperror.Conflict("INVALID_STATUS", "booking must be in_use or needs_revision before it can be finished")
	}
	if booking.NoReturn && booking.Status == models.BookingStatusInUse {
		return nil, apperror.Conflict("RETURN_REQUIRED", "record the returned units and their condition first")
	}

	hasAfter, err := s.hasProof(ctx, id, models.ProofKindAfter)
	if err != nil {
		return nil, err
	}
	if !hasAfter {
		return nil, apperror.BadRequest("PHOTO_REQUIRED", "an 'after' proof photo is required before finishing")
	}

	updated, err := s.bookings.SetStatus(ctx, id, models.BookingStatusFinished)
	if err != nil {
		return nil, err
	}
	s.recordEvent(ctx, id, models.EventFinished, strPtr(booking.Status), models.BookingStatusFinished, actorID, "")
	s.fireAdminNotify(*updated, "finished", "")
	return updated, nil
}

// Return records units of a loan without return coming back, with the
// condition the borrower reports. Returns can be partial; the last one needs
// an after photo and finishes the booking.
func (s *BookingService) Return(ctx context.Context, actorID, id string, good, damaged int) (*models.Booking, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !booking.NoReturn {
		return nil, apperror.BadRequest("NOT_A_STOCK_LOAN", "only loans without return record returned units")
	}
	if booking.Status != models.BookingStatusInUse {
		return nil, apperror.Conflict("INVALID_STATUS", "units can only be returned while the loan is in use")
	}
	outstanding := booking.OutstandingUnits()
	n := good + damaged
	if good < 0 || damaged < 0 || n < 1 || n > outstanding {
		return nil, apperror.BadRequest("INVALID_RETURN", "return between 1 and "+strconv.Itoa(outstanding)+" units")
	}

	finish := n == outstanding
	if finish {
		hasAfter, err := s.hasProof(ctx, id, models.ProofKindAfter)
		if err != nil {
			return nil, err
		}
		if !hasAfter {
			return nil, apperror.BadRequest("PHOTO_REQUIRED", "an 'after' proof photo is required before the last return")
		}
	}

	updated, err := s.bookings.ReturnStockUnits(ctx, id, good, damaged, finish)
	if err == repository.ErrBookingChanged {
		return nil, apperror.Conflict("BOOKING_CHANGED", "booking changed; reload and try again")
	}
	if err != nil {
		return nil, err
	}
	notes := strconv.Itoa(n) + " unit dikembalikan: " + strconv.Itoa(good) + " baik, " + strconv.Itoa(damaged) + " rusak"
	s.recordEvent(ctx, id, models.EventReturned, strPtr(models.BookingStatusInUse), updated.Status, actorID, notes)
	if finish {
		s.fireAdminNotify(*updated, "finished", notes)
	}
	return updated, nil
}

// Close transitions a finished booking to closed (admin only).
func (s *BookingService) Close(ctx context.Context, actorID, id string, note string) (*models.Booking, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if booking.Status != models.BookingStatusFinished {
		return nil, apperror.Conflict("INVALID_STATUS", "booking must be finished before it can be closed")
	}

	updated, err := s.bookings.SetStatusWithNotes(ctx, id, models.BookingStatusClosed, note)
	if err != nil {
		return nil, err
	}
	s.recordEvent(ctx, id, models.EventClosed, strPtr(models.BookingStatusFinished), models.BookingStatusClosed, actorID, note)
	// No notification for close - it's just a final sign-off
	return updated, nil
}

// RequestRevision transitions a finished booking to needs_revision (admin only)
// and sends a notification to the owner with the provided note.
func (s *BookingService) RequestRevision(ctx context.Context, actorID, id string, note string) (*models.Booking, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if booking.Status != models.BookingStatusFinished && booking.Status != models.BookingStatusInUse {
		return nil, apperror.Conflict("INVALID_STATUS", "booking must either be finished or in_use before requesting revision")
	}
	if note == "" {
		return nil, apperror.BadRequest("VALIDATION_ERROR", "note is required when requesting revision")
	}

	updated, err := s.bookings.SetStatusWithNotes(ctx, id, models.BookingStatusNeedsRevision, note)
	if err != nil {
		return nil, err
	}
	s.recordEvent(ctx, id, models.EventRevisionRequested, strPtr(booking.Status), models.BookingStatusNeedsRevision, actorID, note)
	// Notify the owner that revision is requested
	s.fireNotify(*updated, "revision_requested", note)
	return updated, nil
}

// transition is a small shared helper for the simple, non-transactional
// status changes (reject/cancel/revoke) that only need a "current status
// must be one of X" precondition. It also writes the matching audit event.
func (s *BookingService) transition(ctx context.Context, actorID, id string, allowedFrom []string, newStatus, eventType, adminNotes string) (*models.Booking, error) {
	booking, err := s.bookings.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}

	allowed := slices.Contains(allowedFrom, booking.Status)
	if !allowed {
		return nil, apperror.Conflict("INVALID_STATUS", "booking status "+booking.Status+" cannot transition to "+newStatus)
	}

	var updated *models.Booking
	if booking.NoReturn && newStatus == models.BookingStatusCancelled {
		// Units handed out on approval go back to stock.
		updated, err = s.bookings.CancelStockLoan(ctx, id, booking.Status, adminNotes)
		if err == repository.ErrBookingChanged {
			return nil, apperror.Conflict("BOOKING_CHANGED", "booking changed; reload and try again")
		}
	} else {
		updated, err = s.bookings.SetStatusWithNotes(ctx, id, newStatus, adminNotes)
	}
	if err != nil {
		return nil, err
	}
	fromStatus := booking.Status
	s.recordEvent(ctx, id, eventType, &fromStatus, newStatus, actorID, adminNotes)
	return updated, nil
}
