# Reminder

The framework now includes a minimal reminder worker built on PostgreSQL and the Mesa lifecycle.

## Included capabilities

- Store reminder records in PostgreSQL
- Poll due reminders in the background
- Deliver reminders through a user-supplied notifier
- Retry failed deliveries with backoff
- Recover stale processing reminders after restart
- Cancel or reschedule reminders by key

Reminder dispatch is sequential by default. Set `DispatchConcurrency` on
`mesareminder.Config` to a value greater than one to process a claimed
batch in parallel. Enable this only when the notifier supports concurrent
calls.

## Basic usage

Use your application context as `ctx` and cancel it to stop the worker.
Import `github.com/Jinchenyuan/wego/integration/postgres` as `postgres` and
`github.com/Jinchenyuan/wego/integration/reminder` as `mesareminder`. Use
`github.com/Jinchenyuan/wego/reminder` for migrations, notifiers and records.

```go
mesa, err := wego.New(
	postgres.WithDSN(dsn),
	mesareminder.WithConfig(mesareminder.Config{
		Notifier: reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
			// Send an email, push notification or webhook.
			return nil
		}),
	}),
)
if err != nil {
	panic(err)
}
defer mesa.Shutdown(context.Background())

// Run versioned migrations before starting Mesa (normally in deployment tooling).
if err := reminder.Migrate(context.Background(), postgres.MustDB(mesa)); err != nil {
	panic(err)
}

reminderSvc := mesareminder.MustGet(mesa)
_, err = reminderSvc.Create(context.Background(), reminder.CreateParams{
	Key:        "order-123-pay-deadline",
	UserID:     "42",
	Channel:    "in_app",
	Payload:    `{"title":"Payment due soon"}`,
	ScheduleAt: time.Now().Add(10 * time.Minute),
})
if err != nil {
	panic(err)
}
if err := mesa.Run(ctx); err != nil {
	panic(err)
}
```

## Querying and state errors

Call `reminder.Migrate(ctx, db)` before the worker starts. `Service.Start` never creates or alters tables.

```go
item, err := reminderSvc.GetByKey(ctx, "order-123-pay-deadline")
if errors.Is(err, reminder.ErrNotFound) {
	// handle a missing reminder
}

page, err := reminderSvc.List(ctx, reminder.ListParams{
	UserID:   "42",
	Statuses: []reminder.Status{reminder.StatusPending},
	Limit:    50,
})
nextPage, err := reminderSvc.List(ctx, reminder.ListParams{
	UserID: "42",
	Limit:  50,
	Cursor: page.NextCursor,
})

_ = item
_ = nextPage
```

`Create` returns `ErrAlreadyExists` for duplicate keys. Cancel and reschedule return `ErrNotFound` for unknown keys and `ErrStateConflict` when the current state does not allow the operation. Canceling an already canceled reminder succeeds.

## Dispatcher notifier

When reminder scenes grow, you can register handlers by `channel`, by payload `type`, or by an exact `channel + type` route.

```go
dispatcher := reminder.NewDispatcherNotifier()

_ = dispatcher.RegisterChannel("in_app", reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// generic in-app delivery
	return nil
}))

_ = dispatcher.RegisterType("payment_due", reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// shared payment_due template logic
	return nil
}))

_ = dispatcher.Register("sms", "payment_due", reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// exact route for sms + payment_due
	return nil
}))

_ = dispatcher.SetFallback(reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// last-resort handler
	return nil
}))

mesa, err := wego.New(
	postgres.WithDSN(dsn),
)
if err != nil {
	panic(err)
}

defer mesa.Shutdown(context.Background())
svc := reminder.NewService(postgres.MustDB(mesa), dispatcher)

if err := mesa.RegisterComponent(svc); err != nil {
	panic(err)
}

component, ok := mesa.GetComponent(svc.Name())
if !ok {
	panic("component not found")
}

reminderSvc := component.(*reminder.Service)

_, _ = reminderSvc.Create(ctx, reminder.CreateParams{
	Key:        "order-123-pay-deadline",
	UserID:     "42",
	Channel:    "sms",
	Payload:    `{"type":"payment_due","title":"Payment due soon"}`,
	ScheduleAt: time.Now().Add(10 * time.Minute),
})
```

The dispatcher tries these matches in order.

- exact `channel + type`
- payload `type`
- `channel`
- fallback

## Reminder integration tests

PostgreSQL-backed Reminder tests are opt-in. Each test creates and removes an isolated schema and applies the production migration.

```bash
WEGO_POSTGRES_TEST_DSN='postgres://user:password@127.0.0.1:5432/land_contract?sslmode=disable' go test -tags=integration ./reminder
```
