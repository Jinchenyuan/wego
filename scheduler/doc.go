// Package scheduler defines one-shot tasks and storage contracts for Wego
// Scheduler. A producer can schedule tasks without registering handlers.
// Services borrow application-owned stores. Start enables background
// execution with bounded concurrency, lease renewal and automatic retries.
// Execution is at least once. Handlers must tolerate repeated calls.
package scheduler
