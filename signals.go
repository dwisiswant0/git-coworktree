//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// cleanupSignals are the signals on which git removes a half-made worktree
// (sigchain_push_common in sigchain.c, armed at builtin/worktree.c:485).
func cleanupSignals() []os.Signal {
	return []os.Signal{syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGPIPE}
}

// signalError is the cause of a context that a signal canceled.
type signalError struct {
	sig syscall.Signal
}

func (e *signalError) Error() string { return "received " + e.sig.String() }

// cancelSignal returns the signal to send a child when ctx is canceled: the one
// that canceled it, else SIGKILL.
func cancelSignal(ctx context.Context) os.Signal {
	sigErr, ok := errors.AsType[*signalError](context.Cause(ctx))
	if !ok {
		return os.Kill
	}

	return sigErr.sig
}

// armCleanupSignals catches the cleanupSignals instead of dying from them. It
// returns two contexts and two functions.
//
// The first signal cancels the first context, with a *signalError as its cause.
// A repeated one cancels the second context in the same way, and no first
// signal does, so that a command that must outlive the first signal can still be
// stopped. A signal after the second is dropped.
//
// The first function, disarm, stops watching, and reports the signal that
// arrived, if any. The signals stay caught: a repeated one is dropped from then
// on, so that it can't interrupt the cleanup that follows. Git's cleanup waits
// for a repeated signal the same way (sigchain.c:25). The second function,
// release, gives the signals their default action again, and reports a signal
// that arrived since disarm. Both may be called more than once.
//
// The commands that cleanup starts still get a repeated signal when it is sent
// to the whole process group, as a terminal does.
//
// The watcher goroutine is the only reader of the signal channel until disarm
// returns, and pending the only one after: disarm waits for the goroutine.
func armCleanupSignals() (
	context.Context, context.Context, func() (os.Signal, bool), func() (os.Signal, bool),
) {
	ctx, cancel := context.WithCancelCause(context.Background())
	repeated, cancelRepeated := context.WithCancelCause(context.Background())
	notified := make(chan os.Signal, 1)
	quit := make(chan struct{})
	stopped := make(chan struct{})

	signal.Notify(notified, cleanupSignals()...)

	go func() {
		defer close(stopped)

		select {
		case sig := <-notified:
			cancel(newSignalError(sig))
		case <-quit:
			return
		}

		select {
		case sig := <-notified:
			cancelRepeated(newSignalError(sig))
		case <-quit:
		}
	}()

	var stopWatching sync.Once

	disarm := func() (os.Signal, bool) {
		stopWatching.Do(func() {
			close(quit)
			<-stopped
		})

		return pending(ctx, cancel, notified)
	}

	release := func() (os.Signal, bool) {
		defer cancel(nil)
		defer cancelRepeated(nil)

		signal.Stop(notified)

		return pending(ctx, cancel, notified)
	}

	return ctx, repeated, disarm, release
}

// pending reports the signal that canceled ctx, or that is queued in notified,
// which then cancels ctx.
func pending(ctx context.Context, cancel context.CancelCauseFunc, notified <-chan os.Signal) (syscall.Signal, bool) {
	select {
	case sig := <-notified:
		cancel(newSignalError(sig))
	default:
	}

	sigErr, ok := errors.AsType[*signalError](context.Cause(ctx))
	if !ok {
		return 0, false
	}

	return sigErr.sig, true
}

func newSignalError(sig os.Signal) *signalError {
	num, _ := sig.(syscall.Signal)

	return &signalError{sig: num}
}

// shellSignalBase is what shells add to a signal number to report death by
// signal.
const shellSignalBase = 128

// dieFromSignal ends this process the way sig would have, as git does after its
// cleanup: it restores the default action and raises the signal again
// (remove_junk_on_signal in builtin/worktree.c), so that the parent sees death
// by that signal.
//
// Go's runtime dumps stacks on SIGQUIT and ignores a SIGPIPE raised this way,
// so for those two, and as a backstop for the rest, the process exits with 128
// plus the signal number, which shells report the same way.
func dieFromSignal(sig os.Signal) {
	sys, ok := sig.(syscall.Signal)
	if !ok {
		os.Exit(shellSignalBase + int(syscall.SIGINT))
	}

	if sys != syscall.SIGQUIT && sys != syscall.SIGPIPE {
		signal.Reset(sys)

		_ = syscall.Kill(syscall.Getpid(), sys)

		time.Sleep(time.Second)
	}

	os.Exit(shellSignalBase + int(sys))
}
