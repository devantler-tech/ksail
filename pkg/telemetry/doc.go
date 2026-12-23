// Package telemetry counts what KSail is used for, without recording who uses it.
//
// The contract is docs/adr/0012-product-telemetry-contract.md: what an event holds, what is never
// collected and how to turn it off. Telemetry is off until the user turns it on. [NewEvent] is the
// only way to build an event, and every value in one comes from a fixed list or is the release version.
package telemetry
