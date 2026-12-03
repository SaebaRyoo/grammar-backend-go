package grammar

import (
	"context"
	"fmt"
	"strings"
)

// Unlimited credits are a per-account entitlement, independent of dashboard access.
func (s *Store) SetUnlimitedCredits(ctx context.Context, email string, enabled bool) error {
	result, err := s.DB.ExecContext(ctx, "UPDATE app_users SET unlimited_credits=$1 WHERE email=$2", enabled, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("请先在学习端注册该账号")
	}
	return nil
}

func (s *Store) hasUnlimitedCredits(ctx context.Context, identity Identity) (bool, error) {
	if identity.User == nil {
		return false, nil
	}
	var unlimited bool
	err := s.DB.QueryRowContext(ctx, "SELECT unlimited_credits FROM app_users WHERE id=$1", identity.User.ID).Scan(&unlimited)
	return unlimited, err
}
