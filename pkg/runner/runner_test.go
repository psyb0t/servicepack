package runner

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errTest  = errors.New("test error")
	errFlush = errors.New("flush failed")
)

type mockRunnable struct {
	runFunc  func(ctx context.Context) error
	stopFunc func(ctx context.Context) error
}

func (m *mockRunnable) Run(ctx context.Context) error {
	if m.runFunc != nil {
		return m.runFunc(ctx)
	}

	<-ctx.Done()

	return nil
}

func (m *mockRunnable) Stop(ctx context.Context) error {
	if m.stopFunc != nil {
		return m.stopFunc(ctx)
	}

	return nil
}

func TestRun_AppError(t *testing.T) {
	r := &mockRunnable{
		runFunc: func(_ context.Context) error {
			return errTest
		},
	}

	err := Run(r)
	assert.Error(t, err)
}

func TestRun_CleanExit(t *testing.T) {
	r := &mockRunnable{
		runFunc: func(_ context.Context) error {
			return nil
		},
	}

	err := Run(r)
	assert.NoError(t, err)
}

func TestGetConfig(t *testing.T) {
	cfg, err := getConfig()
	require.NoError(t, err)
	assert.Equal(
		t, 10*time.Second, cfg.ShutdownTimeout,
	)
}

func TestGetConfig_Custom(t *testing.T) {
	t.Setenv("RUNNER_SHUTDOWNTIMEOUT", "5s")

	cfg, err := getConfig()
	require.NoError(t, err)

	expected := 5 * time.Second
	assert.Equal(t, expected, cfg.ShutdownTimeout)
}

func TestWaitForShutdown_Signal(t *testing.T) {
	r := &appRunner{}

	sigCh := make(chan os.Signal, 1)
	errCh := make(chan error, 1)

	sigCh <- syscall.SIGTERM

	err := r.waitForShutdown(context.Background(), sigCh, errCh)
	assert.NoError(t, err)
}

func TestWaitForShutdown_Error(t *testing.T) {
	r := &appRunner{}

	sigCh := make(chan os.Signal, 1)
	errCh := make(chan error, 1)

	errCh <- errTest

	err := r.waitForShutdown(context.Background(), sigCh, errCh)
	assert.ErrorIs(t, err, errTest)
}

func TestWaitForShutdown_NilError(t *testing.T) {
	r := &appRunner{}

	sigCh := make(chan os.Signal, 1)
	errCh := make(chan error, 1)

	errCh <- nil

	err := r.waitForShutdown(context.Background(), sigCh, errCh)
	assert.NoError(t, err)
}

// stopRaceAttempts repeats a run whose two outcomes race, so an ordering
// that drops one of them shows up on nearly every test run.
const stopRaceAttempts = 50

func TestRun_StopErrorIsReportedWhenRunAlreadyReturned(t *testing.T) {
	for attempt := range stopRaceAttempts {
		r := &mockRunnable{
			runFunc: func(context.Context) error {
				return nil
			},
			stopFunc: func(context.Context) error {
				return errTest
			},
		}

		err := Run(r)
		require.ErrorIs(t, err, errTest, "attempt %d", attempt)
	}
}

func TestRun_RunErrorDuringShutdownIsReported(t *testing.T) {
	testCases := []struct {
		name    string
		stopErr error
	}{
		{name: "stop succeeds"},
		{name: "stop also fails", stopErr: errTest},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			r := &mockRunnable{
				runFunc: func(ctx context.Context) error {
					<-ctx.Done()

					return errFlush
				},
				stopFunc: func(context.Context) error {
					return tc.stopErr
				},
			}

			cancel()

			err := RunContext(ctx, r)
			require.ErrorIs(t, err, errFlush,
				"a Run error after shutdown began is not lost")

			if tc.stopErr != nil {
				assert.ErrorIs(t, err, tc.stopErr)
			}
		})
	}
}

func TestRun_CleanShutdownAfterCancelReportsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, RunContext(ctx, &mockRunnable{}))
}

func TestWaitForShutdown_ContextCancelled(t *testing.T) {
	r := &appRunner{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := r.waitForShutdown(ctx, make(chan os.Signal), make(chan error))
	assert.NoError(t, err)
}

func TestGetConfig_RejectsNonPositiveTimeout(t *testing.T) {
	for _, value := range []string{"0s", "-5s"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("RUNNER_SHUTDOWNTIMEOUT", value)

			_, err := getConfig()
			require.ErrorIs(t, err, ErrInvalidShutdownTimeout)
			assert.Contains(t, err.Error(), "RUNNER_SHUTDOWNTIMEOUT")
		})
	}
}

func TestRunContext_RejectsNonPositiveTimeout(t *testing.T) {
	t.Setenv("RUNNER_SHUTDOWNTIMEOUT", "0s")

	called := false
	r := &mockRunnable{
		runFunc: func(context.Context) error {
			called = true

			return nil
		},
	}

	err := RunContext(context.Background(), r)
	require.ErrorIs(t, err, ErrInvalidShutdownTimeout)
	assert.False(t, called, "the application must not start")
}

const testShutdownTimeout = 300 * time.Millisecond

// signalOnce returns a signal channel that already holds one SIGTERM.
func signalOnce() chan os.Signal {
	sigCh := make(chan os.Signal, 1)
	sigCh <- syscall.SIGTERM

	return sigCh
}

// TestRunWithSignals_SignalEndsRunThatWaitsForItsContext covers a Run that
// returns only when its context is cancelled and a Stop that does not make it
// return. The runner must cancel the application context itself.
func TestRunWithSignals_SignalEndsRunThatWaitsForItsContext(t *testing.T) {
	r := &appRunner{
		runnable:        &mockRunnable{},
		shutdownTimeout: testShutdownTimeout,
	}

	err := r.runWithSignals(context.Background(), signalOnce())
	require.NoError(t, err)
}

func TestRunWithSignals_StopFailureAfterSignal(t *testing.T) {
	r := &appRunner{
		runnable: &mockRunnable{
			stopFunc: func(context.Context) error { return errTest },
		},
		shutdownTimeout: testShutdownTimeout,
	}

	err := r.runWithSignals(context.Background(), signalOnce())
	require.ErrorIs(t, err, errTest)
	assert.NotErrorIs(t, err, ErrShutdownTimeout)
}

func TestRunWithSignals_RunFailureDuringShutdownAfterSignal(t *testing.T) {
	r := &appRunner{
		runnable: &mockRunnable{
			runFunc: func(ctx context.Context) error {
				<-ctx.Done()

				return errFlush
			},
		},
		shutdownTimeout: testShutdownTimeout,
	}

	err := r.runWithSignals(context.Background(), signalOnce())
	require.ErrorIs(t, err, errFlush)
}

// TestRunWithSignals_StopPastDeadline drives a Stop that never returns
// through gracefulShutdown. The timeout is reported together with the error
// that started the shutdown, when there was one.
func TestRunWithSignals_StopPastDeadline(t *testing.T) {
	testCases := []struct {
		name     string
		runErr   error
		wantBoth bool
	}{
		{name: "signal started shutdown"},
		{name: "run error started shutdown", runErr: errTest, wantBoth: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})

			t.Cleanup(func() { close(release) })

			r := &appRunner{
				runnable: &mockRunnable{
					runFunc: func(ctx context.Context) error {
						if tc.runErr != nil {
							return tc.runErr
						}

						<-ctx.Done()

						return nil
					},
					stopFunc: func(context.Context) error {
						<-release

						return nil
					},
				},
				shutdownTimeout: testShutdownTimeout / 3,
			}

			sigCh := make(chan os.Signal, 1)
			if tc.runErr == nil {
				sigCh <- syscall.SIGTERM
			}

			err := r.runWithSignals(context.Background(), sigCh)
			require.ErrorIs(t, err, ErrShutdownTimeout)

			if tc.wantBoth {
				assert.ErrorIs(t, err, tc.runErr)
			}
		})
	}
}

func TestRunContext_CancelledParentWithStopFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r := &mockRunnable{
		stopFunc: func(context.Context) error { return errTest },
	}

	require.ErrorIs(t, RunContext(ctx, r), errTest)
}
