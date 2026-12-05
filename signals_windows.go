package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
)

// cleanupSignals are the signals on which this process stops an in-flight add.
func cleanupSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

type signalError struct {
	sig os.Signal
}

func (e *signalError) Error() string { return "received " + e.sig.String() }

func cancelSignal(ctx context.Context) os.Signal {
	if _, ok := errors.AsType[*signalError](context.Cause(ctx)); ok {
		return os.Interrupt
	}
	return os.Kill
}

func newSignalError(sig os.Signal) error {
	return &signalError{sig: sig}
}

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

	var once sync.Once
	var got os.Signal
	var had bool

	disarm := func() (os.Signal, bool) {
		once.Do(func() {
			close(quit)
			<-stopped
			signal.Reset()
			signal.Ignore(cleanupSignals()...)
			if cause := context.Cause(ctx); cause != nil {
				if se, ok := errors.AsType[*signalError](cause); ok {
					got, had = se.sig, true
				}
			}
		})
		return got, had
	}

	release := func() (os.Signal, bool) {
		disarm()
		signal.Reset(cleanupSignals()...)
		if cause := context.Cause(repeated); cause != nil {
			if se, ok := errors.AsType[*signalError](cause); ok {
				return se.sig, true
			}
		}
		return nil, false
	}

	return ctx, repeated, disarm, release
}

func dieFromSignal(sig os.Signal) {
	_ = sig
	os.Exit(130)
}
