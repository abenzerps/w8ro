package app

import (
	"context"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

// ScheduleModelEntitlementRefresh joins the existing bounded coordinator jobs.
// An account consumes at most one event refresh per hour, including failed jobs.
// It never waits for provider I/O or allocates a waiter on a coalesced job.
func (c *CatalogCoordinator) ScheduleModelEntitlementRefresh(ctx context.Context, accountID accounts.AccountID) error {
	if c == nil || ctx == nil || accountID.Validate() != nil {
		return ErrCatalogCoordinatorInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := c.options.Clock().Round(0).UTC()
	if now.IsZero() {
		return ErrCatalogCoordinatorInvalid
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrCatalogCoordinatorClosed
	}
	c.pruneExpiredEntitlementRefreshLocked(now)
	if until, exists := c.entitlementRefresh[accountID]; exists && now.Before(until) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	initial, err := c.catalogRepo.Load(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrCatalogCoordinatorClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.pruneExpiredEntitlementRefreshLocked(now)
	if until, exists := c.entitlementRefresh[accountID]; exists && now.Before(until) {
		return nil
	}
	if _, exists := c.catalogJobs[accountID]; !exists {
		if !c.canAdmitJobLocked(accountID) {
			return ErrCatalogCoordinatorCapacityExceeded
		}
		c.startCatalogJobLocked(accountID, initial, 0)
	}
	c.entitlementRefresh[accountID] = now.Add(time.Hour)
	return nil
}

func (c *CatalogCoordinator) pruneExpiredEntitlementRefreshLocked(now time.Time) {
	for id, until := range c.entitlementRefresh {
		if !now.Before(until) {
			delete(c.entitlementRefresh, id)
		}
	}
}
