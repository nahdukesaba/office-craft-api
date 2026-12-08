package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"office-craft-api/internal/models"
	"office-craft-api/internal/utils"
)

type BookingRepository struct {
	pool *pgxpool.Pool
}

func NewBookingRepository(pool *pgxpool.Pool) *BookingRepository {
	return &BookingRepository{pool: pool}
}

var (
	// ErrBookingNotPending is returned by ApproveWithAutoReject when the
	// booking is no longer in "pending" status (e.g. a concurrent request
	// already approved/rejected it).
	ErrBookingNotPending = errors.New("booking is not pending")
	// ErrApprovalConflict is returned when another approved/in_use/finished
	// booking already overlaps the requested window.
	ErrApprovalConflict = errors.New("resource already booked for the requested window")
)

type BookingFilter struct {
	Status     string
	ResourceID string
	UserID     string
	Search     string // matches the booker's name or email
	From       *time.Time
	To         *time.Time
	Page       int
	PageSize   int
}

const bookingColumns = `
	b.id, b.resource_id, b.user_id, b.start_time, b.end_time, b.status, b.purpose, b.admin_notes, b.created_at, b.updated_at,
	b.no_return, b.quantity, b.qty_damaged_lent, b.returned_good, b.returned_damaged
`

const bookingUserSearchFilter = ` AND b.user_id IN (
	SELECT u.id
	FROM public.app_users u
	LEFT JOIN public.app_pegawai p
		ON p.app_user_id = u.id
		AND p.deleted_at IS NULL
	WHERE u.deleted_at IS NULL
	  AND (p.full_name ILIKE $%d OR u.email ILIKE $%d)
)`

func populateDerived(b *models.Booking) {
	b.Date = utils.DateOnlyJakarta(b.StartTime).Format("2006-01-02")
	b.EndDate = utils.DateOnlyJakarta(b.EndTime).Format("2006-01-02")
}

func scanBooking(row pgx.Row) (*models.Booking, error) {
	var b models.Booking
	if err := row.Scan(&b.ID, &b.ResourceID, &b.UserID, &b.StartTime, &b.EndTime, &b.Status, &b.Purpose, &b.AdminNotes, &b.CreatedAt, &b.UpdatedAt, &b.NoReturn,
		&b.Quantity, &b.QtyDamagedLent, &b.ReturnedGood, &b.ReturnedDamaged); err != nil {
		return nil, err
	}
	populateDerived(&b)
	return &b, nil
}

// FindOverlapping returns bookings on resourceID whose [start,end) window
// overlaps the given range and whose status is in statuses, optionally
// excluding one booking id. Ordered by start_time so callers can treat the
// first result as "the" conflicting booking. Pass a nil tx to run outside a
// transaction.
func (r *BookingRepository) FindOverlapping(ctx context.Context, tx pgx.Tx, resourceID string, start, end time.Time, statuses []string, excludeBookingID string) ([]models.Booking, error) {
	query := fmt.Sprintf(`
		SELECT %s FROM public.bookings b
		WHERE b.resource_id = $1
		  AND b.status = ANY($2)
		  AND b.start_time < $4
		  AND b.end_time > $3
		  AND ($5::uuid IS NULL OR b.id != $5::uuid)
		  AND b.deleted_at IS NULL
		ORDER BY b.start_time ASC
	`, bookingColumns)

	// Bind SQL NULL rather than "" when there's nothing to exclude - binding
	// "" would force Postgres to parse it as a uuid literal (since $5 is
	// also used with an explicit ::uuid cast below) before the OR ever gets
	// a chance to short-circuit, which fails with "invalid input syntax for
	// type uuid".
	var excludeParam interface{}
	if excludeBookingID != "" {
		excludeParam = excludeBookingID
	}

	var rows pgx.Rows
	var err error
	if tx != nil {
		rows, err = tx.Query(ctx, query, resourceID, statuses, start, end, excludeParam)
	} else {
		rows, err = r.pool.Query(ctx, query, resourceID, statuses, start, end, excludeParam)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (r *BookingRepository) Create(ctx context.Context, userID string, in models.BookingInput) (*models.Booking, error) {
	query := fmt.Sprintf(`
		INSERT INTO public.bookings AS b (resource_id, user_id, start_time, end_time, status, purpose, no_return, quantity)
		VALUES ($1, $2, $3, $4, 'pending', $5, $6, $7)
		RETURNING %s
	`, bookingColumns)
	row := r.pool.QueryRow(ctx, query, in.ResourceID, userID, in.StartTime, in.EndTime, in.Purpose, in.NoReturn, max(in.Quantity, 1))
	return scanBooking(row)
}

func (r *BookingRepository) GetByID(ctx context.Context, id string) (*models.Booking, error) {
	query := fmt.Sprintf(`SELECT %s FROM public.bookings b WHERE b.id = $1 AND b.deleted_at IS NULL`, bookingColumns)
	row := r.pool.QueryRow(ctx, query, id)
	b, err := scanBooking(row)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return b, nil
}

// SetStatus performs a plain, unconditional status transition (used for
// reject/cancel, where no auto-reject fan-out or conflict re-check applies).
func (r *BookingRepository) SetStatus(ctx context.Context, id, status string) (*models.Booking, error) {
	return r.SetStatusWithNotes(ctx, id, status, "")
}

// SetStatusWithNotes is like SetStatus but also stamps admin_notes (used for
// revoke, and internally for auto-reject).
func (r *BookingRepository) SetStatusWithNotes(ctx context.Context, id, status, adminNotes string) (*models.Booking, error) {
	query := fmt.Sprintf(`
		UPDATE public.bookings AS b
		SET status = $1, admin_notes = CASE WHEN $2 = '' THEN admin_notes ELSE $2 END
		WHERE b.id = $3 AND b.deleted_at IS NULL
		RETURNING %s
	`, bookingColumns)
	row := r.pool.QueryRow(ctx, query, status, adminNotes, id)
	b, err := scanBooking(row)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return b, nil
}

// ApproveWithAutoReject atomically approves a pending booking, but only if
// no approved/in_use/finished booking already overlaps its window. On
// success, every other *pending* booking overlapping the same window is
// auto-rejected with an explanatory admin_notes entry. Returns the updated
// booking plus the ids of any auto-rejected bookings.
func (r *BookingRepository) ApproveWithAutoReject(ctx context.Context, id string) (*models.Booking, []string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	lockQuery := fmt.Sprintf(`SELECT %s FROM public.bookings b WHERE b.id = $1 AND b.deleted_at IS NULL FOR UPDATE`, bookingColumns)
	row := tx.QueryRow(ctx, lockQuery, id)
	booking, err := scanBooking(row)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if booking.Status != models.BookingStatusPending {
		return nil, nil, ErrBookingNotPending
	}

	conflicts, err := r.FindOverlapping(ctx, tx, booking.ResourceID, booking.StartTime, booking.EndTime, models.StatusesBlockingNewBooking, booking.ID)
	if err != nil {
		return nil, nil, err
	}
	if len(conflicts) > 0 {
		return nil, nil, ErrApprovalConflict
	}

	updateQuery := fmt.Sprintf(`
		UPDATE public.bookings AS b SET status = 'approved' WHERE b.id = $1 AND b.deleted_at IS NULL
		RETURNING %s
	`, bookingColumns)
	row = tx.QueryRow(ctx, updateQuery, id)
	approved, err := scanBooking(row)
	if err != nil {
		return nil, nil, err
	}

	pendingOverlaps, err := r.FindOverlapping(ctx, tx, booking.ResourceID, booking.StartTime, booking.EndTime, []string{models.BookingStatusPending}, booking.ID)
	if err != nil {
		return nil, nil, err
	}

	var autoRejectedIDs []string
	for _, p := range pendingOverlaps {
		_, err := tx.Exec(ctx, `
			UPDATE public.bookings SET status = 'rejected', admin_notes = $1 WHERE id = $2 AND deleted_at IS NULL
		`, "Auto-rejected: slot approved for another request", p.ID)
		if err != nil {
			return nil, nil, err
		}
		autoRejectedIDs = append(autoRejectedIDs, p.ID)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}

	return approved, autoRejectedIDs, nil
}

// ListUnfinishedByUser returns the user's started bookings that are not finished yet.
func (r *BookingRepository) ListUnfinishedByUser(ctx context.Context, userID string) ([]models.Booking, error) {
	query := fmt.Sprintf(`
		SELECT %s FROM public.bookings b
		WHERE b.user_id = $1 AND b.status = ANY($2) AND NOT b.no_return AND b.deleted_at IS NULL
		ORDER BY b.start_time ASC
	`, bookingColumns)
	return r.queryBookings(ctx, query, userID, models.StatusesUnfinishedByUser)
}

// FindOpenUsage returns the oldest booking still holding resourceID, or nil.
func (r *BookingRepository) FindOpenUsage(ctx context.Context, resourceID string) (*models.Booking, error) {
	query := fmt.Sprintf(`
		SELECT %s FROM public.bookings b
		WHERE b.resource_id = $1
		  AND b.deleted_at IS NULL
		  AND NOT b.no_return -- stock loans share an asset; stock limits them instead
		  AND (b.status = ANY($2) OR (b.status = 'approved' AND b.end_time < now()))
		ORDER BY b.start_time ASC
		LIMIT 1
	`, bookingColumns)
	out, err := r.queryBookings(ctx, query, resourceID, models.StatusesHoldingResource)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}

// ListOverdue returns unfinished bookings whose end time has passed.
func (r *BookingRepository) ListOverdue(ctx context.Context) ([]models.Booking, error) {
	query := fmt.Sprintf(`
		SELECT %s FROM public.bookings b
		WHERE b.status = ANY($1) AND b.end_time < now() AND NOT b.no_return AND b.deleted_at IS NULL
		ORDER BY b.user_id, b.start_time ASC
	`, bookingColumns)
	return r.queryBookings(ctx, query, models.StatusesOverdueReminder)
}

var (
	// ErrNotEnoughStock means the warehouse cannot cover a loan's quantity.
	ErrNotEnoughStock = errors.New("not enough units in stock")
	// ErrBookingChanged means the booking moved on since the caller read it.
	ErrBookingChanged = errors.New("booking changed")
)

func lockBooking(ctx context.Context, tx pgx.Tx, id string) (*models.Booking, error) {
	query := fmt.Sprintf(`SELECT %s FROM public.bookings b WHERE b.id = $1 AND b.deleted_at IS NULL FOR UPDATE`, bookingColumns)
	return scanBooking(tx.QueryRow(ctx, query, id))
}

func moveStock(ctx context.Context, tx pgx.Tx, resourceID string, good, damaged int) error {
	_, err := tx.Exec(ctx, `
		UPDATE public.resources
		SET stock_good = stock_good + $1, stock_damaged = stock_damaged + $2
		WHERE id = $3
	`, good, damaged, resourceID)
	return err
}

// ApproveStockLoan approves a pending loan without return and takes its units
// from stock, good ones first. The resource row is locked so two approvals
// cannot hand out the same units.
func (r *BookingRepository) ApproveStockLoan(ctx context.Context, id string) (*models.Booking, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	b, err := lockBooking(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if b.Status != models.BookingStatusPending {
		return nil, ErrBookingNotPending
	}

	var good, damaged int
	if err := tx.QueryRow(ctx, `SELECT stock_good, stock_damaged FROM public.resources WHERE id = $1 FOR UPDATE`, b.ResourceID).Scan(&good, &damaged); err != nil {
		return nil, err
	}
	takeGood, takeDamaged, ok := models.AllocateLoanUnits(b.Quantity, good, damaged)
	if !ok {
		return nil, ErrNotEnoughStock
	}
	if err := moveStock(ctx, tx, b.ResourceID, -takeGood, -takeDamaged); err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`UPDATE public.bookings AS b SET status = 'approved', qty_damaged_lent = $1 WHERE b.id = $2 RETURNING %s`, bookingColumns)
	approved, err := scanBooking(tx.QueryRow(ctx, query, takeDamaged, id))
	if err != nil {
		return nil, err
	}
	return approved, tx.Commit(ctx)
}

// ReturnStockUnits puts returned units back in stock under the condition the
// borrower reported. finish must be true exactly when these are the last units.
func (r *BookingRepository) ReturnStockUnits(ctx context.Context, id string, good, damaged int, finish bool) (*models.Booking, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	b, err := lockBooking(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	n := good + damaged
	if b.Status != models.BookingStatusInUse || good < 0 || damaged < 0 || n < 1 ||
		n > b.OutstandingUnits() || (n == b.OutstandingUnits()) != finish {
		return nil, ErrBookingChanged
	}
	if err := moveStock(ctx, tx, b.ResourceID, good, damaged); err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`
		UPDATE public.bookings AS b
		SET returned_good = returned_good + $1, returned_damaged = returned_damaged + $2,
		    status = CASE WHEN $3 THEN 'finished' ELSE status END
		WHERE b.id = $4
		RETURNING %s
	`, bookingColumns)
	updated, err := scanBooking(tx.QueryRow(ctx, query, good, damaged, finish, id))
	if err != nil {
		return nil, err
	}
	return updated, tx.Commit(ctx)
}

// CancelStockLoan cancels a loan without return and puts the units still out
// back in stock. fromStatus guards against a concurrent status change.
func (r *BookingRepository) CancelStockLoan(ctx context.Context, id, fromStatus, adminNotes string) (*models.Booking, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	b, err := lockBooking(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if b.Status != fromStatus {
		return nil, ErrBookingChanged
	}
	// Units leave stock on approval, so only approved or in-use loans hold any.
	if b.Status == models.BookingStatusApproved || b.Status == models.BookingStatusInUse {
		good, damaged := b.ReleaseLoanUnits()
		if err := moveStock(ctx, tx, b.ResourceID, good, damaged); err != nil {
			return nil, err
		}
	}

	query := fmt.Sprintf(`
		UPDATE public.bookings AS b
		SET status = 'cancelled', admin_notes = CASE WHEN $1 = '' THEN admin_notes ELSE $1 END
		WHERE b.id = $2
		RETURNING %s
	`, bookingColumns)
	updated, err := scanBooking(tx.QueryRow(ctx, query, adminNotes, id))
	if err != nil {
		return nil, err
	}
	return updated, tx.Commit(ctx)
}

func (r *BookingRepository) queryBookings(ctx context.Context, query string, args ...interface{}) ([]models.Booking, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// likeContains builds a "contains" pattern that treats % and _ in user input literally.
func likeContains(term string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(term) + "%"
}

func (r *BookingRepository) List(ctx context.Context, f BookingFilter) ([]models.Booking, int64, error) {
	where := "WHERE b.deleted_at IS NULL"
	args := []interface{}{}
	argN := 1

	if f.Status != "" {
		where += fmt.Sprintf(" AND b.status = $%d", argN)
		args = append(args, f.Status)
		argN++
	}
	if f.ResourceID != "" {
		where += fmt.Sprintf(" AND b.resource_id = $%d", argN)
		args = append(args, f.ResourceID)
		argN++
	}
	if f.UserID != "" {
		where += fmt.Sprintf(" AND b.user_id = $%d", argN)
		args = append(args, f.UserID)
		argN++
	}
	if f.Search != "" {
		where += fmt.Sprintf(bookingUserSearchFilter, argN, argN)
		args = append(args, likeContains(f.Search))
		argN++
	}
	if f.From != nil {
		where += fmt.Sprintf(" AND b.end_time >= $%d", argN)
		args = append(args, *f.From)
		argN++
	}
	if f.To != nil {
		where += fmt.Sprintf(" AND b.start_time <= $%d", argN)
		args = append(args, *f.To)
		argN++
	}

	var total int64
	countQuery := "SELECT COUNT(*) FROM public.bookings b " + where
	if err := r.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	page := f.Page
	if page < 1 {
		page = 1
	}
	pageSize := f.PageSize
	if pageSize < 1 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	query := fmt.Sprintf(`SELECT %s FROM public.bookings b %s ORDER BY b.start_time DESC, b.id DESC LIMIT $%d OFFSET $%d`,
		bookingColumns, where, argN, argN+1)
	args = append(args, pageSize, offset)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []models.Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *b)
	}
	return out, total, rows.Err()
}

// ListPublic returns all bookings (optionally scoped to a resource) without
// pagination, for unauthenticated calendar/availability views. Only minimal
// fields are exposed by the handler layer.
func (r *BookingRepository) ListPublic(ctx context.Context, resourceID string, month int, year int) ([]models.Booking, error) {
	query := fmt.Sprintf(`SELECT %s FROM public.bookings b WHERE b.deleted_at IS NULL AND b.status IN ('pending','approved','in_use','finished')`, bookingColumns)
	args := []interface{}{}
	arg := 1
	if resourceID != "" {
		query += fmt.Sprintf(" AND b.resource_id = $%d", arg)
		args = append(args, resourceID)
		arg++
	}
	if year != 0 {
		if month != 0 {
			query += fmt.Sprintf(" AND EXTRACT(MONTH FROM b.start_time) = $%d", arg)
			arg++
		}
		query += fmt.Sprintf(" AND EXTRACT(YEAR FROM b.start_time) = $%d", arg)
		arg++
		args = append(args, month, year)
	}

	query += " ORDER BY b.start_time ASC"

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (r *BookingRepository) CountByStatus(ctx context.Context) (map[string]int64, error) {
	rows, err := r.pool.Query(ctx, `SELECT status, COUNT(*) FROM public.bookings WHERE deleted_at IS NULL GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]int64{}
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		out[status] = count
	}
	return out, rows.Err()
}

// SoftDelete marks a booking as deleted without removing the row (or its
// proofs/events, which remain queryable for audit purposes even though no
// current endpoint exposes deleting a booking).
func (r *BookingRepository) SoftDelete(ctx context.Context, id string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE public.bookings SET deleted_at = now() WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ListForDateRange returns every booking (any status) whose start_time
// falls within [from, to), for the reports/export and reports/insights
// endpoints. Not paginated - reports are expected to cover a bounded range
// like a month, not the whole table.
func (r *BookingRepository) ListForDateRange(ctx context.Context, from, to time.Time) ([]models.Booking, error) {
	query := fmt.Sprintf(`
		SELECT %s FROM public.bookings b
		WHERE b.deleted_at IS NULL AND b.start_time >= $1 AND b.start_time < $2
		ORDER BY b.start_time ASC
	`, bookingColumns)

	rows, err := r.pool.Query(ctx, query, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}
