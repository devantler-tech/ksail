package hetzner

import (
	"errors"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// Sentinel errors for Hetzner-specific failure modes.
var (
	// ErrResourceUnavailable indicates that Hetzner resources are temporarily unavailable.
	ErrResourceUnavailable = errors.New("hetzner resource unavailable")
	// ErrPlacementFailed indicates that server placement constraints could not be satisfied.
	ErrPlacementFailed = errors.New("hetzner placement failed")
	// ErrAllLocationsFailed indicates that server creation failed in all attempted locations.
	ErrAllLocationsFailed = errors.New("server creation failed in all locations")
	// ErrAllRetriesExhausted indicates that all retry attempts failed for a location.
	ErrAllRetriesExhausted = errors.New("all retry attempts failed")
	// ErrSnapshotBuildFailed indicates that the Talos snapshot build process failed.
	ErrSnapshotBuildFailed = errors.New("talos snapshot build failed")
	// ErrImageAndISOBothSet indicates that more than one boot-image source
	// (ImageName, ImageID, ISOID) was provided, which is invalid.
	ErrImageAndISOBothSet = errors.New(
		"ImageName, ImageID and ISOID are mutually exclusive; set exactly one",
	)
	// ErrImageOrISORequired indicates that no boot-image source (ImageName,
	// ImageID, ISOID) was provided, but exactly one is required.
	ErrImageOrISORequired = errors.New("one of ImageName, ImageID or ISOID must be provided")
	// ErrServerTypeNotFound indicates that the requested server type does not exist.
	ErrServerTypeNotFound = errors.New("server type not found")
	// ErrFirewallNotOwned indicates that a firewall with the cluster firewall's name
	// exists but is not labelled as owned by that cluster, so KSail must not change
	// its rules.
	ErrFirewallNotOwned = errors.New("firewall is not owned by this cluster")
	// ErrHostFirewallNotFound indicates that a nested API grant was requested for a host whose
	// KSail firewall does not exist.
	ErrHostFirewallNotFound = errors.New("host firewall not found")
	// ErrNoKubernetesAPIRule indicates that the host firewall has no Kubernetes API rule whose
	// sources a nested API grant could inherit.
	ErrNoKubernetesAPIRule = errors.New("host firewall has no Kubernetes API rule")
	// ErrInvalidNestedAPIGrant indicates a nested API grant request without a nested cluster
	// name or with a port outside the valid range.
	ErrInvalidNestedAPIGrant = errors.New("invalid nested API grant")
	// ErrNestedAPIGrantNotAttempted identifies a failure before any rule write.
	ErrNestedAPIGrantNotAttempted = errors.New("nested API firewall write was not attempted")
	// ErrServerTypeUnavailable indicates that the server type is not available in any configured location.
	ErrServerTypeUnavailable = errors.New("server type unavailable in all configured locations")
	// ErrNoLocationsConfigured indicates that no valid locations were provided for server creation.
	ErrNoLocationsConfigured = errors.New("no locations configured for server creation")
	// ErrFloatingIPNotOwned indicates a floating IP with the cluster's conventional name exists
	// but is not ksail-owned, so the cluster must not adopt (or ever release) it.
	ErrFloatingIPNotOwned = errors.New("floating IP exists but is not ksail-owned")
	// ErrNetworkServersAttached means removing the network would detach surviving servers.
	ErrNetworkServersAttached = errors.New("servers still attached")
)

// errorCodeUnavailable is the code Hetzner sends with "service temporarily unavailable".
// The Hetzner client has no constant for it.
const errorCodeUnavailable hcloud.ErrorCode = "unavailable"

// retryableErrorCodes are Hetzner API error codes that warrant a retry.
// These represent transient conditions that may resolve on subsequent attempts.
//
//nolint:gochecknoglobals // Package-level constant for error code classification
var retryableErrorCodes = []hcloud.ErrorCode{
	hcloud.ErrorCodeResourceUnavailable, // Resource currently unavailable
	hcloud.ErrorCodeConflict,            // Resource changed during request
	hcloud.ErrorCodeTimeout,             // Request timed out
	hcloud.ErrorCodeRateLimitExceeded,   // Rate limit hit
	hcloud.ErrorCodeServiceError,        // Generic service error
	hcloud.ErrorCodeServerError,         // API backend/server error
	hcloud.ErrorCodeMaintenance,         // Service under maintenance
	hcloud.ErrorCodeRobotUnavailable,    // Robot service unavailable
	hcloud.ErrorCodeLocked,              // Resource locked by another action
}

// IsRetryableHetznerError returns true if the error is a transient Hetzner API error
// that may succeed on retry.
func IsRetryableHetznerError(err error) bool {
	if err == nil {
		return false
	}

	return hcloud.IsError(err, retryableErrorCodes...)
}

// isRetryableListError also retries an unavailable service and a rejected token. Hetzner can
// briefly reject a token that is valid. Both stay out of retryableErrorCodes because creating a
// server uses those codes, and repeating a create can ask for a second server. Repeating a list
// changes nothing, and a token that really is invalid still fails once the retries run out.
func isRetryableListError(err error) bool {
	return IsRetryableHetznerError(err) ||
		hcloud.IsError(err, errorCodeUnavailable, hcloud.ErrorCodeUnauthorized)
}

// IsPlacementError returns true if the error is a Hetzner placement error,
// indicating that server placement constraints (e.g., spread placement group)
// could not be satisfied in the requested location.
func IsPlacementError(err error) bool {
	if err == nil {
		return false
	}

	// Check for explicit placement error code
	if hcloud.IsError(err, hcloud.ErrorCodePlacementError) {
		return true
	}

	// Also check for resource_unavailable during placement (the observed CI error).
	// The error message pattern: "error during placement (resource_unavailable, ...)"
	// indicates this is a placement-related resource constraint.
	if apiErr, ok := errors.AsType[hcloud.Error](err); ok {
		if apiErr.Code == hcloud.ErrorCodeResourceUnavailable {
			// Resource unavailable can be placement-related when creating servers
			// with placement group constraints.
			return true
		}
	}

	return false
}

// IsResourceLimitError returns true if the error indicates a permanent resource limit
// that won't resolve with retries (e.g., quota exceeded, invalid configuration).
func IsResourceLimitError(err error) bool {
	if err == nil {
		return false
	}

	return hcloud.IsError(err,
		hcloud.ErrorCodeResourceLimitExceeded,
		hcloud.ErrorCodeInvalidInput,
		hcloud.ErrorCodeForbidden,
		hcloud.ErrorCodeUnauthorized,
	)
}
