package controller

import "time"

// Default values for boolean fields
const (
	// NodeOp defaults
	RebootOnSuccessDefault   = false
	CordonDefault            = false
	UncordonOnFailureDefault = false
	StopOnFailureDefault     = false

	// DrainOptions defaults
	DrainEnabledDefault            = false
	DrainForceDefault              = false
	DrainIgnoreDaemonSetsDefault   = true
	DrainDeleteEmptyDirDataDefault = false

	// Upgrade defaults
	UpgradeActiveDefault   = true
	UpgradeRecoveryDefault = false
	UpgradeForceDefault    = false
	UpgradeDebugDefault    = false
)

const (
	defaultHostMountPath = "/host"
)

const (
	// DrainTimeoutDefault is how long a drain may take when
	// DrainOptions.TimeoutSeconds is unset. It matches the value the shipped
	// NodeOp sample sets.
	DrainTimeoutDefault = 5 * time.Minute
	// drainRequeueInterval is how soon a NodeOp with a draining node is
	// reconciled again. A deleted Pod on that node wakes it sooner; this
	// interval is what retries an eviction a PodDisruptionBudget refused,
	// since budget changes are not watched. kubectl drain retries those every
	// 5 seconds too.
	drainRequeueInterval = 5 * time.Second
)

// Helper functions for handling pointer to bool fields

// getBool returns the value with default fallback for boolean fields
func getBool(ptr *bool, defaultValue bool) bool {
	if ptr == nil {
		return defaultValue
	}
	return *ptr
}

// asBool creates a pointer to a boolean value
func asBool(value bool) *bool {
	return &[]bool{value}[0]
}
