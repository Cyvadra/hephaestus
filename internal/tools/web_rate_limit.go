package tools

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const webProviderQPS = 2

// webProviderIntervals overrides the default spacing for scraped providers
// that are stricter about automated traffic.
var webProviderIntervals = map[string]time.Duration{"sogou": time.Second}

type webProviderQueue struct {
	requests chan webProviderRequest
	// pausedUntil (unix nanoseconds) holds every release until it passes.
	pausedUntil atomic.Int64
}

type webProviderRequest struct {
	ctx   context.Context
	ready chan error
	// skipCooldown fails the request with errProviderCoolingDown instead of
	// holding it while the provider is paused.
	skipCooldown bool
}

type webProviderQueues struct {
	mu       sync.Mutex
	queues   map[string]*webProviderQueue
	interval time.Duration
	// overrides holds per-provider spacing that replaces interval.
	overrides map[string]time.Duration
}

func newWebProviderQueues() *webProviderQueues {
	q := newWebProviderQueuesWithInterval(time.Second / webProviderQPS)
	q.overrides = webProviderIntervals
	return q
}

func newWebProviderQueuesWithInterval(interval time.Duration) *webProviderQueues {
	return &webProviderQueues{queues: make(map[string]*webProviderQueue), interval: interval}
}

// wait blocks until provider's next pacing slot, sitting out any cooldown.
func (q *webProviderQueues) wait(ctx context.Context, provider string) error {
	return q.enqueue(ctx, provider, false)
}

// waitUnlessCoolingDown is wait for callers that would rather skip the
// provider than sit out a pause: it returns errProviderCoolingDown if a
// cooldown is active when the request reaches the head of the queue, or
// begins while it waits for its pacing slot.
func (q *webProviderQueues) waitUnlessCoolingDown(ctx context.Context, provider string) error {
	return q.enqueue(ctx, provider, true)
}

func (q *webProviderQueues) enqueue(ctx context.Context, provider string, skipCooldown bool) error {
	queue := q.queueFor(provider)

	request := webProviderRequest{ctx: ctx, ready: make(chan error, 1), skipCooldown: skipCooldown}
	select {
	case queue.requests <- request:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-request.ready:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cooldown pauses provider for d after it reported a rate limit. It returns
// at once: the queue applies the pause to every release from now on,
// including requests already waiting.
func (q *webProviderQueues) cooldown(provider string, d time.Duration) {
	queue := q.queueFor(provider)
	until := time.Now().Add(d).UnixNano()
	for {
		current := queue.pausedUntil.Load()
		if current >= until || queue.pausedUntil.CompareAndSwap(current, until) {
			return
		}
	}
}

// coolingDown reports whether provider is paused after a rate limit.
func (q *webProviderQueues) coolingDown(provider string) bool {
	return time.Now().UnixNano() < q.queueFor(provider).pausedUntil.Load()
}

// queueFor returns the provider's queue, starting it on first use.
func (q *webProviderQueues) queueFor(provider string) *webProviderQueue {
	q.mu.Lock()
	defer q.mu.Unlock()
	if queue := q.queues[provider]; queue != nil {
		return queue
	}
	queue := &webProviderQueue{requests: make(chan webProviderRequest, 64)}
	q.queues[provider] = queue
	interval := q.interval
	if override, ok := q.overrides[provider]; ok {
		interval = override
	}
	go queue.run(interval)
	return queue
}

func (q *webProviderQueue) run(interval time.Duration) {
	var next time.Time
	for request := range q.requests {
		if err := q.waitForRelease(request.ctx, next, request.skipCooldown); err != nil {
			request.ready <- err
			continue
		}
		next = time.Now().Add(interval)
		request.ready <- nil
	}
}

// waitForRelease blocks until both the pacing slot and any cooldown have
// passed. It re-checks after each sleep because a cooldown can arrive while
// it waits. With skipCooldown, an active cooldown ends the wait with
// errProviderCoolingDown instead.
func (q *webProviderQueue) waitForRelease(ctx context.Context, next time.Time, skipCooldown bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		release := next
		paused := time.Unix(0, q.pausedUntil.Load())
		if skipCooldown && time.Now().Before(paused) {
			return errProviderCoolingDown
		}
		if paused.After(release) {
			release = paused
		}
		delay := time.Until(release)
		if delay <= 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

var sharedWebProviderQueues = newWebProviderQueues()
