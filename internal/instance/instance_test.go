package instance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/gorm"
)

func testDSN(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv("HEPHAESTUS_TEST_POSTGRES_DSN"); dsn != "" {
		return dsn
	}
	return "sqlite://" + filepath.Join(t.TempDir(), "instance.db")
}

func open(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close(db) })
	return db
}

// register creates an instance on its own connection, as a separate process
// would: the owner-stamp callback belongs to the *gorm.DB it is given.
func register(t *testing.T, dsn, addr string) *Instance {
	t.Helper()
	return registerSlot(t, dsn, addr, "")
}

func registerSlot(t *testing.T, dsn, addr, slot string) *Instance {
	t.Helper()
	inst, err := Register(open(t, dsn), Options{ControlAddr: addr, Version: "test", Slot: slot})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	t.Cleanup(inst.Close)
	return inst
}

func TestLeadershipIsExclusiveAndHandsOver(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	// Clear a lease a previous Postgres test run may have left.
	db.Where("name = ?", leaderLease).Delete(&store.Lease{})
	first := register(t, dsn, "127.0.0.1:1")
	second := register(t, dsn, "127.0.0.1:2")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := first.AcquireLeadership(ctx); err != nil {
		t.Fatalf("first AcquireLeadership: %v", err)
	}
	if !first.IsLeader() {
		t.Fatal("first should lead")
	}
	short, cancelShort := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancelShort()
	if err := second.AcquireLeadership(short); err == nil {
		t.Fatal("second acquired the lease while first holds it")
	}

	first.ReleaseLeadership()
	if first.IsLeader() {
		t.Fatal("first still leads after release")
	}
	if err := second.AcquireLeadership(ctx); err != nil {
		t.Fatalf("second AcquireLeadership after release: %v", err)
	}
}

func TestExpiredLeaseIsTakenOver(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	db.Where("name = ?", leaderLease).Delete(&store.Lease{})
	if err := db.Create(&store.Lease{Name: leaderLease, Holder: "crashed", ExpiresAt: time.Now().Add(-time.Second)}).Error; err != nil {
		t.Fatalf("seed lease: %v", err)
	}
	inst := register(t, dsn, "127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := inst.AcquireLeadership(ctx); err != nil {
		t.Fatalf("AcquireLeadership over expired lease: %v", err)
	}
}

func TestRemoteAddrAndOwnerStamp(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	local := register(t, dsn, "127.0.0.1:1")
	peer := register(t, dsn, "127.0.0.1:2")

	if _, remote, err := local.RemoteAddr(local.ID()); err != nil || remote {
		t.Fatalf("self RemoteAddr remote=%v err=%v, want local", remote, err)
	}
	if _, remote, err := local.RemoteAddr(""); err != nil || remote {
		t.Fatalf("unowned RemoteAddr remote=%v err=%v, want local", remote, err)
	}
	addr, remote, err := local.RemoteAddr(peer.ID())
	if err != nil || !remote || addr != "127.0.0.1:2" {
		t.Fatalf("peer RemoteAddr = %q remote=%v err=%v", addr, remote, err)
	}

	// A peer that stopped heartbeating is dead: its runs are served locally.
	if err := db.Model(&store.APIInstance{}).Where("id = ?", peer.ID()).
		Update("heartbeat_at", time.Now().Add(-2*store.InstanceStaleAfter)).Error; err != nil {
		t.Fatalf("age peer heartbeat: %v", err)
	}
	if _, remote, err := local.RemoteAddr(peer.ID()); err != nil || remote {
		t.Fatalf("stale peer RemoteAddr remote=%v err=%v, want local", remote, err)
	}

	// Rows created through an instance's session carry its id.
	run := store.JobRun{JobName: "owner-stamp-test", Status: store.JobRunSucceeded}
	if err := local.db.Create(&run).Error; err != nil {
		t.Fatalf("create run: %v", err)
	}
	t.Cleanup(func() { db.Delete(&store.JobRun{}, run.ID) })
	owner, err := local.RunOwner(&store.JobRun{}, run.ID)
	if err != nil || owner != local.ID() {
		t.Fatalf("RunOwner = %q err=%v, want %q", owner, err, local.ID())
	}
	if owner, err := local.RunOwner(&store.JobRun{}, run.ID+1_000_000); err != nil || owner != "" {
		t.Fatalf("missing RunOwner = %q err=%v, want empty", owner, err)
	}
}

func TestOrphanedSkipsLivePeersRuns(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	live := register(t, dsn, "127.0.0.1:1")
	jobName := "orphan-test"
	runs := []store.JobRun{
		{JobName: jobName, Status: store.JobRunRunning, OwnerInstance: live.ID()},
		{JobName: jobName, Status: store.JobRunRunning, OwnerInstance: "dead-instance"},
	}
	// The plain db has no stamp callback, so the explicit owners stay.
	if err := db.Create(&runs).Error; err != nil {
		t.Fatalf("seed runs: %v", err)
	}
	unowned := store.JobRun{JobName: jobName, Status: store.JobRunRunning}
	if err := db.Create(&unowned).Error; err != nil {
		t.Fatalf("seed unowned run: %v", err)
	}
	t.Cleanup(func() { db.Where("job_name = ?", jobName).Delete(&store.JobRun{}) })

	var orphaned []store.JobRun
	if err := db.Scopes(store.Orphaned).Where("job_name = ?", jobName).Order("id").Find(&orphaned).Error; err != nil {
		t.Fatalf("query orphaned: %v", err)
	}
	if len(orphaned) != 2 || orphaned[0].ID != runs[1].ID || orphaned[1].ID != unowned.ID {
		t.Fatalf("orphaned = %+v, want the dead-owner and unowned runs", orphaned)
	}
	if has, err := store.HasOrphanedRuns(db); err != nil || !has {
		t.Fatalf("HasOrphanedRuns = %v err=%v, want true", has, err)
	}
}

func TestSlotReplacesCrashedPredecessor(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	db.Where("name = ?", leaderLease).Delete(&store.Lease{})
	slot := "slot-test-" + t.Name()
	// A predecessor killed without deregistering: fresh heartbeat, live
	// lease, and a running run.
	crashed := store.APIInstance{ID: "crashed-" + t.Name(), ControlAddr: "127.0.0.1:1", Slot: slot, HeartbeatAt: time.Now()}
	if err := db.Create(&crashed).Error; err != nil {
		t.Fatalf("seed instance: %v", err)
	}
	if err := db.Create(&store.Lease{Name: leaderLease, Holder: crashed.ID, ExpiresAt: time.Now().Add(time.Minute)}).Error; err != nil {
		t.Fatalf("seed lease: %v", err)
	}
	run := store.JobRun{JobName: "slot-test", Status: store.JobRunRunning, OwnerInstance: crashed.ID}
	if err := db.Create(&run).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	t.Cleanup(func() { db.Delete(&store.JobRun{}, run.ID) })

	successor := registerSlot(t, dsn, "127.0.0.1:2", slot)
	if _, remote, err := successor.RemotePeer(crashed.ID); err != nil || remote {
		t.Fatalf("crashed RemotePeer remote=%v err=%v, want gone", remote, err)
	}
	var orphaned int64
	if err := db.Model(&store.JobRun{}).Scopes(store.Orphaned).Where("id = ?", run.ID).Count(&orphaned).Error; err != nil || orphaned != 1 {
		t.Fatalf("orphaned count = %d err=%v, want the crashed run orphaned", orphaned, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := successor.AcquireLeadership(ctx); err != nil {
		t.Fatalf("AcquireLeadership over a replaced holder's lease: %v", err)
	}
}

func TestTakeoverEndsLeadershipTerm(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	db.Where("name = ?", leaderLease).Delete(&store.Lease{})
	first := register(t, dsn, "127.0.0.1:1")
	second := register(t, dsn, "127.0.0.1:2")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := first.AcquireLeadership(ctx); err != nil {
		t.Fatalf("AcquireLeadership: %v", err)
	}
	lost := first.LeadershipLost()
	first.beat()
	select {
	case <-lost:
		t.Fatal("renewal ended the term")
	default:
	}

	// The lease expired while first stalled, and second took it.
	if err := db.Model(&store.Lease{}).Where("name = ?", leaderLease).
		Updates(map[string]any{"holder": second.ID(), "expires_at": time.Now().Add(time.Minute)}).Error; err != nil {
		t.Fatalf("hand lease to second: %v", err)
	}
	if peer, ok, err := first.LeaderPeer(); err != nil || !ok || peer.ID != second.ID() || peer.Token != second.ControlToken() {
		t.Fatalf("LeaderPeer = %+v ok=%v err=%v, want second", peer, ok, err)
	}
	first.beat()
	select {
	case <-lost:
	default:
		t.Fatal("takeover did not end first's term")
	}
	if first.IsLeader() {
		t.Fatal("first still leads after takeover")
	}
}

// TestLeadershipCanBeReacquiredAfterTakeover checks that a process whose
// term ended can lead again once the lease frees, with a fresh term.
func TestLeadershipCanBeReacquiredAfterTakeover(t *testing.T) {
	dsn := testDSN(t)
	db := open(t, dsn)
	db.Where("name = ?", leaderLease).Delete(&store.Lease{})
	first := register(t, dsn, "127.0.0.1:1")
	second := register(t, dsn, "127.0.0.1:2")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := first.AcquireLeadership(ctx); err != nil {
		t.Fatalf("AcquireLeadership: %v", err)
	}
	firstTerm := first.LeadershipLost()
	if err := db.Model(&store.Lease{}).Where("name = ?", leaderLease).
		Updates(map[string]any{"holder": second.ID(), "expires_at": time.Now().Add(time.Minute)}).Error; err != nil {
		t.Fatalf("hand lease to second: %v", err)
	}
	first.beat()
	<-firstTerm

	// second exits, e.g. a deploy that failed its readiness check.
	second.Close()
	if err := first.AcquireLeadership(ctx); err != nil {
		t.Fatalf("reacquire: %v", err)
	}
	if !first.IsLeader() {
		t.Fatal("first does not lead after reacquiring")
	}
	select {
	case <-first.LeadershipLost():
		t.Fatal("new term started already ended")
	default:
	}
}

// Database callbacks inject failures without timing or a real outage.
func TestRenewalErrorEndsTerm(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			inst := register(t, testDSN(t), "127.0.0.1:1")
			if err := inst.AcquireLeadership(context.Background()); err != nil {
				t.Fatal(err)
			}
			lost := inst.LeadershipLost()
			fail := func(tx *gorm.DB) {
				if tx.Statement.Table == "leases" {
					_ = tx.AddError(errors.New("injected renewal failure"))
				}
			}
			if operation == "create" {
				if err := inst.db.Callback().Create().Before("gorm:create").Register("test:fail", fail); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = inst.db.Callback().Create().Remove("test:fail") }()
			} else {
				if err := inst.db.Callback().Update().Before("gorm:update").Register("test:fail", fail); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = inst.db.Callback().Update().Remove("test:fail") }()
			}
			inst.beat()
			if inst.IsLeader() {
				t.Fatal("renewal error retained leadership")
			}
			select {
			case <-lost:
			default:
				t.Fatal("renewal error left term open")
			}
		})
	}
}

func TestLeaseOperationsHoldTermLock(t *testing.T) {
	inst := register(t, testDSN(t), "127.0.0.1:1")
	writes := 0
	check := func(tx *gorm.DB) {
		if tx.Statement.Table != "leases" {
			return
		}
		writes++
		if inst.leaderMu.TryLock() {
			inst.leaderMu.Unlock()
			t.Error("lease write not serialized with leadership transitions")
		}
	}
	if err := inst.db.Callback().Create().Before("gorm:create").Register("test:lock", check); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inst.db.Callback().Create().Remove("test:lock") }()
	if err := inst.db.Callback().Update().Before("gorm:update").Register("test:lock", check); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inst.db.Callback().Update().Remove("test:lock") }()
	if err := inst.AcquireLeadership(context.Background()); err != nil {
		t.Fatal(err)
	}
	term := inst.LeadershipLost()
	// Repeated acquisition must not replace the channel for an active term.
	if err := inst.AcquireLeadership(context.Background()); err != nil {
		t.Fatal(err)
	}
	if inst.LeadershipLost() != term {
		t.Fatal("repeated acquire replaced active term")
	}
	inst.beat()
	inst.ReleaseLeadership()
	select {
	case <-term:
	default:
		t.Fatal("release left term open")
	}
	if writes != 5 {
		t.Fatalf("lease writes = %d, want 5 (acquire, renew, release)", writes)
	}
	var lease store.Lease
	if err := inst.db.Where("name = ?", leaderLease).Take(&lease).Error; err != nil {
		t.Fatal(err)
	}
	if !lease.ExpiresAt.Before(time.Now()) {
		t.Fatal("release did not expire lease")
	}
	// A heartbeat that runs after release must not resurrect the lease.
	inst.beat()
	if writes != 5 {
		t.Fatal("heartbeat renewed a released lease")
	}
}

func TestAcquireCanceledDuringDatabaseCallDoesNotPublishTerm(t *testing.T) {
	inst := register(t, testDSN(t), "127.0.0.1:1")
	term := inst.LeadershipLost()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel after the acquisition UPDATE has executed successfully, while
	// tryLease is still inside the DB call. No sleeps or scheduler race.
	if err := inst.db.Callback().Update().After("gorm:update").Register("test:cancel-acquire", func(tx *gorm.DB) {
		if tx.Statement.Table == "leases" && tx.RowsAffected == 1 {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inst.db.Callback().Update().Remove("test:cancel-acquire") }()
	if err := inst.AcquireLeadership(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireLeadership = %v, want context.Canceled", err)
	}
	if inst.IsLeader() {
		t.Fatal("canceled acquisition published leadership")
	}
	if inst.LeadershipLost() != term {
		t.Fatal("canceled acquisition published a new term")
	}
	var lease store.Lease
	if err := inst.db.Where("name = ?", leaderLease).Take(&lease).Error; err != nil {
		t.Fatal(err)
	}
	if !lease.ExpiresAt.Before(time.Now()) {
		t.Fatal("canceled acquisition retained live lease")
	}
}

func TestLeaseDatabaseOperationsHaveBoundedContexts(t *testing.T) {
	inst := register(t, testDSN(t), "127.0.0.1:1")
	checks := 0
	check := func(tx *gorm.DB) {
		if tx.Statement.Table != "leases" && tx.Statement.Table != "api_instances" {
			return
		}
		checks++
		deadline, ok := tx.Statement.Context.Deadline()
		if !ok || time.Until(deadline) > heartbeatInterval {
			t.Error("database operation missing bounded heartbeat budget")
		}
	}
	if err := inst.db.Callback().Create().Before("gorm:create").Register("test:deadline", check); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inst.db.Callback().Create().Remove("test:deadline") }()
	if err := inst.db.Callback().Update().Before("gorm:update").Register("test:deadline", check); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inst.db.Callback().Update().Remove("test:deadline") }()
	if err := inst.AcquireLeadership(context.Background()); err != nil {
		t.Fatal(err)
	}
	inst.beat()
	inst.ReleaseLeadership()
	if checks != 6 {
		t.Fatalf("bounded operations = %d, want 6", checks)
	}
}

func TestLeaseAcquisitionPropagatesCallerDeadline(t *testing.T) {
	inst := register(t, testDSN(t), "127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	want, _ := ctx.Deadline()
	if err := inst.db.Callback().Create().Before("gorm:create").Register("test:caller-deadline", func(tx *gorm.DB) {
		if tx.Statement.Table == "leases" {
			got, ok := tx.Statement.Context.Deadline()
			if !ok || !got.Equal(want) {
				t.Errorf("lease deadline = %v, want caller deadline %v", got, want)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inst.db.Callback().Create().Remove("test:caller-deadline") }()
	if err := inst.AcquireLeadership(ctx); err != nil {
		t.Fatal(err)
	}
}
