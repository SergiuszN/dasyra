package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"dasyra/internal/dom"
)

// AIAccounts holds the ChatGPT logins of the providers that run on a subscription.
type AIAccounts struct{ DB *DB }

func (r AIAccounts) Account(ctx context.Context, providerID int64) (*dom.AIAccount, error) {
	a := dom.AIAccount{ProviderID: providerID}
	var expires int64
	err := r.DB.QueryRowContext(ctx, `SELECT client_id, subject, email, access_token, refresh_token, expires_at, revoked
		FROM ai_accounts WHERE provider_id = ? AND client_id != ''`, providerID).
		Scan(&a.ClientID, &a.Subject, &a.Email, &a.AccessToken, &a.RefreshToken, &expires, &a.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	a.ExpiresAt = time.Unix(expires, 0)
	return &a, err
}

// SaveLogin replaces the login of the provider. One deleted while its user was logging in stays deleted.
func (r AIAccounts) SaveLogin(ctx context.Context, a dom.AIAccount) error {
	_, err := r.DB.ExecContext(ctx, `INSERT OR REPLACE INTO ai_accounts (provider_id, client_id, subject, email, access_token, refresh_token, expires_at)
		SELECT id, ?, ?, ?, ?, ?, ? FROM ai_providers WHERE id = ?`,
		a.ClientID, a.Subject, a.Email, a.AccessToken, a.RefreshToken, a.ExpiresAt.Unix(), a.ProviderID)
	return err
}

// Host is saved before its first use, of two made at once the first one stays.
func (r AIAccounts) Host(ctx context.Context) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80 // UUID v4
	name := fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	if _, err := r.DB.ExecContext(ctx, "INSERT OR IGNORE INTO ai_host (id, name) VALUES (1, ?)", name); err != nil {
		return "", err
	}
	err := r.DB.QueryRowContext(ctx, "SELECT name FROM ai_host WHERE id = 1").Scan(&name)
	return name, err
}

func (r AIAccounts) ClaimRefresh(ctx context.Context, a dom.AIAccount, until time.Time) (bool, error) {
	res, err := r.DB.ExecContext(ctx, "UPDATE ai_accounts SET refreshing_until = ? WHERE provider_id = ? AND refresh_token = ? AND refreshing_until < ?",
		until.Unix(), a.ProviderID, a.RefreshToken, time.Now().Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SaveRefresh changes nothing when the user has logged in anew meanwhile.
func (r AIAccounts) SaveRefresh(ctx context.Context, a dom.AIAccount, old string) error {
	_, err := r.DB.ExecContext(ctx, `UPDATE ai_accounts SET access_token = ?, refresh_token = ?,
		expires_at = ?, revoked = ?, refreshing_until = 0 WHERE provider_id = ? AND refresh_token = ?`,
		a.AccessToken, a.RefreshToken, a.ExpiresAt.Unix(), a.Revoked, a.ProviderID, old)
	return err
}
