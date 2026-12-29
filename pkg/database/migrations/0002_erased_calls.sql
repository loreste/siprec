-- 0002_erased_calls: remembers erased calls, so that writes that were still
-- queued or being retried when a call was erased cannot store it again.
--
-- Only a SHA-256 hash of the SIP Call-ID is kept. Sessions that started after
-- erased_at are not affected, in case a Call-ID is reused.

CREATE TABLE erased_calls (
    call_id_hash BYTEA PRIMARY KEY,
    erased_at    TIMESTAMPTZ NOT NULL
);
