ALTER TABLE public.bookings
    DROP COLUMN IF EXISTS returned_damaged,
    DROP COLUMN IF EXISTS returned_good,
    DROP COLUMN IF EXISTS qty_damaged_lent,
    DROP COLUMN IF EXISTS quantity;

ALTER TABLE public.resources
    DROP COLUMN IF EXISTS stock_damaged,
    DROP COLUMN IF EXISTS stock_good;
