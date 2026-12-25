-- 1. Device identity and push token
CREATE TABLE IF NOT EXISTS devices (
  device_id      TEXT PRIMARY KEY,
  hashed_secret  TEXT NOT NULL,
  fcm_token      TEXT,
  fcm_updated_at TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE devices ADD COLUMN IF NOT EXISTS fcm_token TEXT;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS fcm_updated_at TIMESTAMPTZ;

-- 2. Unified staging, verified ownership, and SIM lifecycle (1 row per E.164 number)
CREATE TABLE IF NOT EXISTS staging (
  number            TEXT PRIMARY KEY,
  upload_device_id  TEXT REFERENCES devices(device_id) ON DELETE SET NULL,
  claimed_device_id TEXT REFERENCES devices(device_id) ON DELETE CASCADE,
  sim_status        TEXT NOT NULL DEFAULT 'active'
                    CHECK (sim_status IN ('active', 'inactive')),
  status            TEXT NOT NULL DEFAULT 'unclaimed'
                    CHECK (status IN ('unclaimed', 'claimed')),
  verified_at       TIMESTAMPTZ,
  deactivated_at    TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (
    (status = 'claimed'   AND claimed_device_id IS NOT NULL) OR
    (status = 'unclaimed' AND claimed_device_id IS NULL)
  )
);

-- Drop unused OTP columns if upgrading from the temporary Termii schema.
ALTER TABLE staging DROP COLUMN IF EXISTS otp_device_id;
ALTER TABLE staging DROP COLUMN IF EXISTS otp_hash;
ALTER TABLE staging DROP COLUMN IF EXISTS otp_expires_at;
ALTER TABLE staging DROP COLUMN IF EXISTS otp_attempts;
ALTER TABLE staging DROP COLUMN IF EXISTS otp_sent_at;

CREATE INDEX IF NOT EXISTS idx_staging_claimed_active
  ON staging (claimed_device_id)
  WHERE status = 'claimed' AND sim_status = 'active';

CREATE INDEX IF NOT EXISTS idx_staging_upload_device
  ON staging (upload_device_id);

-- Migrate legacy device_numbers rows if upgrading an existing database, then drop the old table.
DO $$
BEGIN
  IF to_regclass('public.device_numbers') IS NOT NULL THEN
    INSERT INTO staging (number, upload_device_id, claimed_device_id, sim_status, status, verified_at, created_at, updated_at)
    SELECT number, device_id, device_id, 'active', 'claimed', registered_at, registered_at, now()
    FROM device_numbers
    ON CONFLICT (number) DO NOTHING;

    DROP TABLE device_numbers;
  END IF;
END $$;
