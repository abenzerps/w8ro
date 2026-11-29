package app

import "time"

// ExecutionRecoveryClass is a closed policy input; provider strings never cross
// this boundary. Zero means that no same-candidate recovery is authorized.
type ExecutionRecoveryClass uint8

const (
	ExecutionRecoveryNone ExecutionRecoveryClass = iota
	ExecutionRecoveryTransient
	ExecutionRecoveryCapacity
	ExecutionRecoveryAuthRefresh
)

func NewRecoverableExecutionFailure(class ExecutionRecoveryClass, delay *time.Duration, now time.Time) (ExecutionFailure, error) {
	fact := ExecutionFailureDefinitivePreExecutionUnavailable
	if class == ExecutionRecoveryAuthRefresh {
		fact = ExecutionFailureDefinitiveAuthRejection
	}
	failure := executionFailure(fact)
	failure.recovery = class
	if delay != nil {
		failure.retryDelay, failure.retryDelayPresent = *delay, true
		failure.retryAt = now.Add(*delay).UTC()
		if now.IsZero() {
			return ExecutionFailure{}, executionError("execution_failure_invalid")
		}
	}
	if class == ExecutionRecoveryNone || failure.Validate() != nil {
		return ExecutionFailure{}, executionError("execution_failure_invalid")
	}
	return failure, nil
}

func (failure ExecutionFailure) RecoveryClass() ExecutionRecoveryClass { return failure.recovery }
func (failure ExecutionFailure) RecoveryDelay() (time.Duration, bool) {
	return failure.retryDelay, failure.retryDelayPresent
}
func (failure ExecutionFailure) CapacityRetryAt() (time.Time, bool) {
	return failure.retryAt, failure.Validate() == nil && failure.recovery == ExecutionRecoveryCapacity && failure.retryDelayPresent
}

func (failure ExecutionFailure) validateRecovery() error {
	switch failure.recovery {
	case ExecutionRecoveryNone:
	case ExecutionRecoveryTransient, ExecutionRecoveryCapacity:
		if !failure.present || failure.fact != ExecutionFailureDefinitivePreExecutionUnavailable {
			return executionError("execution_failure_invalid")
		}
	case ExecutionRecoveryAuthRefresh:
		if !failure.present || failure.fact != ExecutionFailureDefinitiveAuthRejection {
			return executionError("execution_failure_invalid")
		}
	default:
		return executionError("execution_failure_invalid")
	}
	if failure.retryDelayPresent {
		if failure.recovery != ExecutionRecoveryCapacity || failure.retryDelay < 0 || failure.retryDelay > 24*time.Hour || failure.retryAt.IsZero() || failure.retryAt.Location() != time.UTC {
			return executionError("execution_failure_invalid")
		}
	} else if failure.retryDelay != 0 || !failure.retryAt.IsZero() {
		return executionError("execution_failure_invalid")
	}
	return nil
}
