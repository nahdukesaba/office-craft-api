-- BMN loans: equipment that needs a signed loan document, optionally with no return date.
ALTER TABLE public.resources
    ADD COLUMN IF NOT EXISTS requires_loan_document boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS loan_return_required   boolean NOT NULL DEFAULT true;

-- no_return marks an open-ended loan; its end_time mirrors start_time.
ALTER TABLE public.bookings
    ADD COLUMN IF NOT EXISTS no_return boolean NOT NULL DEFAULT false;

-- Scans of the signed loan document are stored like proof photos.
ALTER TABLE public.booking_proofs DROP CONSTRAINT IF EXISTS booking_proofs_kind_check;
ALTER TABLE public.booking_proofs
    ADD CONSTRAINT booking_proofs_kind_check
        CHECK (kind IN ('before', 'after', 'loan_document'));
