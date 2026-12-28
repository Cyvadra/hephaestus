package store

import (
	"reflect"
	"time"

	"gorm.io/gorm"
)

// InstanceStaleAfter is how long an API instance may go without a heartbeat
// before its runs are treated as orphaned and reconciled by the leader.
const InstanceStaleAfter = 30 * time.Second

// APIInstance is one live API process. Several may run at once during a
// zero-downtime deploy: the new process serves traffic while the old one
// drains the runs it owns.
type APIInstance struct {
	ID string `gorm:"primaryKey;size:64"`
	// ControlAddr is a loopback address serving this process's API. Peers
	// forward requests for runs this instance owns, because cancellation,
	// steering, interaction answers, and live streams are in-memory state.
	ControlAddr string `gorm:"size:255;not null"`
	// ControlToken authenticates process-to-process calls to this
	// instance's peer endpoints, which act without a user session.
	ControlToken string `gorm:"size:64"`
	// Slot names the supervisor slot (PM2 app) running the process. Only
	// one process runs per slot, so a process registering in a slot
	// replaces any row its crashed predecessor left there.
	Slot        string `gorm:"size:64;index"`
	Version     string `gorm:"size:255"`
	Draining    bool
	HeartbeatAt time.Time `gorm:"not null;index"`
	CreatedAt   time.Time
}

// Lease is a named, expiring, single-holder lock. It works on both
// PostgreSQL and SQLite and guards process-wide singletons such as the job
// scheduler and external channels.
type Lease struct {
	Name      string    `gorm:"primaryKey;size:64"`
	Holder    string    `gorm:"size:64;not null"`
	ExpiresAt time.Time `gorm:"not null"`
}

// StampOwner registers a create callback that records instanceID in the
// OwnerInstance field of any model that has one, so each run row names the
// process executing it.
func StampOwner(db *gorm.DB, instanceID string) error {
	return db.Callback().Create().Before("gorm:create").Register("hephaestus:stamp_owner", func(tx *gorm.DB) {
		if tx.Statement.Schema == nil {
			return
		}
		field := tx.Statement.Schema.LookUpField("OwnerInstance")
		if field == nil {
			return
		}
		stamp := func(value reflect.Value) {
			if _, zero := field.ValueOf(tx.Statement.Context, value); zero {
				_ = field.Set(tx.Statement.Context, value, instanceID)
			}
		}
		value := reflect.Indirect(tx.Statement.ReflectValue)
		switch value.Kind() {
		case reflect.Slice, reflect.Array:
			for index := 0; index < value.Len(); index++ {
				stamp(reflect.Indirect(value.Index(index)))
			}
		case reflect.Struct:
			stamp(value)
		}
	})
}

// Orphaned scopes a run query to rows whose owning process is gone: rows
// with no owner (written before ownership existed) or whose owner has
// stopped heartbeating. Reconciliation must never touch rows that a live
// peer is still executing.
//
// Liveness is judged from heartbeats alone, so a process whose heartbeat
// writes fail for longer than InstanceStaleAfter (e.g. a database outage it
// survives) looks dead, and its runs are reconciled as interrupted while it
// keeps executing them.
func Orphaned(db *gorm.DB) *gorm.DB {
	live := db.Session(&gorm.Session{NewDB: true}).Model(&APIInstance{}).
		Select("id").Where("heartbeat_at > ?", time.Now().Add(-InstanceStaleAfter))
	return db.Where("(owner_instance IS NULL OR owner_instance = '' OR owner_instance NOT IN (?))", live)
}

// HasOrphanedRuns reports whether any pending or running run belongs to a
// process that is no longer alive.
func HasOrphanedRuns(db *gorm.DB) (bool, error) {
	checks := []struct {
		model    any
		statuses []string
	}{
		{&ChatRun{}, []string{string(ChatRunPending), string(ChatRunRunning), string(ChatRunCancelling)}},
		{&SubagentRun{}, []string{string(SubagentRunPending), string(SubagentRunRunning)}},
		{&ToolTask{}, []string{string(ToolTaskRunning)}},
		{&WorkflowRun{}, []string{string(WorkflowRunPending), string(WorkflowRunRunning)}},
		{&JobRun{}, []string{string(JobRunPending), string(JobRunRunning)}},
	}
	for _, check := range checks {
		var count int64
		if err := db.Model(check.model).Scopes(Orphaned).Where("status IN ?", check.statuses).Limit(1).Count(&count).Error; err != nil {
			return false, err
		}
		if count > 0 {
			return true, nil
		}
	}
	return false, nil
}
