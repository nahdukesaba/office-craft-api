-- NOT VALID keeps uploaded loan documents in place.
ALTER TABLE public.booking_proofs DROP CONSTRAINT IF EXISTS booking_proofs_kind_check;
ALTER TABLE public.booking_proofs
    ADD CONSTRAINT booking_proofs_kind_check
        CHECK (kind IN ('before', 'after')) NOT VALID;

ALTER TABLE public.bookings DROP COLUMN IF EXISTS no_return;

ALTER TABLE public.resources
    DROP COLUMN IF EXISTS loan_return_required,
    DROP COLUMN IF EXISTS requires_loan_document;
