// Package logging records operator actions as structured audit events.
//
// [LogAuditEvent] marks each record with audit=true and an event type.
// It prefixes caller-supplied field names with audit_. Callers must keep
// credentials and other sensitive values out of those fields.
package logging
