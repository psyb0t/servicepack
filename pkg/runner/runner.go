package runner

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/psyb0t/ctxerrors"
	"github.com/psyb0t/ctxscope"
	"github.com/psyb0t/gonfiguration"
)

var (
	ErrShutdownTimeout = errors.New("shutdown timeout")
	// ErrInvalidShutdownTimeout is returned when RUNNER_SHUTDOWNTIMEOUT is
	// not a positive duration.
	ErrInvalidShutdownTimeout = errors.New(
		"RUNNER_SHUTDOWNTIMEOUT must be a positive duration",
	)
)

type Runnable interface {
	Run(ctx context.Context) error
	Stop(ctx context.Context) error
}

type config struct {
	ShutdownTimeout time.Duration `default:"10s" env:"RUNNER_SHUTDOWNTIMEOUT"`
}

func Run(runnable Runnable) error {
	return RunContext(context.Background(), runnable)
}

// RunContext runs a lifecycle with ctx as the application context's parent.
func RunContext(ctx context.Context, runnable Runnable) error {
	cfg, err := getConfig()
	if err != nil {
		return ctxerrors.Wrap(err, "get runner config")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r := &appRunner{
		runnable:        runnable,
		shutdownTimeout: cfg.ShutdownTimeout,
	}

	return r.run(ctx)
}

type appRunner struct {
	runnable        Runnable
	shutdownTimeout time.Duration
}

func getConfig() (*config, error) {
	cfg := &config{}

	if err := gonfiguration.Parse(cfg); err != nil {
		return nil, ctxerrors.Wrap(
			err, "failed to parse runner config",
		)
	}

	// A zero or negative timeout makes the shutdown context expired from the
	// start, so every shutdown would end in ErrShutdownTimeout.
	if cfg.ShutdownTimeout <= 0 {
		return nil, ctxerrors.Wrapf(
			ErrInvalidShutdownTimeout, "got %s", cfg.ShutdownTimeout,
		)
	}

	return cfg, nil
}

func (r *appRunner) run(ctx context.Context) error {
	sigCh := r.setupSignalHandling()
	defer signal.Stop(sigCh)

	return r.runWithSignals(ctx, sigCh)
}

// runWithSignals is run with the signal channel supplied, so a test can
// deliver a signal without sending one to the test process.
func (r *appRunner) runWithSignals(
	ctx context.Context,
	sigCh chan os.Signal,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 1)

	var wg sync.WaitGroup

	wg.Add(1)

	go r.runApp(ctx, &wg, errCh)

	shutdownErr := r.waitForShutdown(ctx, sigCh, errCh)

	// Tell Run to return before the runner waits for it. Stop gets a copy of
	// ctx without this cancellation.
	cancel()

	return r.gracefulShutdown(
		ctx, &wg, errCh, shutdownErr,
	)
}

func (r *appRunner) setupSignalHandling() chan os.Signal {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(
		sigCh,
		os.Interrupt,
		syscall.SIGTERM,
		syscall.SIGINT,
	)

	return sigCh
}

func (r *appRunner) runApp(
	ctx context.Context,
	wg *sync.WaitGroup,
	errCh chan error,
) {
	defer wg.Done()
	defer close(errCh)

	ctxscope.GetLogger(ctx).Info("starting application")

	errCh <- r.runnable.Run(ctx)
}

func (r *appRunner) waitForShutdown(
	ctx context.Context,
	sigCh chan os.Signal,
	errCh chan error,
) error {
	select {
	case <-ctx.Done():
		ctxscope.GetLogger(ctx).Debug("runner context cancelled")

		return nil
	case sig := <-sigCh:
		ctxscope.GetLogger(ctx).Info("received signal",
			"signal", sig.String(),
		)

		return nil
	case err := <-errCh:
		// The wrap stays inside the non-nil branch: ctxerrors logs an ERROR of
		// its own when handed a nil, so wrapping unconditionally would emit a
		// bogus "Trying to wrap a nil error" line on every clean shutdown that
		// arrives through this channel.
		if err != nil {
			ctxscope.GetLogger(ctx).Error("application error",
				"err", err,
			)

			return ctxerrors.Wrap(err, "run application")
		}

		return nil
	}
}

// gracefulShutdown stops the application and waits for both Stop and Run to
// return. It reports every error that happened: the one that started the
// shutdown, a Stop failure, and a Run failure that came after shutdown began.
// A failure is never dropped because the other call finished first.
func (r *appRunner) gracefulShutdown(
	ctx context.Context,
	wg *sync.WaitGroup,
	errCh <-chan error,
	shutdownErr error,
) error {
	ctxscope.GetLogger(ctx).Info("initiating graceful shutdown")

	shutdownCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), r.shutdownTimeout,
	)
	defer cancel()

	// The send always happens, nil included, before the WaitGroup is
	// released, so the result is there to read once doneCh closes.
	stopErrCh := make(chan error, 1)

	wg.Go(func() {
		stopErrCh <- r.runnable.Stop(shutdownCtx)
	})

	doneCh := make(chan struct{})

	go func() {
		wg.Wait()
		close(doneCh)
	}()

	select {
	case <-doneCh:
		ctxscope.GetLogger(ctx).Info("shutdown completed")
	case <-shutdownCtx.Done():
		// shutdownCtx is a timeout context and nothing else cancels it
		// before this function returns, so Done means the deadline passed.
		ctxscope.GetLogger(ctx).Error("shutdown timeout exceeded")

		return errors.Join(
			shutdownErr,
			ErrShutdownTimeout,
			wrapStopError(readyError(stopErrCh)),
		)
	}

	// waitForShutdown already read Run's result when Run ended the app. When
	// a signal or the context did, the result is still in errCh.
	var runErr error
	if shutdownErr == nil {
		runErr = <-errCh
	}

	if runErr != nil {
		ctxscope.GetLogger(ctx).Error("application error during shutdown",
			"err", runErr,
		)

		runErr = ctxerrors.Wrap(runErr, "run application")
	}

	return errors.Join(shutdownErr, runErr, wrapStopError(<-stopErrCh))
}

// readyError returns the error already sent on ch, or nil when nothing has
// been sent yet.
func readyError(ch <-chan error) error {
	select {
	case err := <-ch:
		return err
	default:
		return nil
	}
}

func wrapStopError(err error) error {
	if err == nil {
		return nil
	}

	return ctxerrors.Wrap(err, "stop application")
}
