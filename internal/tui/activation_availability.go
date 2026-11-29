package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
)

type ActivationAvailability struct {
	GatewayServing  bool
	ManagementReady bool
}

type ActivationAvailabilityReader interface {
	ReadActivationAvailability(context.Context) (ActivationAvailability, error)
}

type activationAvailabilityState uint8

const (
	activationAvailabilityNotLoaded activationAvailabilityState = iota
	activationAvailabilityLoading
	activationAvailabilityReady
	activationAvailabilityUnavailable
)

type activationAvailabilityFact struct {
	state           activationAvailabilityState
	gatewayServing  bool
	managementReady bool
}

type activationAvailabilityMessage struct {
	requestID    uint64
	availability ActivationAvailability
	ok           bool
}

func startActivationAvailabilityLoad(
	reader ActivationAvailabilityReader,
	requestID uint64,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	done := make(chan struct{})
	if nilInterface(reader) || requestID == 0 || timeout <= 0 {
		return func() tea.Msg {
			close(done)
			return activationAvailabilityMessage{requestID: requestID, ok: false}
		}, func() {}, done
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	return func() tea.Msg {
		defer close(done)
		defer cancel()
		availability, err := reader.ReadActivationAvailability(ctx)
		if err != nil {
			return activationAvailabilityMessage{
				requestID: requestID,
				ok:        false,
			}
		}
		return activationAvailabilityMessage{
			requestID:    requestID,
			availability: availability,
			ok:           true,
		}
	}, cancel, done
}

func (current model) updateActivationAvailability(message activationAvailabilityMessage) (tea.Model, tea.Cmd) {
	if current.activationAvailabilityRuntime != nil {
		current.activationAvailabilityRuntime.release(message.requestID)
	}
	if (current.screen != screenAccountsList && current.screen != screenAccountDetail) ||
		message.requestID != current.activationAvailabilityRequest {
		if (current.screen == screenAccountsList || current.screen == screenAccountDetail) &&
			current.activationAvailabilityPending &&
			(current.activationAvailabilityRuntime == nil || !current.activationAvailabilityRuntime.isBusy()) {
			var cmd tea.Cmd
			current, cmd = current.triggerActivationAvailabilityLoad()
			return current.normalized(), cmd
		}
		return current, nil
	}
	if message.ok {
		current.activationAvailability = activationAvailabilityFact{
			state:           activationAvailabilityReady,
			gatewayServing:  message.availability.GatewayServing,
			managementReady: message.availability.ManagementReady,
		}
	} else {
		current.activationAvailability = activationAvailabilityFact{
			state: activationAvailabilityUnavailable,
		}
	}
	if current.activationAvailabilityPending &&
		(current.activationAvailabilityRuntime == nil || !current.activationAvailabilityRuntime.isBusy()) {
		var cmd tea.Cmd
		current, cmd = current.triggerActivationAvailabilityLoad()
		return current.normalized(), cmd
	}
	return current.normalized(), nil
}
