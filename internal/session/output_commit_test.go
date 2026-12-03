package session

import (
	"errors"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestOutputCommit(t *testing.T) {
	for _, status := range []store.ChatRunStatus{"", store.ChatRunPending, store.ChatRunRunning, store.ChatRunCancelling, store.ChatRunSucceeded, store.ChatRunFailed, store.ChatRunCancelled, store.ChatRunInterrupted} {
		for _, detached := range []bool{false, true} {
			t.Run(string(status)+map[bool]string{false: "/active", true: "/detached"}[detached], func(t *testing.T) {
				db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
				if err != nil {
					t.Fatal(err)
				}
				sqlDB, _ := db.DB()
				defer sqlDB.Close()
				if err := db.AutoMigrate(&store.Session{}, &store.ChatRun{}, &store.ChatMessage{}, &store.MessageAttachment{}); err != nil {
					t.Fatal(err)
				}
				sess := store.Session{ProjectID: 1}
				if err := db.Create(&sess).Error; err != nil {
					t.Fatal(err)
				}
				var runID uint
				if status != "" {
					run := store.ChatRun{SessionID: sess.ID, ProjectID: 1, Kind: store.ChatRunMessage, Status: status}
					if err := db.Create(&run).Error; err != nil {
						t.Fatal(err)
					}
					runID = run.ID
				}
				called := false
				commit := OutputCommit(sess.ID, runID, func(tx *gorm.DB) error {
					called = true
					return tx.Model(&store.Session{}).Where("id = ?", sess.ID).Update("title", "acknowledged").Error
				})
				msgs := []store.ChatMessage{{Role: "assistant", Content: "late output"}}
				deliveries := []toolkit.FileDelivery{{Path: "output.txt", Name: "output.txt"}}
				svc := New(db)
				if detached {
					_, err = svc.AppendMessagesDetachedWithDeliveries(sess.ID, 1, nil, msgs, deliveries, commit)
				} else {
					_, err = svc.AppendMessagesAtLeafWithDeliveries(sess.ID, 1, nil, nil, msgs, deliveries, commit)
				}
				fenced := status.IsTerminal()
				if fenced && !errors.Is(err, ErrRunOutputFenced) {
					t.Fatalf("error = %v, want fenced", err)
				}
				if !fenced && err != nil {
					t.Fatal(err)
				}
				if called == fenced {
					t.Fatalf("acknowledgement called = %v, fenced = %v", called, fenced)
				}
				want := int64(1)
				if fenced {
					want = 0
				}
				for _, model := range []any{&store.ChatMessage{}, &store.MessageAttachment{}} {
					var count int64
					if err := db.Model(model).Count(&count).Error; err != nil {
						t.Fatal(err)
					}
					if count != want {
						t.Fatalf("%T count = %d, want %d", model, count, want)
					}
				}
				if err := db.First(&sess, sess.ID).Error; err != nil {
					t.Fatal(err)
				}
				if !fenced && sess.Title != "acknowledged" {
					t.Fatal("notification hook not committed")
				}
				if fenced && (sess.ActiveLeafMessageID != nil || sess.Title != "") {
					t.Fatal("fenced output changed session")
				}
			})
		}
	}
}

func TestOutputCommitRejectsMissingOrForeignRun(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "foreign"}[foreign], func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := db.DB()
			defer sqlDB.Close()
			if err := db.AutoMigrate(&store.Session{}, &store.ChatRun{}, &store.ChatMessage{}, &store.MessageAttachment{}); err != nil {
				t.Fatal(err)
			}
			sess := store.Session{ProjectID: 1}
			if err := db.Create(&sess).Error; err != nil {
				t.Fatal(err)
			}
			runID := uint(999)
			if foreign {
				run := store.ChatRun{SessionID: sess.ID + 1, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunRunning}
				if err := db.Create(&run).Error; err != nil {
					t.Fatal(err)
				}
				runID = run.ID
			}
			_, err = New(db).AppendMessagesAtLeafWithDeliveries(sess.ID, 1, nil, nil, []store.ChatMessage{{Role: "assistant", Content: "output"}}, nil, OutputCommit(sess.ID, runID, func(*gorm.DB) error { t.Fatal("acknowledged fenced output"); return nil }))
			if !errors.Is(err, ErrRunOutputFenced) {
				t.Fatalf("error = %v, want fenced", err)
			}
		})
	}
}

func TestOutputCommitRollsBackAcknowledgementOnStaleLeaf(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	if err := db.AutoMigrate(&store.Session{}, &store.ChatRun{}, &store.ChatMessage{}, &store.MessageAttachment{}); err != nil {
		t.Fatal(err)
	}
	sess := store.Session{ProjectID: 1}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatal(err)
	}
	run := store.ChatRun{SessionID: sess.ID, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunRunning}
	if err := db.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	wrongLeaf := uint(999)
	_, err = New(db).AppendMessagesAtLeafWithDeliveries(sess.ID, 1, nil, &wrongLeaf, []store.ChatMessage{{Role: "assistant", Content: "output"}}, nil, OutputCommit(sess.ID, run.ID, func(tx *gorm.DB) error {
		return tx.Model(&store.Session{}).Where("id = ?", sess.ID).Update("title", "acknowledged").Error
	}))
	if !errors.Is(err, ErrStaleActiveLeaf) {
		t.Fatalf("error = %v", err)
	}
	if err := db.First(&sess, sess.ID).Error; err != nil {
		t.Fatal(err)
	}
	if sess.Title != "" {
		t.Fatal("acknowledgement escaped rollback")
	}
	var count int64
	if err := db.Model(&store.ChatMessage{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("output escaped rollback")
	}
}
