package token

import (
	"context"
	"errors"
	"time"

	"codex-gateway/internal/store"
)

type AutoRefreshKind string

const (
	AutoRefreshRefreshed      AutoRefreshKind = "refreshed"
	AutoRefreshFailed         AutoRefreshKind = "failed"
	AutoRefreshReauthRequired AutoRefreshKind = "reauth_required"
)

type AutoRefreshEvent struct {
	Kind      AutoRefreshKind
	Email     string
	ExpiresAt time.Time
	RetryIn   time.Duration
	Err       error
}

func (m *Manager) RunAutoRefresh(ctx context.Context) {
	var retryDelay time.Duration
	var reauthLogged bool
	var lastFailureNotify time.Time
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-m.wakeup:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		wait := m.autoRefreshStep(ctx, &retryDelay, &reauthLogged, &lastFailureNotify)
		if ctx.Err() != nil {
			return
		}
		timer.Reset(wait)
	}
}

func (m *Manager) autoRefreshStep(ctx context.Context, retryDelay *time.Duration, reauthLogged *bool, lastFailureNotify *time.Time) time.Duration {
	if ctx.Err() != nil {
		return 0
	}
	checkInterval := m.checkInterval()

	acc, err := m.current(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		delay := m.nextRetryDelay(*retryDelay)
		*retryDelay = delay
		m.logger().Warn("codex token check failed", "err", err, "retry_in", delay.Round(time.Second))
		return delay
	}
	if acc == nil || acc.RefreshToken == "" {
		*retryDelay = 0
		*reauthLogged = false
		*lastFailureNotify = time.Time{}
		return checkInterval
	}
	if acc.Status == store.OAuthReauth {
		*retryDelay = 0
		return checkInterval
	}

	now := m.now()
	dueAt := m.nextRefreshAt(acc, now)
	if dueAt.After(now) {
		*retryDelay = 0
		*reauthLogged = false
		*lastFailureNotify = time.Time{}
		if m.hasUnsaved() {
			return m.retryInitial()
		}
		return clampWait(dueAt.Sub(now), checkInterval)
	}

	refreshedAcc, refreshed, err := m.refreshProactive(ctx)
	if err != nil {
		if errors.Is(err, ErrReauth) {
			*retryDelay = 0
			if !*reauthLogged {
				*reauthLogged = true
				*lastFailureNotify = time.Time{}
				m.logger().Error("codex token auto-refresh stopped; re-login required")
				m.emit(ctx, AutoRefreshEvent{
					Kind:      AutoRefreshReauthRequired,
					Email:     acc.Email,
					ExpiresAt: acc.ExpiresAt,
					Err:       err,
				})
			}
			return checkInterval
		}
		delay := m.nextRetryDelay(*retryDelay)
		*retryDelay = delay
		wait := delay
		if remaining := acc.ExpiresAt.Sub(m.now()); remaining > 0 {
			if half := remaining / 2; half < wait {
				wait = half
			}
			if wait < m.retryInitial() {
				wait = m.retryInitial()
			}
		}
		m.logger().Warn("codex token auto-refresh failed", "err", err, "retry_in", wait.Round(time.Second))
		m.emitFailure(ctx, lastFailureNotify, AutoRefreshEvent{
			Kind:      AutoRefreshFailed,
			Email:     acc.Email,
			ExpiresAt: acc.ExpiresAt,
			RetryIn:   wait,
			Err:       err,
		})
		return wait
	}

	if refreshedAcc == nil || refreshedAcc.Status == store.OAuthReauth {
		*retryDelay = 0
		if refreshedAcc == nil {
			*reauthLogged = false
			*lastFailureNotify = time.Time{}
		}
		return checkInterval
	}
	if refreshed {
		if m.hasUnsaved() {
			m.logger().Warn("codex token refreshed but store save failed; retrying")
			m.emitFailure(ctx, lastFailureNotify, AutoRefreshEvent{
				Kind:      AutoRefreshFailed,
				Email:     refreshedAcc.Email,
				ExpiresAt: refreshedAcc.ExpiresAt,
				RetryIn:   m.retryInitial(),
				Err:       errors.New("store save failed"),
			})
			return m.retryInitial()
		}
		*lastFailureNotify = time.Time{}
		m.logger().Info("codex token refreshed automatically", "expires_at", refreshedAcc.ExpiresAt.UTC().Format(time.RFC3339))
		m.emit(ctx, AutoRefreshEvent{
			Kind:      AutoRefreshRefreshed,
			Email:     refreshedAcc.Email,
			ExpiresAt: refreshedAcc.ExpiresAt,
		})
	}

	now = m.now()
	nextDue := m.nextRefreshAt(refreshedAcc, now)
	if !nextDue.After(now) {
		delay := m.nextRetryDelay(*retryDelay)
		*retryDelay = delay
		return delay
	}
	*retryDelay = 0
	*reauthLogged = false
	return clampWait(nextDue.Sub(now), checkInterval)
}

func (m *Manager) emit(ctx context.Context, event AutoRefreshEvent) {
	if m.OnAutoRefresh == nil || ctx.Err() != nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	m.OnAutoRefresh(notifyCtx, event)
}

func (m *Manager) emitFailure(ctx context.Context, lastFailureNotify *time.Time, event AutoRefreshEvent) {
	now := m.now()
	if !lastFailureNotify.IsZero() && now.Sub(*lastFailureNotify) < m.notifyCooldown() {
		return
	}
	*lastFailureNotify = now
	m.emit(ctx, event)
}

func (m *Manager) refreshProactive(ctx context.Context) (*store.OAuthAccount, bool, error) {
	return m.refresh(ctx, refreshOptions{
		due:           m.isAutoRefreshDue,
		ignoreMissing: true,
	})
}

func (m *Manager) isAutoRefreshDue(acc *store.OAuthAccount, now time.Time) bool {
	return !m.nextRefreshAt(acc, now).After(now)
}

func (m *Manager) NextAutoRefresh(acc *store.OAuthAccount) time.Time {
	if acc == nil || acc.Status != store.OAuthActive || acc.RefreshToken == "" {
		return time.Time{}
	}
	return m.nextRefreshAt(acc, m.now())
}

func (m *Manager) nextRefreshAt(acc *store.OAuthAccount, now time.Time) time.Time {
	if !now.Before(acc.ExpiresAt) {
		return now
	}
	lead := m.lead()
	var dueAt time.Time
	if !acc.UpdatedAt.IsZero() && acc.ExpiresAt.After(acc.UpdatedAt) {
		ttl := acc.ExpiresAt.Sub(acc.UpdatedAt)
		if maxLead := ttl / 3; lead > maxLead {
			lead = maxLead
		}
		dueAt = acc.ExpiresAt.Add(-lead)
	} else {
		dueAt = acc.ExpiresAt.Add(-RefreshSkew)
	}
	if interval := m.interval(); interval > 0 && !acc.UpdatedAt.IsZero() {
		if periodic := acc.UpdatedAt.Add(interval); periodic.Before(dueAt) {
			dueAt = periodic
		}
	}
	return dueAt
}

func (m *Manager) nextRetryDelay(prev time.Duration) time.Duration {
	initial := m.retryInitial()
	maxDelay := m.retryMax()
	if prev <= 0 {
		return initial
	}
	next := prev * 2
	if next > maxDelay {
		return maxDelay
	}
	return next
}

func (m *Manager) lead() time.Duration {
	if m.autoLead > 0 {
		return m.autoLead
	}
	return AutoRefreshLead
}

func (m *Manager) interval() time.Duration {
	if m.autoInterval > 0 {
		return m.autoInterval
	}
	return AutoRefreshInterval
}

func (m *Manager) checkInterval() time.Duration {
	if m.autoCheck > 0 {
		return m.autoCheck
	}
	return AutoRefreshCheckInterval
}

func (m *Manager) retryInitial() time.Duration {
	if m.autoRetryInitial > 0 {
		return m.autoRetryInitial
	}
	return AutoRefreshRetryInitial
}

func (m *Manager) retryMax() time.Duration {
	if m.autoRetryMax > 0 {
		return m.autoRetryMax
	}
	return AutoRefreshRetryMax
}

func (m *Manager) notifyCooldown() time.Duration {
	if m.autoNotifyCooldown > 0 {
		return m.autoNotifyCooldown
	}
	return AutoRefreshNotifyCooldown
}

func clampWait(wait, maxWait time.Duration) time.Duration {
	if wait > maxWait {
		return maxWait
	}
	return wait
}
