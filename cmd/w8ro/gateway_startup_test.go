package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type gatewayStartupSchedulerFake struct {
	order        []string
	times        []time.Time
	catalogError error
	quotaError   error
}

func (fake *gatewayStartupSchedulerFake) ScheduleStartupRefresh(
	_ context.Context,
	now time.Time,
) ([]accounts.AccountID, error) {
	fake.order = append(fake.order, "catalog")
	fake.times = append(fake.times, now)
	return nil, fake.catalogError
}

func (fake *gatewayStartupSchedulerFake) ScheduleStartupQuotaRefresh(
	_ context.Context,
	now time.Time,
) ([]accounts.AccountID, error) {
	fake.order = append(fake.order, "quota")
	fake.times = append(fake.times, now)
	return nil, fake.quotaError
}

func TestGatewayStartupSchedulingUsesCatalogThenQuotaWithOneClock(t *testing.T) {
	now := time.Date(2026, 7, 27, 10, 0, 0, 123, time.UTC)
	fake := &gatewayStartupSchedulerFake{}
	if err := scheduleGatewayStartup(context.Background(), fake, now); err != nil {
		t.Fatal(err)
	}
	if len(fake.order) != 2 ||
		fake.order[0] != "catalog" ||
		fake.order[1] != "quota" {
		t.Fatalf("startup schedule order = %v", fake.order)
	}
	if len(fake.times) != 2 ||
		!fake.times[0].Equal(now) ||
		!fake.times[1].Equal(now) {
		t.Fatalf("startup schedule clocks = %v", fake.times)
	}
}

func TestGatewayStartupSchedulingFailsClosed(t *testing.T) {
	privateFailure := errors.New("SENTINEL_PRIVATE_SCHEDULE_FAILURE")
	for _, test := range []struct {
		name         string
		catalogError error
		quotaError   error
		wantOrder    []string
	}{
		{
			name:         "catalog",
			catalogError: privateFailure,
			wantOrder:    []string{"catalog"},
		},
		{
			name:       "quota",
			quotaError: privateFailure,
			wantOrder:  []string{"catalog", "quota"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &gatewayStartupSchedulerFake{
				catalogError: test.catalogError,
				quotaError:   test.quotaError,
			}
			err := scheduleGatewayStartup(
				context.Background(),
				fake,
				time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC),
			)
			if !errors.Is(err, errGatewayComposition) ||
				err.Error() != errGatewayComposition.Error() {
				t.Fatalf("schedule error = %v", err)
			}
			if len(fake.order) != len(test.wantOrder) {
				t.Fatalf("schedule order = %v", fake.order)
			}
			for index := range test.wantOrder {
				if fake.order[index] != test.wantOrder[index] {
					t.Fatalf("schedule order = %v", fake.order)
				}
			}
		})
	}
}
