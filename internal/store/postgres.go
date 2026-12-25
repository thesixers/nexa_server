package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *PostgresStore) GetHashedSecret(ctx context.Context, deviceID string) (string, bool, error) {
	var hashed string
	err := s.pool.QueryRow(
		ctx,
		`SELECT hashed_secret FROM devices WHERE device_id = $1`,
		deviceID,
	).Scan(&hashed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return hashed, true, nil
}

func (s *PostgresStore) RegisterDevice(
	ctx context.Context,
	deviceID, hashedSecret string,
	numbers []string,
	fcmToken string,
) error {
	clean := NormalizeNumbers(numbers)
	token := strings.TrimSpace(fcmToken)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if token != "" {
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO devices (device_id, hashed_secret, fcm_token, fcm_updated_at)
			 VALUES ($1, $2, $3, now())
			 ON CONFLICT (device_id) DO UPDATE
			   SET hashed_secret = EXCLUDED.hashed_secret,
			       fcm_token = EXCLUDED.fcm_token,
			       fcm_updated_at = now()`,
			deviceID, hashedSecret, token,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO devices (device_id, hashed_secret)
			 VALUES ($1, $2)
			 ON CONFLICT (device_id) DO UPDATE SET hashed_secret = EXCLUDED.hashed_secret`,
			deviceID, hashedSecret,
		); err != nil {
			return err
		}
	}

	if err := stageNumbersTx(ctx, tx, deviceID, clean); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func (s *PostgresStore) SavePushToken(ctx context.Context, deviceID, fcmToken string) error {
	token := strings.TrimSpace(fcmToken)
	if token == "" {
		return s.ClearPushToken(ctx, deviceID)
	}
	_, err := s.pool.Exec(
		ctx,
		`UPDATE devices SET fcm_token = $1, fcm_updated_at = now() WHERE device_id = $2`,
		token, deviceID,
	)
	return err
}

func (s *PostgresStore) GetPushToken(ctx context.Context, deviceID string) (string, error) {
	var token sql.NullString
	err := s.pool.QueryRow(
		ctx,
		`SELECT fcm_token FROM devices WHERE device_id = $1`,
		deviceID,
	).Scan(&token)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return token.String, nil
}

func (s *PostgresStore) ClearPushToken(ctx context.Context, deviceID string) error {
	_, err := s.pool.Exec(
		ctx,
		`UPDATE devices SET fcm_token = NULL, fcm_updated_at = now() WHERE device_id = $1`,
		deviceID,
	)
	return err
}

// UpdateNumbers stages newly detected SIMs (or auto-reactivates inactive SIMs previously
// claimed by this exact device) and soft-flags removed SIMs as inactive without deleting rows.
func (s *PostgresStore) UpdateNumbers(ctx context.Context, deviceID string, numbers []string) error {
	clean := NormalizeNumbers(numbers)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := stageNumbersTx(ctx, tx, deviceID, clean); err != nil {
		return err
	}

	if len(clean) > 0 {
		if _, err := tx.Exec(
			ctx,
			`UPDATE staging
			 SET sim_status = 'inactive',
			     deactivated_at = now(),
			     updated_at = now()
			 WHERE claimed_device_id = $1
			   AND status = 'claimed'
			   AND sim_status = 'active'
			   AND NOT (number = ANY($2::text[]))`,
			deviceID, clean,
		); err != nil {
			return err
		}

		if _, err := tx.Exec(
			ctx,
			`UPDATE staging
			 SET sim_status = 'inactive',
			     deactivated_at = now(),
			     updated_at = now()
			 WHERE upload_device_id = $1
			   AND status = 'unclaimed'
			   AND sim_status = 'active'
			   AND NOT (number = ANY($2::text[]))`,
			deviceID, clean,
		); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// DeleteNumber soft-flags the caller's number as inactive instead of deleting history.
func (s *PostgresStore) DeleteNumber(ctx context.Context, deviceID, number string) error {
	_, err := s.pool.Exec(
		ctx,
		`UPDATE staging
		 SET sim_status = 'inactive',
		     deactivated_at = now(),
		     updated_at = now()
		 WHERE number = $1
		   AND (
		     (status = 'claimed' AND claimed_device_id = $2) OR
		     (status = 'unclaimed' AND upload_device_id = $2)
		   )`,
		number, deviceID,
	)
	return err
}

func (s *PostgresStore) LookupNumbers(ctx context.Context, numbers []string) (map[string]*string, error) {
	clean := NormalizeNumbers(numbers)
	results := make(map[string]*string, len(clean))
	if len(clean) == 0 {
		return results, nil
	}

	for _, num := range clean {
		results[num] = nil
	}

	rows, err := s.pool.Query(
		ctx,
		`SELECT number, claimed_device_id
		 FROM staging
		 WHERE number = ANY($1::text[])
		   AND status = 'claimed'
		   AND sim_status = 'active'
		   AND claimed_device_id IS NOT NULL`,
		clean,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var number, deviceID string
		if err := rows.Scan(&number, &deviceID); err != nil {
			return nil, err
		}
		idCopy := deviceID
		results[number] = &idCopy
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func (s *PostgresStore) GetNumbersByDevice(ctx context.Context, deviceID string) ([]string, error) {
	rows, err := s.pool.Query(
		ctx,
		`SELECT number
		 FROM staging
		 WHERE claimed_device_id = $1
		   AND status = 'claimed'
		   AND sim_status = 'active'
		 ORDER BY verified_at ASC NULLS LAST, created_at ASC`,
		deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	numbers := make([]string, 0, MaxActiveNumbersPerDevice)
	for rows.Next() {
		var num string
		if err := rows.Scan(&num); err != nil {
			return nil, err
		}
		numbers = append(numbers, num)
	}
	return numbers, rows.Err()
}

func (s *PostgresStore) HasActiveVerifiedNumber(ctx context.Context, deviceID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(
		ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM staging
		   WHERE claimed_device_id = $1
		     AND status = 'claimed'
		     AND sim_status = 'active'
		 )`,
		deviceID,
	).Scan(&exists)
	return exists, err
}

func (s *PostgresStore) GetDeviceNumbersState(ctx context.Context, deviceID string) ([]DeviceNumberSlot, error) {
	rows, err := s.pool.Query(
		ctx,
		`SELECT number, status, sim_status, (status = 'claimed' AND claimed_device_id = $1) AS is_owner, verified_at, deactivated_at
		 FROM staging
		 WHERE (status = 'claimed' AND claimed_device_id = $1)
		    OR (status = 'unclaimed' AND upload_device_id = $1)
		 ORDER BY (status = 'claimed') DESC, (sim_status = 'active') DESC, updated_at DESC`,
		deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	slots := make([]DeviceNumberSlot, 0, 4)
	for rows.Next() {
		var slot DeviceNumberSlot
		var verifiedAt, deactivatedAt sql.NullTime
		if err := rows.Scan(&slot.Number, &slot.Status, &slot.SimStatus, &slot.IsOwner, &verifiedAt, &deactivatedAt); err != nil {
			return nil, err
		}
		if verifiedAt.Valid {
			t := verifiedAt.Time
			slot.VerifiedAt = &t
		}
		if deactivatedAt.Valid {
			t := deactivatedAt.Time
			slot.DeactivatedAt = &t
		}
		slots = append(slots, slot)
	}
	return slots, rows.Err()
}

func (s *PostgresStore) ClaimVerifiedNumber(
	ctx context.Context,
	deviceID, number, replaceNumber string,
	now time.Time,
) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(
		ctx,
		`INSERT INTO staging (number, upload_device_id, sim_status, status, updated_at)
		 VALUES ($1, $2, 'active', 'unclaimed', $3)
		 ON CONFLICT (number) DO NOTHING`,
		number, deviceID, now,
	); err != nil {
		return err
	}

	replace := strings.TrimSpace(replaceNumber)
	if replace != "" && replace != number {
		if _, err := tx.Exec(
			ctx,
			`UPDATE staging
			 SET sim_status = 'inactive',
			     deactivated_at = $3,
			     updated_at = $3
			 WHERE number = $1
			   AND claimed_device_id = $2
			   AND status = 'claimed'
			   AND sim_status = 'active'`,
			replace, deviceID, now,
		); err != nil {
			return err
		}
	}

	var activeCount int
	if err := tx.QueryRow(
		ctx,
		`SELECT COUNT(*)
		 FROM staging
		 WHERE claimed_device_id = $1
		   AND status = 'claimed'
		   AND sim_status = 'active'
		   AND number <> $2`,
		deviceID, number,
	).Scan(&activeCount); err != nil {
		return err
	}
	if activeCount >= MaxActiveNumbersPerDevice {
		return ErrMaxActiveNumbers
	}

	if _, err := tx.Exec(
		ctx,
		`UPDATE staging
		 SET upload_device_id  = $2,
		     claimed_device_id = $2,
		     status            = 'claimed',
		     sim_status        = 'active',
		     verified_at       = $3,
		     deactivated_at    = NULL,
		     updated_at        = $3
		 WHERE number = $1`,
		number, deviceID, now,
	); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func stageNumbersTx(ctx context.Context, tx pgx.Tx, deviceID string, numbers []string) error {
	if len(numbers) == 0 {
		return nil
	}

	var activeClaimedCount int
	if err := tx.QueryRow(
		ctx,
		`SELECT COUNT(*)
		 FROM staging
		 WHERE claimed_device_id = $1
		   AND status = 'claimed'
		   AND sim_status = 'active'`,
		deviceID,
	).Scan(&activeClaimedCount); err != nil {
		return err
	}

	for _, num := range numbers {
		// Auto-reactivate only when the exact same verified owner re-inserts their inactive SIM
		// and still has room under the 2-active-number cap.
		if activeClaimedCount < MaxActiveNumbersPerDevice {
			tag, err := tx.Exec(
				ctx,
				`UPDATE staging
				 SET sim_status = 'active',
				     deactivated_at = NULL,
				     updated_at = now()
				 WHERE number = $1
				   AND status = 'claimed'
				   AND claimed_device_id = $2
				   AND sim_status = 'inactive'`,
				num, deviceID,
			)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				activeClaimedCount++
				continue
			}
		}

		// Otherwise insert non-destructively as unclaimed; never overwrite existing ownership/state.
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO staging (number, upload_device_id, sim_status, status)
			 VALUES ($1, $2, 'active', 'unclaimed')
			 ON CONFLICT (number) DO NOTHING`,
			num, deviceID,
		); err != nil {
			return err
		}
	}
	return nil
}
