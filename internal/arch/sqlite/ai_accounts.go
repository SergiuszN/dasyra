package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"dasyra/internal/dom"
)

// AIAccounts holds the ChatGPT logins of the providers that run on a subscription.
type AIAccounts struct{ DB *DB }

func (r AIAccounts) Account(ctx context.Context, providerID int64) (*dom.AIAccount, error) {
	a := dom.AIAccount{ProviderID: providerID}
	var expires, limitsAt int64
	var limits string
	err := r.DB.QueryRowContext(ctx, `SELECT access_token, refresh_token, account_id, email, plan, expires_at, revoked, limits, limits_at
		FROM ai_accounts WHERE provider_id = ?`, providerID).
		Scan(&a.AccessToken, &a.RefreshToken, &a.AccountID, &a.Email, &a.Plan, &expires, &a.Revoked, &limits, &limitsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.ExpiresAt = time.Unix(expires, 0)
	if limitsAt > 0 {
		a.LimitsAt = time.Unix(limitsAt, 0)
	}
	return &a, json.Unmarshal([]byte(limits), &a.Limits)
}

// SaveLogin replaces the login of the provider. One deleted while its user was logging in stays deleted.
func (r AIAccounts) SaveLogin(ctx context.Context, a dom.AIAccount) error {
	_, err := r.DB.ExecContext(ctx, `INSERT OR REPLACE INTO ai_accounts (provider_id, access_token, refresh_token, account_id, email, plan, expires_at)
		SELECT id, ?, ?, ?, ?, ?, ? FROM ai_providers WHERE id = ?`,
		a.AccessToken, a.RefreshToken, a.AccountID, a.Email, a.Plan, a.ExpiresAt.Unix(), a.ProviderID)
	return err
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
	_, err := r.DB.ExecContext(ctx, `UPDATE ai_accounts SET access_token = ?, refresh_token = ?, account_id = ?, email = ?, plan = ?,
		expires_at = ?, revoked = ?, refreshing_until = 0 WHERE provider_id = ? AND refresh_token = ?`,
		a.AccessToken, a.RefreshToken, a.AccountID, a.Email, a.Plan, a.ExpiresAt.Unix(), a.Revoked, a.ProviderID, old)
	return err
}

func (r AIAccounts) SaveLimits(ctx context.Context, providerID int64, limits []dom.AILimit) error {
	value, err := json.Marshal(limits)
	if err != nil {
		return err
	}
	_, err = r.DB.ExecContext(ctx, "UPDATE ai_accounts SET limits = ?, limits_at = ? WHERE provider_id = ?", string(value), time.Now().Unix(), providerID)
	return err
}
