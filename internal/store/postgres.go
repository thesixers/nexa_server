package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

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

	if err := upsertNumbersTx(ctx, tx, deviceID, clean); err != nil {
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

func (s *PostgresStore) UpdateNumbers(ctx context.Context, deviceID string, numbers []string) error {
	clean := NormalizeNumbers(numbers)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := upsertNumbersTx(ctx, tx, deviceID, clean); err != nil {
		return err
	}

	if len(clean) > 0 {
		if _, err := tx.Exec(
			ctx,
			`DELETE FROM device_numbers WHERE device_id = $1 AND NOT (number = ANY($2::text[]))`,
			deviceID, clean,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(
			ctx,
			`DELETE FROM device_numbers WHERE device_id = $1`,
			deviceID,
		); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func (s *PostgresStore) DeleteNumber(ctx context.Context, deviceID, number string) error {
	_, err := s.pool.Exec(
		ctx,
		`DELETE FROM device_numbers WHERE number = $1 AND device_id = $2`,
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
		`SELECT number, device_id FROM device_numbers WHERE number = ANY($1::text[])`,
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
		`SELECT number FROM device_numbers WHERE device_id = $1 ORDER BY registered_at ASC`,
		deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	numbers := make([]string, 0, 2)
	for rows.Next() {
		var num string
		if err := rows.Scan(&num); err != nil {
			return nil, err
		}
		numbers = append(numbers, num)
	}
	return numbers, rows.Err()
}

func upsertNumbersTx(ctx context.Context, tx pgx.Tx, deviceID string, numbers []string) error {
	if len(numbers) == 0 {
		return nil
	}
	deviceIDs := make([]string, len(numbers))
	for i := range numbers {
		deviceIDs[i] = deviceID
	}
	_, err := tx.Exec(
		ctx,
		`INSERT INTO device_numbers (number, device_id)
		 SELECT n, d FROM UNNEST($1::text[], $2::text[]) AS t(n, d)
		 ON CONFLICT (number) DO UPDATE SET device_id = EXCLUDED.device_id`,
		numbers, deviceIDs,
	)
	return err
}
