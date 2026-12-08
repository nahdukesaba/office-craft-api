-- Multi-unit BMN loans without return: warehouse stock split by condition,
-- and per-booking quantities so loans can be returned in parts.
ALTER TABLE public.resources
    ADD COLUMN IF NOT EXISTS stock_good    integer NOT NULL DEFAULT 1 CHECK (stock_good >= 0),
    ADD COLUMN IF NOT EXISTS stock_damaged integer NOT NULL DEFAULT 0 CHECK (stock_damaged >= 0);

ALTER TABLE public.bookings
    ADD COLUMN IF NOT EXISTS quantity         integer NOT NULL DEFAULT 1 CHECK (quantity >= 1),
    ADD COLUMN IF NOT EXISTS qty_damaged_lent integer NOT NULL DEFAULT 0 CHECK (qty_damaged_lent >= 0),
    ADD COLUMN IF NOT EXISTS returned_good    integer NOT NULL DEFAULT 0 CHECK (returned_good >= 0),
    ADD COLUMN IF NOT EXISTS returned_damaged integer NOT NULL DEFAULT 0 CHECK (returned_damaged >= 0);
