/*
** Karpenter Provider OCI
**
** Copyright (c) 2026 Oracle and/or its affiliates.
** Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl/
 */

package instance

import (
	"errors"

	"github.com/oracle/karpenter-provider-oci/pkg/oci"
)

type NoCapacityError struct {
}

func (e NoCapacityError) Error() string {
	return "No Capacity"
}

func IsNoCapacityError(err error) bool {
	if err == nil {
		return false
	}

	if _, ok := err.(NoCapacityError); ok {
		return true
	}

	return oci.IsOutOfHostCapacity(err)
}

// CapacityReservationFullError is returned by LaunchInstance when OCI rejects the launch because
// the requested capacity reservation has no free slot left.
type CapacityReservationFullError struct {
	Err error
}

func (e CapacityReservationFullError) Error() string {
	return "capacity reservation full: " + e.Err.Error()
}

func (e CapacityReservationFullError) Unwrap() error {
	return e.Err
}

// IsCapacityReservationFullError returns true when the launch failed because the requested capacity
// reservation has no free slot left.
func IsCapacityReservationFullError(err error) bool {
	var reservationFullErr CapacityReservationFullError
	return errors.As(err, &reservationFullErr) || oci.IsCapacityReservationFull(err)
}

// IsSkippableLaunchError returns true for launch failures that should be skipped
// in favor of trying another shape/offering. Host-capacity exhaustion is always
// skippable, and so is a full capacity reservation. Service-limit and compartment-quota exhaustion are skippable only
// when unavailable-offering fallback for service limits is enabled.
func IsSkippableLaunchError(err error, enableServiceLimitFallback bool) bool {
	if IsNoCapacityError(err) || IsCapacityReservationFullError(err) {
		return true
	}
	return enableServiceLimitFallback && oci.IsServiceLimitExceeded(err)
}
