# Service manager

`service-manager` is the framework's in-process supervisor. It owns factory
registration, service construction, dependency ordering, readiness gates,
retry/failure policy, service-scoped logging, and ordered shutdown. `App` owns
the process-level lifecycle around it; `pkg/runner` owns signals and the outer
deadline. See [the architecture overview](../../../docs/architecture.md) for
how those pieces connect.

## Public contract

The required `Service` contract is deliberately small:

```go
type Service interface {
	Name() string
	Run(ctx context.Context) error
	Stop(ctx context.Context) error
}
```

Return the package's `ServiceName` constant from `Name`. The generated
registration and `SERVICES_ENABLED` filtering key services by `ServiceName`;
the run map, dependency resolution and the service log scope use `Name()`. If
the two differ, filtering and dependencies refer to different names. Keep the
name stable, because deployment configuration refers to it through
`SERVICES_ENABLED`.

`Run` is called in a managed goroutine. It must return when `ctx.Done()` is
closed. A clean return is logged as a clean service exit; a non-nil error goes
through retry/failure handling. A panic is recovered and represented as
`ErrServicePanic` so it cannot tear down the process without context.

`Stop` is called after the manager cancels that service's start group's run context. It should close
resources, not start unbounded work. Its context is never already cancelled:
when `Run` stops the services itself, after a service failure or a cancelled
parent context, it passes a copy of its context without the cancellation, and
`stopServiceWithTimeout` bounds each `Stop` with the stop timeout.
The manager logs a `Stop` error but has no return path for it; report only
useful errors there and make cleanup idempotent.

## Registration is factories, not instances

`Register(name, factory)` stores a `ServiceFactory`. It does not construct a
service. `Run` constructs all selected factories; `Commands` constructs only
the service named by the invoked command. That is why constructors should own
configuration parsing and client setup, while package initialization should
remain side-effect free.

`RegisterWithoutCommands(name, factory)` is `Register` for a service that does
not implement `Commander`; its root command is hidden from `--help`.

Generated `internal/pkg/services/services.gen.go` calls `Register` for each
discovered `Commander` and `RegisterWithoutCommands` for the others. It is generation output, not a hand-maintained registry.
Use `make service-registration` after modifying services.

## Startup graph

`resolveOrder` builds a directed graph from `Dependent.Dependencies()` and
topologically sorts it into groups. Every service in a group starts
concurrently; group N+1 starts only after group N has been launched and its
ready-notifying services have become ready.

```
database ─┐
cache ────┴─ group 0 (concurrent)
    │
api ──────── group 1
    │
worker ───── group 2
```

The key distinction:

- a `Dependent` relationship orders *launch*;
- `ReadyNotifier` controls when dependents may advance beyond that group.

Without `ReadyNotifier`, launch is treated as readiness. If `api` needs a
database that is accepting connections, not merely a goroutine that has been
scheduled, have `database.Ready()` return a channel and close it after the
connection is established.

Missing dependency names are treated as external to this process: the manager
logs a warning and skips that edge. Cycles among registered services return
`ErrCyclicDependency`; zero selected services return `ErrNoEnabledServices`.

## Failure policy

`Retryable` supplies an attempt budget and delay. The manager calls `Run` once
plus `MaxRetries()` additional times; it exits a delay early when the context
is cancelled. A non-positive delay retries immediately.

After the retry budget is exhausted:

- an `AllowedFailure` whose `IsAllowedFailure()` returns true is logged and
  allowed to disappear;
- every other failure is sent as the terminal error for the process.

Only the first terminal failure is delivered. Concurrent later failures are
logged rather than blocking on the already-full error channel, because the
first failure is already causing application shutdown. This is an intentional
anti-deadlock semantic, not lost success information.

The first terminal failure also closes a failure signal that the startup
sequence selects on. A failure while a group is still waiting for `Ready()`
ends that wait, no later group is started, and `Run` returns the error. A
service whose `Run` returned for good (allowed failure or clean exit) before
signaling ready is logged and no longer waited on, so it cannot block startup
either.

## Context and logging conventions

The manager scopes every service run, command, registration log, and stop path
with `ctxscope.Attr("service", service.Name())`. Services should keep deriving
from the passed context rather than replacing it with `context.Background()`.
That preserves cancellation plus the process-wide `binary`/`commit` fields set
by `cmd/main.go`.

Use `Add` for straightforward registration in tests and `AddContext` when the
registration log needs a caller-provided scope. Both overwrite a prior service
with the same name in the in-memory service map; registering duplicate names is
therefore a bug in the caller, not a supported way to run two instances.

## Stop behavior

A `Stop` that arrives before `Run` has stored its cancel function, for example
while the factories are still running, is remembered. `Run` then returns
without starting any group. A manager that has been stopped does not run again.

A run context cancelled while a group waits for readiness also ends startup:
the groups after it are not launched.

Each start group runs under its own context, which does not follow the manager's run context. `Stop` ends the manager's run context, which ends startup, then walks the start groups in reverse order. For each group it cancels the group's context, calls every service's `Stop` concurrently, and waits for the group's `Run` calls to return before it moves to the preceding group. A dependency's `Run` therefore keeps running until every service that depends on it has finished. The local per-service timeout is 30 seconds, for each `Stop` and for each group's `Run` calls.

In the normal application path, the runner supplies a shorter whole-process
deadline (10 seconds by default), so services must respect the passed context
promptly. The runner can return on its outer deadline even if a broken `Stop`
implementation ignores cancellation; do not rely on the manager's timer as a
way to make non-cooperative cleanup safe.

## Testing this package

Tests need singleton isolation. Start each independent scenario by resetting
the manager and avoid the generated global registration unless that behavior is
the subject under test:

```go
servicemanager.ResetInstance()
manager := servicemanager.GetInstance()
manager.ClearServices()
manager.Add(fakeService)
```

Use controlled channels for readiness, attempts, and stop observation. Cover
both ordering and the absence of readiness: they are different guarantees.
Run the suite through `make test`; the framework test workflow uses Docker and
the race detector. See [development](../../../docs/development.md) for the
full test/coverage contract.
