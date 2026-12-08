package main

import (
	"context"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestDrainWaitsForActiveRuns(t *testing.T) {
	signals := make(chan os.Signal, 1)
	var active atomic.Int32
	active.Store(2)
	begun := make(chan struct{})
	finished := make(chan struct{})
	go drainOnSignal(context.Background(), signals, time.Minute,
		func() { close(begun) },
		func() int { return int(active.Load()) },
		func() { close(finished) })

	signals <- syscall.SIGUSR2
	<-begun
	active.Store(1)
	select {
	case <-finished:
		t.Fatal("drain finished while a run was still active")
	case <-time.After(2 * drainPollInterval):
	}
	active.Store(0)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not finish after the last run ended")
	}
}

func TestDrainGivesUpAtTimeout(t *testing.T) {
	signals := make(chan os.Signal, 1)
	finished := make(chan struct{})
	go drainOnSignal(context.Background(), signals, 100*time.Millisecond,
		func() {},
		func() int { return 1 },
		func() { close(finished) })
	signals <- syscall.SIGUSR2
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("drain ignored its timeout")
	}
}

func TestDrainNeverStartsWithoutSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 2)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		drainOnSignal(ctx, make(chan os.Signal), time.Minute,
			func() { called <- struct{}{} },
			func() int { return 0 },
			func() { called <- struct{}{} })
	}()
	cancel()
	<-returned
	if len(called) != 0 {
		t.Fatal("drain ran without a signal")
	}
}
