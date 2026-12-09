// Package instance tracks the live API processes sharing one database so a
// deploy can start a new process beside the old one. The new process takes
// over traffic and the process-wide singletons (leadership), while the old
// one drains the runs it owns and then exits.
package instance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	heartbeatInterval = 5 * time.Second
	// leaseTTL must exceed heartbeatInterval with room for a slow renewal,
	// and is what a crashed leader's successor waits at most.
	leaseTTL        = 15 * time.Second
	acquireInterval = time.Second
	leaderLease     = "leader"
)

// Instance is this process's registration.
type Instance struct {
	id    string
	token string
	db    *gorm.DB
	now   func() time.Time

	leader atomic.Bool
	// leaderMu serializes lease acquisition, renewal and release, including
	// their database writes and local leadership-term transitions.
	leaderMu sync.Mutex
	lost     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	once     sync.Once
}

// Options describes the registering process.
type Options struct {
	// ControlAddr is the loopback address peers forward requests to.
	ControlAddr string
	Version     string
	// Slot names the supervisor slot running the process (one process per
	// slot). Registering replaces the row a crashed predecessor in the same
	// slot left behind, so its runs are reconciled at once instead of after
	// store.InstanceStaleAfter. Empty disables replacement: a process
	// restarted after a crash then leaves its predecessor's runs blocking
	// their sessions until the predecessor's heartbeat goes stale.
	Slot string
}

// Register records this process under a fresh id, stamps that id as the
// owner of every run row it creates, and heartbeats until Close.
func Register(db *gorm.DB, opts Options) (*Instance, error) {
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return nil, fmt.Errorf("instance: control token: %w", err)
	}
	inst := &Instance{
		id: uuid.NewString(), token: hex.EncodeToString(token), db: db, now: time.Now,
		lost: closedChan(), stop: make(chan struct{}), done: make(chan struct{}),
	}
	if err := store.StampOwner(db, inst.id); err != nil {
		return nil, fmt.Errorf("instance: register owner stamp: %w", err)
	}
	row := store.APIInstance{ID: inst.id, ControlAddr: opts.ControlAddr, ControlToken: inst.token, Slot: opts.Slot, Version: opts.Version, HeartbeatAt: inst.now()}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if opts.Slot != "" {
			replaced := tx.Delete(&store.APIInstance{}, "slot = ?", opts.Slot)
			if replaced.Error != nil {
				return replaced.Error
			}
			if replaced.RowsAffected > 0 {
				log.Printf("instance: replaced %d dead predecessor(s) in slot %s", replaced.RowsAffected, opts.Slot)
			}
		}
		return tx.Create(&row).Error
	}); err != nil {
		return nil, fmt.Errorf("instance: register: %w", err)
	}
	go inst.heartbeat()
	return inst, nil
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// ID is this process's instance id.
func (i *Instance) ID() string { return i.id }

// ControlToken is the secret peers present when calling this process's
// peer endpoints.
func (i *Instance) ControlToken() string { return i.token }

// IsLeader reports whether this process currently holds the leader lease.
func (i *Instance) IsLeader() bool { return i.leader.Load() }

func (i *Instance) heartbeat() {
	defer close(i.done)
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-i.stop:
			return
		case <-ticker.C:
		}
		i.beat()
	}
}

// beat records liveness and renews the leader lease when held.
func (i *Instance) beat() {
	// Share one budget for liveness and renewal, keeping a stalled heartbeat
	// from delaying fail-closed renewal past the lease TTL.
	ctx, cancel := context.WithTimeout(context.Background(), heartbeatInterval)
	defer cancel()
	if err := i.db.WithContext(ctx).Model(&store.APIInstance{}).Where("id = ?", i.id).Update("heartbeat_at", i.now()).Error; err != nil {
		log.Printf("instance: heartbeat: %v", err)
	}
	i.leaderMu.Lock()
	defer i.leaderMu.Unlock()
	if !i.leader.Load() {
		return
	}
	if ok, err := i.tryLease(ctx); err != nil {
		log.Printf("instance: renew leader lease: %v", err)
		// An unconfirmed renewal cannot authorize continued singleton work.
		i.endTermLocked()
	} else if !ok {
		// Another process took an expired lease, e.g. after this one
		// stalled. Ending the term stops this process's singletons (see
		// LeadershipLost) so they never run twice.
		log.Printf("instance: lost leader lease to another process")
		i.endTermLocked()
	}
}

// tryLease takes the leader lease if it is free or expired, or renews it if
// this process already holds it.
func (i *Instance) tryLease(parent context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, heartbeatInterval)
	defer cancel()
	db := i.db.WithContext(ctx)
	now := i.now()
	expires := now.Add(leaseTTL)
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&store.Lease{Name: leaderLease, Holder: i.id, ExpiresAt: expires}).Error; err != nil {
		return false, err
	}
	// A holder with no instance row deregistered or was replaced in its
	// slot after a crash, so its lease is free before it expires.
	registered := db.Session(&gorm.Session{NewDB: true}).Model(&store.APIInstance{}).Select("id")
	result := db.Model(&store.Lease{}).
		Where("name = ? AND (holder = ? OR expires_at < ? OR holder NOT IN (?))", leaderLease, i.id, now, registered).
		Updates(map[string]any{"holder": i.id, "expires_at": expires})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// AcquireLeadership blocks until this process holds the leader lease or ctx
// ends. Only the leader runs singletons: the job scheduler, external
// channels, completion sweeps, and reconciliation of orphaned runs.
func (i *Instance) AcquireLeadership(ctx context.Context) error {
	for {
		i.leaderMu.Lock()
		if err := ctx.Err(); err != nil {
			i.leaderMu.Unlock()
			return err
		}
		if i.leader.Load() {
			i.leaderMu.Unlock()
			return nil
		}
		ok, err := i.tryLease(ctx)
		// Cancellation may arrive while the database call is blocked. Never
		// publish a new term after shutdown has canceled its acquisition.
		if ctxErr := ctx.Err(); ctxErr != nil {
			if ok {
				i.expireLeaseLocked()
			}
			i.leaderMu.Unlock()
			return ctxErr
		}
		if err != nil {
			log.Printf("instance: acquire leader lease: %v", err)
		} else if ok {
			i.lost = make(chan struct{})
			i.leader.Store(true)
			i.leaderMu.Unlock()
			return nil
		}
		i.leaderMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(acquireInterval):
		}
	}
}

// LeadershipLost is closed when the leadership term begun by the last
// successful AcquireLeadership ends, by ReleaseLeadership or because another
// process took the lease. The leader stops its singletons when it fires.
func (i *Instance) LeadershipLost() <-chan struct{} {
	i.leaderMu.Lock()
	defer i.leaderMu.Unlock()
	return i.lost
}

// endTermLocked ends the term while leaderMu is held.
func (i *Instance) endTermLocked() bool {
	if !i.leader.Swap(false) {
		return false
	}
	close(i.lost)
	return true
}

// ReleaseLeadership hands the lease to the next process immediately rather
// than after it expires.
func (i *Instance) ReleaseLeadership() {
	i.leaderMu.Lock()
	defer i.leaderMu.Unlock()
	if !i.endTermLocked() {
		return
	}
	i.expireLeaseLocked()
}

// expireLeaseLocked also relinquishes a lease acquired by a canceled caller,
// before a local leadership term was published. leaderMu must be held.
func (i *Instance) expireLeaseLocked() {
	ctx, cancel := context.WithTimeout(context.Background(), heartbeatInterval)
	defer cancel()
	if err := i.db.WithContext(ctx).Model(&store.Lease{}).Where("name = ? AND holder = ?", leaderLease, i.id).
		Update("expires_at", time.Unix(0, 0)).Error; err != nil {
		log.Printf("instance: release leader lease: %v", err)
	}
}

// MarkDraining records that this process no longer accepts new traffic.
func (i *Instance) MarkDraining() {
	if err := i.db.Model(&store.APIInstance{}).Where("id = ?", i.id).Update("draining", true).Error; err != nil {
		log.Printf("instance: mark draining: %v", err)
	}
}

// Close releases leadership, stops heartbeating, and deregisters, so peers
// immediately treat any run this process left behind as orphaned.
func (i *Instance) Close() {
	i.once.Do(func() {
		i.ReleaseLeadership()
		close(i.stop)
		<-i.done
		if err := i.db.Delete(&store.APIInstance{}, "id = ?", i.id).Error; err != nil {
			log.Printf("instance: deregister: %v", err)
		}
	})
}

// Peer is another live API process.
type Peer struct {
	ID   string
	Addr string
	// Token authenticates calls to the peer's peer endpoints.
	Token string
}

// RemotePeer returns owner when it is a live peer. It returns false for
// this process, unowned rows, and dead owners, whose runs the caller should
// handle locally.
func (i *Instance) RemotePeer(owner string) (Peer, bool, error) {
	if owner == "" || owner == i.id {
		return Peer{}, false, nil
	}
	var row store.APIInstance
	err := i.db.Where("id = ? AND heartbeat_at > ?", owner, i.now().Add(-store.InstanceStaleAfter)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, fmt.Errorf("instance: look up peer %s: %w", owner, err)
	}
	return Peer{ID: row.ID, Addr: row.ControlAddr, Token: row.ControlToken}, true, nil
}

// RemoteAddr returns the control address of owner when it is a live peer;
// see RemotePeer.
func (i *Instance) RemoteAddr(owner string) (string, bool, error) {
	peer, ok, err := i.RemotePeer(owner)
	return peer.Addr, ok, err
}

// LeaderPeer returns the current leader when it is a live peer other than
// this process. It returns false while no process holds the lease.
func (i *Instance) LeaderPeer() (Peer, bool, error) {
	var lease store.Lease
	err := i.db.Where("name = ? AND expires_at > ?", leaderLease, i.now()).Take(&lease).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, fmt.Errorf("instance: look up leader: %w", err)
	}
	return i.RemotePeer(lease.Holder)
}

// RunOwner returns the owner_instance of the row with id in model's table.
// A missing row yields "", so the request is served locally and fails there
// with the handler's usual not-found response.
func (i *Instance) RunOwner(model any, id uint) (string, error) {
	// Rows written before ownership existed hold NULL, which GORM scans
	// into a struct field as "".
	var row struct{ OwnerInstance string }
	if err := i.db.Model(model).Select("owner_instance").Where("id = ?", id).Limit(1).Find(&row).Error; err != nil {
		return "", err
	}
	return row.OwnerInstance, nil
}
