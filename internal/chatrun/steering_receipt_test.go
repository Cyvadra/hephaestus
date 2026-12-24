package chatrun

import (
	"context"
	"errors"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func receiptService(t *testing.T) *Service {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}, &store.ChatRun{}, &store.ChatRunEvent{}, &store.SteeringReceipt{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.Project{ID: 1, Name: "receipt-test"})
	db.Create(&store.Session{ID: 1, ProjectID: 1})
	return New(db)
}

func TestSteeringReceiptRetryAndDeduplicate(t *testing.T) {
	svc := receiptService(t)
	source := store.ChatRun{SessionID: 1, ProjectID: 1, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.steering.Put(source.ID, 1, "preserve this", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	receipt, ok, err := svc.PrepareSteeringFallback(source.ID)
	if err != nil || !ok || receipt.Text != "preserve this" {
		t.Fatalf("prepare: %+v %v %v", receipt, ok, err)
	}
	// A rejected delivery must leave the receipt available to another process.
	rejected := errors.New("leader unavailable")
	if err := svc.RecoverSteeringFallbacks(context.Background(), func(store.SteeringReceipt) error { return rejected }); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if n, _ := svc.PendingSteeringFallbacks(); n != 1 {
		t.Fatalf("pending=%d", n)
	}
	recovered := New(svc.db)
	block := make(chan struct{})
	execute := func(text string) Execute {
		if text != "preserve this" {
			t.Errorf("text=%q", text)
		}
		return func(context.Context, func(chat.StreamEvent)) (*Result, error) { <-block; return &Result{}, nil }
	}
	first, err := recovered.AcceptSteeringFallback(source.ID, 1, 1, nil, execute)
	if err != nil {
		close(block)
		t.Fatal(err)
	}
	second, err := svc.AcceptSteeringFallback(source.ID, 1, 1, nil, execute)
	close(block)
	if err != nil || second.ID != first.ID {
		t.Fatalf("duplicate=%+v err=%v", second, err)
	}
	if n, _ := svc.PendingSteeringFallbacks(); n != 0 {
		t.Fatalf("pending=%d", n)
	}
	waitForTerminalRun(t, recovered, first.ID)
	third, err := svc.AcceptSteeringFallback(source.ID, 1, 1, nil, execute)
	if err != nil || third.ID != first.ID {
		t.Fatalf("duplicate after completion=%+v err=%v", third, err)
	}
	var successors int64
	if err := svc.db.Model(&store.ChatRun{}).Where("id <> ?", source.ID).Count(&successors).Error; err != nil || successors != 1 {
		t.Fatalf("successors=%d err=%v", successors, err)
	}
}

func TestSteeringReceiptExcludesSubagent(t *testing.T) {
	svc := receiptService(t)
	childID := uint(42)
	source := store.ChatRun{SessionID: 1, ProjectID: 1, SubagentRunID: &childID, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.steering.Put(source.ID, 1, "child input", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := svc.PrepareSteeringFallback(source.ID); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if text, ok := svc.TakeSubagentSteering(source.ID); !ok || text != "child input" {
		t.Fatalf("child=%q %v", text, ok)
	}
}

func TestSteeringReceiptStartFailureRetainsInput(t *testing.T) {
	svc := receiptService(t)
	source := store.ChatRun{SessionID: 1, ProjectID: 1, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.steering.Put(source.ID, 1, "retry me", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	svc.shuttingDown = true
	execute := func(string) Execute {
		return func(context.Context, func(chat.StreamEvent)) (*Result, error) { return &Result{}, nil }
	}
	if _, _, err := svc.StartSteeringFallback(source.ID, 1, 1, nil, execute); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("err=%v", err)
	}
	if count, _ := svc.PendingSteeringFallbacks(); count != 1 {
		t.Fatalf("pending=%d", count)
	}
	svc.shuttingDown = false
	var accepted *store.ChatRun
	err := svc.RecoverSteeringFallbacks(context.Background(), func(r store.SteeringReceipt) error {
		var err error
		accepted, err = svc.AcceptSteeringFallback(r.SourceRunID, r.SessionID, r.ProjectID, nil, execute)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForTerminalRun(t, svc, accepted.ID)
}

func TestSteeringReceiptActiveContentionRetries(t *testing.T) {
	svc := receiptService(t)
	source := store.ChatRun{SessionID: 1, ProjectID: 1, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.steering.Put(source.ID, 1, "wait for active turn", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	_, _, err := svc.PrepareSteeringFallback(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	active := store.ChatRun{SessionID: 1, ProjectID: 1, Status: store.ChatRunRunning, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&active).Error; err != nil {
		t.Fatal(err)
	}
	execute := func(string) Execute {
		return func(context.Context, func(chat.StreamEvent)) (*Result, error) { return &Result{}, nil }
	}
	if _, err := svc.AcceptSteeringFallback(source.ID, 1, 1, nil, execute); err == nil {
		t.Fatal("accepted during active turn")
	}
	var receipt store.SteeringReceipt
	svc.db.First(&receipt, "source_run_id = ?", source.ID)
	if receipt.AcceptedRunID != nil {
		t.Fatal("failed acceptance acknowledged input")
	}
	svc.db.Model(&active).Update("status", store.ChatRunSucceeded)
	accepted, err := svc.AcceptSteeringFallback(source.ID, 1, 1, nil, execute)
	if err != nil {
		t.Fatal(err)
	}
	waitForTerminalRun(t, svc, accepted.ID)
}

func TestSteeringReceiptPreparationFailureReleasesClaimAndRecovers(t *testing.T) {
	svc := receiptService(t)
	source := store.ChatRun{SessionID: 1, ProjectID: 1, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.steering.Put(source.ID, 1, "survive failed insert", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected receipt insert failure")
	if err := svc.db.Callback().Create().Before("gorm:create").Register("test:receipt_failure", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*store.SteeringReceipt); ok {
			_ = tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := svc.PrepareSteeringFallback(source.ID); ok || !errors.Is(err, injected) {
		t.Fatalf("prepare ok=%v err=%v", ok, err)
	}
	if pending, ok := svc.steering.Get(source.ID); !ok || pending.Text != "survive failed insert" {
		t.Fatalf("released pending=%+v ok=%v", pending, ok)
	}
	if count, err := svc.PendingSteeringFallbacks(); err != nil || count != 1 {
		t.Fatalf("retained count=%d err=%v", count, err)
	}
	if err := svc.db.Callback().Create().Remove("test:receipt_failure"); err != nil {
		t.Fatal(err)
	}
	var accepted *store.ChatRun
	execute := func(text string) Execute {
		if text != "survive failed insert" {
			t.Errorf("recovered text=%q", text)
		}
		return func(context.Context, func(chat.StreamEvent)) (*Result, error) { return &Result{}, nil }
	}
	if err := svc.RecoverSteeringFallbacks(context.Background(), func(receipt store.SteeringReceipt) error {
		var err error
		accepted, err = svc.AcceptSteeringFallback(receipt.SourceRunID, receipt.SessionID, receipt.ProjectID, nil, execute)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if accepted == nil {
		t.Fatal("recovery did not accept retained input")
	}
	waitForTerminalRun(t, svc, accepted.ID)
	if count, err := svc.PendingSteeringFallbacks(); err != nil || count != 0 {
		t.Fatalf("accepted count=%d err=%v", count, err)
	}
}

// A /switch after the receipt was captured must not strand it: the receipt's
// project is a snapshot, and a stale lookup would block the session forever.
func TestSteeringReceiptAcceptedAfterProjectSwitch(t *testing.T) {
	svc := receiptService(t)
	source := store.ChatRun{SessionID: 1, ProjectID: 1, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	if err := svc.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.steering.Put(source.ID, 1, "after switch", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := svc.PrepareSteeringFallback(source.ID); err != nil || !ok {
		t.Fatalf("prepare ok=%v err=%v", ok, err)
	}
	svc.db.Create(&store.Project{ID: 2, Name: "receipt-moved"})
	if err := svc.db.Model(&store.Session{}).Where("id = 1").Update("project_id", 2).Error; err != nil {
		t.Fatal(err)
	}
	execute := func(string) Execute {
		return func(context.Context, func(chat.StreamEvent)) (*Result, error) { return &Result{}, nil }
	}
	run, err := svc.AcceptSteeringFallback(source.ID, 1, 2, nil, execute)
	if err != nil {
		t.Fatal(err)
	}
	waitForTerminalRun(t, svc, run.ID)
	if n, _ := svc.PendingSteeringFallbacks(); n != 0 {
		t.Fatalf("pending=%d", n)
	}
	// A caller naming the wrong project is still rejected by the session lock.
	other := store.ChatRun{SessionID: 1, ProjectID: 2, Status: store.ChatRunSucceeded, Kind: store.ChatRunMessage}
	svc.db.Create(&other)
	if _, err := svc.steering.Put(other.ID, 1, "x", steering.ModeNormal); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.PrepareSteeringFallback(other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptSteeringFallback(other.ID, 1, 1, nil, execute); err == nil {
		t.Fatal("accepted with wrong project")
	}
}

func TestSummarizeRunRejectsSteering(t *testing.T) {
	svc := receiptService(t)
	release := make(chan struct{})
	run, err := svc.Start(1, 1, store.ChatRunSummarize, nil, func(context.Context, func(chat.StreamEvent)) (*Result, error) {
		<-release
		return &Result{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = svc.PutSteering(1, "later", steering.ModeNormal)
	close(release)
	if !errors.Is(err, ErrNotSteerable) {
		t.Fatalf("PutSteering = %v", err)
	}
	if _, err := svc.Wait(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
}
