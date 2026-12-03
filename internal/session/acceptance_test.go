package session

import (
	"errors"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestDurableAcceptanceAndIncomingHook(t *testing.T) {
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
	svc := New(db)
	root, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{{Role: "assistant", Content: "old branch"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, selectRoot := range []bool{false, true} {
		var input *store.ChatMessage
		err = db.Transaction(func(tx *gorm.DB) error {
			var e error
			input, e = svc.AcceptMessageTx(tx, sess.ID, 1, "original", []store.MessageAttachment{{Path: "upload.txt", Name: "upload.txt"}}, nil, &root[0].ID, selectRoot)
			return e
		})
		if err != nil {
			t.Fatal(err)
		}
		if (input.ParentMessageID == nil) != selectRoot {
			t.Fatalf("wrong parent: %v", input.ParentMessageID)
		}
		run := store.ChatRun{SessionID: sess.ID, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunRunning, InputMessageID: &input.ID}
		if err := db.Create(&run).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.ReconcileAcceptedInput(sess.ID, input.ID, run.ID, []store.ChatMessage{{Role: "user", Content: "inserted", Attachments: []store.MessageAttachment{{Path: "hook.txt", Name: "hook.txt"}}}}, store.ChatMessage{Content: "edited"}); err != nil {
			t.Fatal(err)
		}
		var saved store.ChatMessage
		if err := db.Preload("Attachments").First(&saved, input.ID).Error; err != nil {
			t.Fatal(err)
		}
		if saved.Content != "edited" || len(saved.Attachments) != 1 || saved.ParentMessageID == nil {
			t.Fatalf("incorrect reconciled input: %+v", saved)
		}
		var prefix store.ChatMessage
		db.Preload("Attachments").First(&prefix, *saved.ParentMessageID)
		if len(prefix.Attachments) != 1 || prefix.Attachments[0].Name != "hook.txt" {
			t.Fatalf("hook attachments missing: %+v", prefix.Attachments)
		}
		if prefix.Content != "inserted" || (prefix.ParentMessageID == nil) != selectRoot {
			t.Fatalf("incorrect hook prefix: %+v", prefix)
		}
		db.Model(&run).Update("status", store.ChatRunCancelled)
		if err := svc.ReconcileAcceptedInput(sess.ID, input.ID, run.ID, nil, store.ChatMessage{Content: "late"}); !errors.Is(err, ErrRunOutputFenced) {
			t.Fatalf("late hook error: %v", err)
		}
		db.Model(&run).Update("status", store.ChatRunRunning)
		db.Model(&sess).Update("active_leaf_message_id", root[0].ID)
		if err := svc.ReconcileAcceptedInput(sess.ID, input.ID, run.ID, nil, store.ChatMessage{Content: "late"}); !errors.Is(err, ErrStaleActiveLeaf) {
			t.Fatalf("stale hook error: %v", err)
		}
		db.Model(&run).Update("status", store.ChatRunCancelled)
	}
}
