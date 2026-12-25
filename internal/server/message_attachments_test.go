package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
)

// A message sent again names its uploads only in its header.
func TestMessageTurnOptionsRestoresUploads(t *testing.T) {
	db, projects := newTestStore(t, &store.Project{}, &store.Session{}, &store.ChatMessage{}, &store.MessageAttachment{})
	bound, err := projects.Create("attachments-test", "")
	if err != nil {
		t.Fatal(err)
	}
	sess := store.Session{ProjectID: bound.ID}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatal(err)
	}
	rows := []store.MessageAttachment{
		{MessageID: 1, SessionID: 99, ProjectID: bound.ID, Path: "uploads/kept.png", Name: "kept.png", MIME: "image/png", Kind: store.MessageAttachmentVisualInput},
		{MessageID: 1, SessionID: 99, ProjectID: bound.ID, Path: "uploads/deleted.png", Name: "deleted.png", MIME: "image/png", Kind: store.MessageAttachmentVisualInput},
		{MessageID: 2, SessionID: 98, ProjectID: bound.ID + 1, Path: "uploads/foreign.png", Name: "foreign.png", MIME: "image/png", Kind: store.MessageAttachmentVisualInput},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	uploads := filepath.Join(projects.Path(*bound), "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatal(err)
	}
	text := ""
	for _, name := range []string{"kept.png", "deleted.png", "foreign.png"} {
		text += "[file name]: uploads/" + name + "\n[file size]: 0.0 KB\n[mime type]: image/png\n\n"
		if name != "deleted.png" {
			if err := os.WriteFile(filepath.Join(uploads, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	srv := &Server{projects: projects, sessions: session.New(db)}
	opts, err := srv.messageTurnOptions(sess.ID, sendMessageRequest{Text: text + "what is wrong here?"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.UploadAttachments) != 1 || opts.UploadAttachments[0].Name != "kept.png" || opts.UploadAttachments[0].Kind != store.MessageAttachmentVisualInput || opts.UploadAttachments[0].ID != 0 {
		t.Fatalf("attachments = %+v", opts.UploadAttachments)
	}
}
