package handlers

import (
	"context"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"office-craft-api/internal/apperror"
	"office-craft-api/internal/middleware"
	"office-craft-api/internal/models"
	"office-craft-api/internal/repository"
	"office-craft-api/internal/services"
)

type BookingHandler struct {
	bookings  *repository.BookingRepository
	resources *repository.ResourceRepository
	users     *repository.UserRepository
	proofs    *repository.ProofRepository
	events    *repository.BookingEventRepository
	svc       *services.BookingService
}

func NewBookingHandler(bookings *repository.BookingRepository, resources *repository.ResourceRepository, users *repository.UserRepository, proofs *repository.ProofRepository, events *repository.BookingEventRepository, svc *services.BookingService) *BookingHandler {
	return &BookingHandler{bookings: bookings, resources: resources, users: users, proofs: proofs, events: events, svc: svc}
}

func (h *BookingHandler) enrich(ctx context.Context, b models.Booking) models.BookingWithDetails {
	out := models.BookingWithDetails{Booking: b}
	if res, err := h.resources.GetByID(ctx, b.ResourceID); err == nil {
		out.Resource = res
	}
	if usr, err := h.users.GetByID(ctx, b.UserID); err == nil {
		out.User = usr
	}
	return out
}

func parseTimeQuery(v string) *time.Time {
	if v == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return &t
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return &t
	}
	return nil
}

func (h *BookingHandler) List(c *fiber.Ctx) error {
	filter := repository.BookingFilter{
		Status:     c.Query("status"),
		ResourceID: c.Query("resourceId"),
		From:       parseTimeQuery(c.Query("from")),
		To:         parseTimeQuery(c.Query("to")),
	}
	filter.Page, _ = strconv.Atoi(c.Query("page", "1"))
	filter.PageSize, _ = strconv.Atoi(c.Query("pageSize", "20"))

	// Non-admins may only ever see their own bookings, regardless of what
	// userId filter they pass.
	if middleware.RoleFromCtx(c) != models.RoleAdmin {
		filter.UserID = middleware.UserIDFromCtx(c)
	} else {
		filter.UserID = c.Query("userId")
		filter.Search = strings.TrimSpace(c.Query("search"))
	}

	items, total, err := h.bookings.List(c.Context(), filter)
	if err != nil {
		log.Printf("bookings.List: %v", err)
		return apperror.Internal("failed to list bookings")
	}

	resourceCache := make(map[string]*models.Resource)
	userCache := make(map[string]*models.AppUser)

	if len(items) > 0 {
		resIDSet := make(map[string]struct{})
		usrIDSet := make(map[string]struct{})
		for _, b := range items {
			if b.ResourceID != "" {
				resIDSet[b.ResourceID] = struct{}{}
			}
			if b.UserID != "" {
				usrIDSet[b.UserID] = struct{}{}
			}
		}
		if len(resIDSet) > 0 {
			resIDs := make([]string, 0, len(resIDSet))
			for id := range resIDSet {
				resIDs = append(resIDs, id)
			}
			if batchRes, err := h.resources.GetByIDs(c.Context(), resIDs); err == nil {
				for id, r := range batchRes {
					resourceCache[id] = r
				}
			}
		}
		if len(usrIDSet) > 0 {
			usrIDs := make([]string, 0, len(usrIDSet))
			for id := range usrIDSet {
				usrIDs = append(usrIDs, id)
			}
			if batchUsr, err := h.users.GetByIDs(c.Context(), usrIDs); err == nil {
				for id, u := range batchUsr {
					userCache[id] = u
				}
			}
		}
	}

	enriched := make([]models.BookingWithDetails, 0, len(items))
	for _, b := range items {
		out := models.BookingWithDetails{Booking: b}
		if b.ResourceID != "" {
			if res, ok := resourceCache[b.ResourceID]; ok {
				out.Resource = res
			} else if res, err := h.resources.GetByID(c.Context(), b.ResourceID); err == nil {
				resourceCache[b.ResourceID] = res
				out.Resource = res
			}
		}
		if b.UserID != "" {
			if usr, ok := userCache[b.UserID]; ok {
				out.User = usr
			} else if usr, err := h.users.GetByID(c.Context(), b.UserID); err == nil {
				userCache[b.UserID] = usr
				out.User = usr
			}
		}
		enriched = append(enriched, out)
	}

	pageSize := filter.PageSize
	if pageSize < 1 {
		pageSize = 20
	}
	totalPages := int((total + int64(pageSize) - 1) / int64(pageSize))

	return c.JSON(models.PaginatedBookings{
		Data:       enriched,
		Page:       filter.Page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: totalPages,
	})
}

func (h *BookingHandler) canAccess(c *fiber.Ctx, b *models.Booking) bool {
	if middleware.RoleFromCtx(c) == models.RoleAdmin {
		return true
	}
	return b.UserID == middleware.UserIDFromCtx(c)
}

func (h *BookingHandler) Get(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}
	return c.JSON(h.enrich(c.Context(), *b))
}

func (h *BookingHandler) Create(c *fiber.Ctx) error {
	var in models.BookingInput
	if err := c.BodyParser(&in); err != nil {
		return apperror.BadRequest("INVALID_BODY", "invalid request body")
	}
	if in.ResourceID == "" {
		return apperror.BadRequest("VALIDATION_ERROR", "resourceId is required")
	}

	userID := middleware.UserIDFromCtx(c) // userId is always derived from the JWT
	booking, err := h.svc.Create(c.Context(), userID, in)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(h.enrich(c.Context(), *booking))
}

// Approve approves a pending booking, auto-rejecting any other pending
// booking that overlaps the same window.
func (h *BookingHandler) Approve(c *fiber.Ctx) error {
	actorID := middleware.UserIDFromCtx(c)
	approved, autoRejectedIDs, err := h.svc.Approve(c.Context(), actorID, c.Params("id"))
	if err != nil {
		return err
	}
	if autoRejectedIDs == nil {
		autoRejectedIDs = []string{}
	}
	return c.JSON(models.ApproveBookingResponse{
		Booking:         h.enrich(c.Context(), *approved),
		AutoRejectedIDs: autoRejectedIDs,
	})
}

func (h *BookingHandler) Reject(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if middleware.RoleFromCtx(c) != models.RoleAdmin {
		return apperror.Forbidden("FORBIDDEN", "admin privileges required")
	}

	var in models.RejectInput
	_ = c.BodyParser(&in) // body is optional

	updated, err := h.svc.Reject(c.Context(), middleware.UserIDFromCtx(c), b.ID, in.AdminNotes)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

func (h *BookingHandler) Cancel(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}
	updated, err := h.svc.Cancel(c.Context(), middleware.UserIDFromCtx(c), b.ID)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// Revoke is an admin-only override that cancels an approved/in_use booking.
func (h *BookingHandler) Revoke(c *fiber.Ctx) error {
	var in models.RevokeInput
	_ = c.BodyParser(&in) // body is optional

	updated, err := h.svc.Revoke(c.Context(), middleware.UserIDFromCtx(c), c.Params("id"), in.AdminNotes, in.Reason)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// Start transitions an approved booking to in_use.
func (h *BookingHandler) Start(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}
	updated, err := h.svc.Start(c.Context(), middleware.UserIDFromCtx(c), b.ID)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// Finish transitions an in_use or needs_revision booking to finished.
func (h *BookingHandler) Finish(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}
	updated, err := h.svc.Finish(c.Context(), middleware.UserIDFromCtx(c), b.ID)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// Return records returned units of a loan without return (owner or admin).
func (h *BookingHandler) Return(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}
	var in models.ReturnInput
	if err := c.BodyParser(&in); err != nil {
		return apperror.BadRequest("INVALID_BODY", "invalid request body")
	}
	updated, err := h.svc.Return(c.Context(), middleware.UserIDFromCtx(c), b.ID, in.Good, in.Damaged)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// Close transitions a finished booking to closed (admin only).
func (h *BookingHandler) Close(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}

	var in models.CloseInput
	if err := c.BodyParser(&in); err != nil {
		return apperror.BadRequest("INVALID_BODY", "invalid request body")
	}

	updated, err := h.svc.Close(c.Context(), middleware.UserIDFromCtx(c), b.ID, in.AdminNotes)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// RequestRevision transitions a finished booking to needs_revision (admin only)
// and sends a notification to the owner with the provided note.
func (h *BookingHandler) RequestRevision(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}

	var in models.RequestRevisionInput
	if err := c.BodyParser(&in); err != nil {
		return apperror.BadRequest("INVALID_BODY", "invalid request body")
	}

	updated, err := h.svc.RequestRevision(c.Context(), middleware.UserIDFromCtx(c), b.ID, in.AdminNotes)
	if err != nil {
		return err
	}
	return c.JSON(h.enrich(c.Context(), *updated))
}

// History returns a booking's full audit trail - every status change plus
// every proof upload - merged into a single chronological timeline.
func (h *BookingHandler) History(c *fiber.Ctx) error {
	b, err := h.bookings.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return apperror.Internal("failed to load booking")
	}
	if b == nil {
		return apperror.NotFound("BOOKING_NOT_FOUND", "booking not found")
	}
	if !h.canAccess(c, b) {
		return apperror.Forbidden("FORBIDDEN", "you do not have access to this booking")
	}

	events, err := h.events.ListByBooking(c.Context(), b.ID)
	if err != nil {
		return apperror.Internal("failed to load booking history")
	}
	proofs, err := h.proofs.ListByBooking(c.Context(), b.ID)
	if err != nil {
		return apperror.Internal("failed to load booking proofs")
	}

	// Pre-populate actor/uploader cache in a single batch query so a booking
	// with multiple actors doesn't hit the DB sequentially per actor.
	actorCache := map[string]*models.AppUser{}
	actorIDSet := map[string]struct{}{}
	for _, e := range events {
		if e.ActorID != nil && *e.ActorID != "" {
			actorIDSet[*e.ActorID] = struct{}{}
		}
	}
	for _, p := range proofs {
		if p.UploadedBy != "" {
			actorIDSet[p.UploadedBy] = struct{}{}
		}
	}
	if len(actorIDSet) > 0 {
		actorIDs := make([]string, 0, len(actorIDSet))
		for id := range actorIDSet {
			actorIDs = append(actorIDs, id)
		}
		if batchActors, err := h.users.GetByIDs(c.Context(), actorIDs); err == nil {
			for id, u := range batchActors {
				actorCache[id] = u
			}
		}
	}
	loadActor := func(id string) *models.AppUser {
		if id == "" {
			return nil
		}
		if u, ok := actorCache[id]; ok {
			return u
		}
		u, _ := h.users.GetByID(c.Context(), id)
		actorCache[id] = u
		return u
	}

	timeline := make([]models.TimelineEntry, 0, len(events)+len(proofs))
	for _, e := range events {
		entry := models.TimelineEntry{
			Type:       models.TimelineStatusChange,
			Timestamp:  e.CreatedAt,
			EventType:  e.EventType,
			FromStatus: e.FromStatus,
			ToStatus:   e.ToStatus,
			Notes:      e.Notes,
		}
		if e.ActorID != nil {
			entry.ActorID = e.ActorID
			entry.Actor = loadActor(*e.ActorID)
		}
		timeline = append(timeline, entry)
	}
	for _, p := range proofs {
		actorID := p.UploadedBy
		entry := models.TimelineEntry{
			Type:      models.TimelineProofUploaded,
			Timestamp: p.CreatedAt,
			ActorID:   &actorID,
			Actor:     loadActor(actorID),
			ProofID:   p.ID,
			ProofKind: p.Kind,
			ProofPath: p.Path,
		}
		timeline = append(timeline, entry)
	}

	sort.Slice(timeline, func(i, j int) bool {
		return timeline[i].Timestamp.Before(timeline[j].Timestamp)
	})

	return c.JSON(timeline)
}
