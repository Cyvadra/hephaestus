package main

import (
	"os"
	"os/signal"
	"syscall"
)

// drainSignal delivers SIGUSR2, which scripts/deploy.sh sends to the old
// process once its successor is serving.
func drainSignal() <-chan os.Signal {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR2)
	return signals
}
