package chatrun

import (
	"context"
	"errors"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestAcceptedRunAtomicityAndPreStartCancellation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()
	if err := db.AutoMigrate(&store.Session{}, &store.ChatRun{}, &store.ChatRunEvent{}, &store.ChatMessage{}, &store.MessageAttachment{}); err != nil {
		t.Fatal(err)
	}
	sess := store.Session{ProjectID: 1}
	db.Create(&sess)
	svc := New(db)
	sessions := session.New(db)
	reject := errors.New("reject acceptance")
	_, err = svc.StartAccepted(sess.ID, 1, store.ChatRunMessage, nil, func(tx *gorm.DB, run *store.ChatRun) error {
		if _, err := sessions.AcceptMessageTx(tx, sess.ID, 1, "rolled back", nil, nil, nil, false); err != nil {
			return err
		}
		return reject
	}, nil)
	if !errors.Is(err, reject) {
		t.Fatalf("error: %v", err)
	}
	var count int64
	db.Model(&store.ChatMessage{}).Count(&count)
	if count != 0 {
		t.Fatalf("leaked %d inputs", count)
	}
	db.Model(&store.ChatRun{}).Count(&count)
	if count != 0 {
		t.Fatalf("leaked %d runs", count)
	}
	called := false
	run, err := svc.StartAccepted(sess.ID, 1, store.ChatRunMessage, nil, func(tx *gorm.DB, run *store.ChatRun) error {
		input, err := sessions.AcceptMessageTx(tx, sess.ID, 1, "survives cancellation", nil, nil, nil, false)
		if err != nil {
			return err
		}
		run.InputMessageID = &input.ID
		// Deterministically model cancellation winning the pending -> running race.
		return tx.Model(run).Update("status", store.ChatRunCancelling).Error
	}, func(context.Context, func(chat.StreamEvent)) (*Result, error) { called = true; return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	final := waitForTerminalRun(t, svc, run.ID)
	if final.Status != store.ChatRunCancelled || called {
		t.Fatalf("status=%s execute called=%v", final.Status, called)
	}
	var input store.ChatMessage
	if final.InputMessageID == nil {
		t.Fatal("missing input identity")
	}
	if err := db.First(&input, *final.InputMessageID).Error; err != nil || input.Content != "survives cancellation" {
		t.Fatalf("input=%+v err=%v", input, err)
	}
}
