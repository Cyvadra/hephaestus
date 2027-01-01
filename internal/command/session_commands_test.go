package command

import (
	"context"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/notify"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// newSessionCommands returns a service with projects "home" and "My Work" and a
// session in "home" whose settings differ from its Concierge's defaults.
func newSessionCommands(t *testing.T) (*Service, store.Session) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}, &store.ChatMessage{}, &store.MessageAttachment{}, &store.Compression{}); err != nil {
		t.Fatal(err)
	}
	projects, err := project.New(db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := store.Project{Name: "home", AvailableConciergeList: []string{"alpha", "beta"}}
	for _, p := range []*store.Project{&home, {Name: "My Work", AvailableConciergeList: []string{"alpha"}}, {Name: "beta"}, {Name: "closed"}} {
		if err := db.Create(p).Error; err != nil {
			t.Fatal(err)
		}
	}
	registries := registry.NewStore(&registry.Registry{
		Identities: map[string]registry.Identity{"A": {ReasoningEffort: "low"}, "B": {ReasoningEffort: "max"}},
		Concierges: map[string]registry.Concierge{
			"alpha": {Name: "alpha", Nickname: "First", Identity: "A", ToolGroups: []string{"x", "y"}, DefaultToolGroups: []string{"x"}},
			"beta":  {Name: "beta", Nickname: "Same", Identity: "B"},
			"gamma": {Name: "gamma", Nickname: "same", Identity: "B"},
		},
	})
	webSearch := false
	sess := store.Session{
		ProjectID: home.ID, SourceConcierge: "alpha", ReasoningEffort: "high", EnableWebSearch: &webSearch,
		Settings: datatypes.NewJSONType(store.SessionSettings{Identity: "A", ToolGroups: []string{"y"}}),
	}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatal(err)
	}
	return NewService(registries, nil, nil, session.New(db), notify.New(""), db, projects, nil), sess
}

func run(t *testing.T, s *Service, sessionID uint, text string) (Result, store.Session) {
	t.Helper()
	result, err := s.ExecuteResult(sessionID, text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	if result.SessionTarget == nil {
		t.Fatalf("%s selected no session", text)
	}
	sess, err := s.loadSession(result.SessionTarget.ID)
	if err != nil {
		t.Fatal(err)
	}
	status, err := s.status(sess.ID)
	if err != nil || result.Response != status {
		t.Fatalf("%s response = %q, want the status of session %d", text, result.Response, sess.ID)
	}
	return result, *sess
}

func TestNewAndClearSettings(t *testing.T) {
	service, source := newSessionCommands(t)
	for _, test := range []struct {
		text, project, concierge, effort, toolGroup string
		webSearch                                   bool
	}{
		{"/new", "home", "alpha", "high", "y", false},
		{"/new my work", "My Work", "alpha", "high", "y", false},
		{"/new beta", "home", "beta", "max", "", true},
		{"/new FIRST", "home", "alpha", "low", "x", true},
		{"/clear", "home", "alpha", "low", "x", true},
	} {
		result, sess := run(t, service, source.ID, test.text)
		if sess.ID == source.ID || result.SessionTarget.ProjectName != test.project || sess.SourceConcierge != test.concierge ||
			sess.ReasoningEffort != test.effort || strings.Join(sess.Settings.Data().ToolGroups, ",") != test.toolGroup || *sess.EnableWebSearch != test.webSearch {
			t.Errorf("%s created %+v in %q", test.text, sess, result.SessionTarget.ProjectName)
		}
	}
}

func TestNewByListReference(t *testing.T) {
	service, source := newSessionCommands(t)
	if _, err := service.Execute(source.ID, "/new #2"); err == nil || !strings.Contains(err.Error(), "/list") {
		t.Fatalf("unlisted reference: %v", err)
	}
	for _, test := range []struct{ list, project, concierge string }{{"project", "My Work", "alpha"}, {"concierge", "home", "beta"}} {
		if _, err := service.Execute(source.ID, "/list "+test.list); err != nil {
			t.Fatal(err)
		}
		if result, sess := run(t, service, source.ID, "/new #2"); result.SessionTarget.ProjectName != test.project || sess.SourceConcierge != test.concierge {
			t.Errorf("after /list %s: project %q, concierge %q", test.list, result.SessionTarget.ProjectName, sess.SourceConcierge)
		}
	}
}

func TestSessionCommandErrors(t *testing.T) {
	service, source := newSessionCommands(t)
	for text, want := range map[string]string{
		"/new closed":            "available: none",
		"/new gamma":             "available: alpha, beta",
		"/new SAME":              "beta, gamma",
		"/new nothing":           "no concierge or project",
		"/new true":              "/clear true",
		"/clear maybe":           "[true|false]",
		"/fork":                  "nothing to fork",
		"/cd":                    "external channels",
		"/switch session #99":    "not found",
		"/detail identity none":  "unknown identity",
		"/detail workflow none":  "unknown workflow",
		"/detail job none":       "unknown job",
		"/last 21":               "between 1 and 20",
		"/enable toolgroup , ,":  "usage",
		"/disable workflow none": "",
	} {
		if _, err := service.Execute(source.ID, text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", text, err, want)
		}
	}
	var count int64
	if err := service.db.Model(&store.Session{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("sessions = %d, %v; failed commands must create none", count, err)
	}
}

func TestClearArchives(t *testing.T) {
	service, source := newSessionCommands(t)
	run(t, service, source.ID, "/clear true")
	if old, err := service.loadSession(source.ID); err != nil || !old.FlagArchived {
		t.Fatalf("archived = %+v, %v", old, err)
	}
}

func TestPreviousSession(t *testing.T) {
	service, source := newSessionCommands(t)
	for id, want := range map[uint]string{0: "no previous session", 99: "no longer exists"} {
		if _, err := service.ExecuteResultContext(WithPreviousSession(context.Background(), id), 50, "/cd"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("previous %d: %v", id, err)
		}
	}
	result, err := service.ExecuteResultContext(WithPreviousSession(context.Background(), source.ID), 50, "/cd -")
	if err != nil || result.SessionTarget == nil || result.SessionTarget.ID != source.ID {
		t.Fatalf("/cd - = %+v, %v", result, err)
	}
}

func TestForkSelectsCopy(t *testing.T) {
	service, source := newSessionCommands(t)
	if _, err := service.sessions.AppendMessages(source.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}, {Role: "user", Content: "running"},
	}); err != nil {
		t.Fatal(err)
	}
	_, fork := run(t, service, source.ID, "/fork")
	path, err := service.sessions.ActivePath(fork)
	if err != nil || fork.ID == source.ID || len(path) != 2 || path[1].Content != "a" {
		t.Fatalf("fork %d holds %+v, %v", fork.ID, path, err)
	}
}

func TestActivateAliasesAndSwitchEffort(t *testing.T) {
	service, source := newSessionCommands(t)
	for _, step := range []struct{ text, groups string }{{"/disable toolgroup y", ""}, {"/enable toolgroup x, y", "x,y"}} {
		// Validation of tool groups reads the registry's own list.
		service.currentRegistry().ToolGroups = map[string]registry.ToolGroup{"x": {}, "y": {}}
		if _, err := service.Execute(source.ID, step.text); err != nil {
			t.Fatal(err)
		}
		sess, err := service.loadSession(source.ID)
		if err != nil || strings.Join(sess.Settings.Data().ToolGroups, ",") != step.groups {
			t.Fatalf("%s: %+v, %v", step.text, sess, err)
		}
	}
	for text, effort := range map[string]string{"/switch identity B": "max", "/switch concierge alpha": "low"} {
		if _, err := service.Execute(source.ID, text); err != nil {
			t.Fatal(err)
		}
		if sess, err := service.loadSession(source.ID); err != nil || sess.ReasoningEffort != effort {
			t.Errorf("%s: effort %q, want %q", text, sess.ReasoningEffort, effort)
		}
	}
}
