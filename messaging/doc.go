// Package messaging defines the Wego Messaging contracts, publishes messages
// through a caller-supplied Stream and runs bounded subscription workers.
//
// Use stream/memory for in-process delivery. Register handlers with
// Service.Subscribe, then call Service.Start before publishing. Service.Stop
// drains accepted work. For manual delivery, open a consumer directly with
// Stream.Subscribe and call Consumer.Receive.
package messaging
