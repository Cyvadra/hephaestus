package main

import (
	"context"
	"log"
	"os"
	"sync"
	"time"

	channelruntime "github.com/Cyvadra/hephaestus/internal/channel"
	"github.com/Cyvadra/hephaestus/internal/instance"
	"github.com/Cyvadra/hephaestus/internal/job"
	"github.com/Cyvadra/hephaestus/internal/resume"
)

const (
	// orphanCheckInterval paces the cheap check for runs whose owner died;
	// a crashed process restarted in its slot is deregistered at once, so
	// its runs are reconciled within this interval.
	orphanCheckInterval = 5 * time.Second
	// leaderSweepInterval paces delivery of completions a draining peer left
	// in the outbox.
	leaderSweepInterval = 30 * time.Second
	// channelStopWait bounds how long losing leadership waits for channel
	// workers before handing the lease over anyway.
	channelStopWait   = 10 * time.Second
	channelRetryMin   = 5 * time.Second
	channelRetryMax   = 5 * time.Minute
	drainPollInterval = time.Second
	drainLogInterval  = time.Minute
)

// leaderServices runs the process-wide singletons while this process holds
// the leader lease: reconciliation, completion sweeps, external channels,
// and the job scheduler. They stop when ctx ends or when another process
// takes the lease; in the latter case this process competes for the lease
// again, so the system is never left without a leader while it is alive.
type leaderServices struct {
	inst      *instance.Instance
	scheduler *job.Scheduler
	// newChannels returns the external channel service for one leadership
	// term; a stopped service cannot be started again.
	newChannels func() (*channelruntime.Service, error)
	// channelRelay sends automatic turns through this term's channels.
	channelRelay *channelruntime.Relay
	dispatcher   *resume.Dispatcher
	reconcile    func() error
	// reconcileGoals recovers goals no run will check; it is cheap enough for
	// every sweep and leaves no orphaned run to trigger reconcile.
	reconcileGoals func() error
	// orphans cheaply reports whether any active run lost its owner, so the
	// periodic sweep skips the full reconcile in the common case.
	orphans func() (bool, error)
	// recoverSteering retries durable handoffs, including input left by exited peers.
	recoverSteering func(context.Context) error
	wg              sync.WaitGroup
}

func (l *leaderServices) start(ctx context.Context) {
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		for {
			if err := l.inst.AcquireLeadership(ctx); err != nil {
				return
			}
			log.Printf("instance: %s is leader", l.inst.ID())
			l.term(ctx)
			if ctx.Err() != nil {
				return
			}
			log.Printf("instance: %s will compete for leadership again", l.inst.ID())
		}
	}()
}

// term runs the singletons until ctx ends or this leadership term does.
func (l *leaderServices) term(ctx context.Context) {
	ctx, endTerm := context.WithCancel(ctx)
	defer endTerm()
	go func() {
		select {
		case <-l.inst.LeadershipLost():
			log.Printf("instance: %s lost leadership; stopping channels and scheduler", l.inst.ID())
			endTerm()
		case <-ctx.Done():
		}
	}()
	l.runReconcile()
	l.recover(ctx)
	l.deliver()
	channelsDone := make(chan struct{})
	go func() {
		defer close(channelsDone)
		l.runChannels(ctx)
	}()
	defer func() { <-channelsDone }()
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		l.scheduler.Run(ctx)
	}()
	orphanTicker := time.NewTicker(orphanCheckInterval)
	defer orphanTicker.Stop()
	sweepTicker := time.NewTicker(leaderSweepInterval)
	defer sweepTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			<-schedulerDone
			return
		case <-orphanTicker.C:
			l.recover(ctx)
			if orphaned, err := l.orphans(); err != nil {
				log.Printf("leader: check orphaned runs: %v", err)
			} else if orphaned {
				l.runReconcile()
				l.deliver()
			}
		case <-sweepTicker.C:
			l.deliver()
			if err := l.reconcileGoals(); err != nil {
				log.Printf("leader: reconcile goals: %v", err)
			}
		}
	}
}

func (l *leaderServices) recover(ctx context.Context) {
	if err := l.recoverSteering(ctx); err != nil {
		log.Printf("recover steering: %v", err)
	}
}

func (l *leaderServices) runReconcile() {
	if err := l.reconcile(); err != nil {
		log.Printf("leader: reconcile orphaned runs: %v", err)
	}
}

func (l *leaderServices) deliver() {
	if err := l.dispatcher.Sweep(); err != nil {
		log.Printf("leader: sweep pending completions: %v", err)
	}
}

// runChannels starts the external channels for this term, retrying with
// backoff on failure (a gateway may be briefly unreachable), and stops them
// when the term ends.
func (l *leaderServices) runChannels(ctx context.Context) {
	backoff := channelRetryMin
	for {
		service, err := l.newChannels()
		if err == nil {
			if err = service.Start(ctx); err == nil {
				l.channelRelay.Attach(service)
				<-ctx.Done()
				l.channelRelay.Detach(service)
				stopChannels(service)
				return
			}
		}
		log.Printf("channel: %v; retrying in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, channelRetryMax)
	}
}

// stopChannels disconnects external channels. Their workers may be waiting
// on a turn; leadership is handed over after channelStopWait regardless.
// When a draining process hands over leadership, replies for turns it is
// still running are not delivered: the new leader's channels do not know
// about them.
func stopChannels(service *channelruntime.Service) {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := service.Stop(context.Background()); err != nil {
			log.Printf("channel shutdown: %v", err)
		}
	}()
	select {
	case <-stopped:
	case <-time.After(channelStopWait):
		log.Printf("channel shutdown: workers still busy after %s; continuing", channelStopWait)
	}
}

func (l *leaderServices) wait() { l.wg.Wait() }

// drainOnSignal waits for a drain request, then hands off (begin), waits
// until active reports no running work or timeout passes, and calls done to
// shut the process down. Runs still active at the timeout are interrupted
// by the normal shutdown path.
func drainOnSignal(ctx context.Context, signals <-chan os.Signal, timeout time.Duration, begin func(), active func() int, done func()) {
	select {
	case <-ctx.Done():
		return
	case <-signals:
	}
	begin()
	deadline := time.Now().Add(timeout)
	nextLog := time.Now()
	ticker := time.NewTicker(drainPollInterval)
	defer ticker.Stop()
	for {
		remaining := active()
		now := time.Now()
		if remaining == 0 {
			log.Printf("drain: all runs finished")
			break
		}
		if now.After(deadline) {
			log.Printf("drain: %d run(s) still active after %s; interrupting them", remaining, timeout)
			break
		}
		if !now.Before(nextLog) {
			log.Printf("drain: waiting for %d active run(s)", remaining)
			nextLog = now.Add(drainLogInterval)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
	done()
}
