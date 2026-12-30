package claudecode

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

type memorySessions struct {
	saved map[string]SessionRecord
	err   error
}

func (s *memorySessions) LoadSession(id string) (SessionRecord, bool, error) {
	v, ok := s.saved[id]
	return v, ok, s.err
}

func (s *memorySessions) SaveSession(id string, record SessionRecord) error {
	s.saved[id] = record
	return nil
}

func newProfileManager(t *testing.T, sessions *memorySessions) *Manager {
	t.Helper()
	m := newTestManager(t)
	m.cfg.Settings, m.cfg.Model, m.cfg.Sessions = "/env.json", "env-model", sessions
	m.cfg.ProfileSettings = func(name string) (string, error) {
		if name != "work" {
			return "", errors.New("gone")
		}
		return "/work.json", nil
	}
	return m
}

func TestSessionKeepsProfileAcrossRestart(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()
	sessions := &memorySessions{saved: map[string]SessionRecord{}}
	res, err := newProfileManager(t, sessions).Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Profile: "work", Model: "work-model"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Profile != "work" || !strings.Contains(res.Text, "--settings /work.json") || !strings.Contains(res.Text, "--model work-model") {
		t.Fatalf("run: %+v", res)
	}

	// A new manager stands for a restarted process.
	m := newProfileManager(t, sessions)
	seedSession(t, m, cwd, res.SessionID)
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Profile != "work" || !strings.Contains(res.Text, "--settings /work.json") || !strings.Contains(res.Text, "--model work-model") {
		t.Fatalf("continue: %+v", res)
	}
	fork, err := m.Fork(1, cwd, res.SessionID, "", "")
	if err != nil || sessions.saved[fork] != (SessionRecord{"work", "/work.json", "work-model"}) {
		t.Fatalf("fork saved as %v, err = %v", sessions.saved[fork], err)
	}
}

func TestProfileDoesNotInheritEnvironmentModel(t *testing.T) {
	m := newProfileManager(t, &memorySessions{saved: map[string]SessionRecord{}})
	res, err := m.Run(context.Background(), Request{Owner: 1, Cwd: t.TempDir(), Prompt: "hi", Profile: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "env-model") {
		t.Fatalf("environment model used: %s", res.Text)
	}
}

func TestUnrecordedSessionUsesEnvironment(t *testing.T) {
	m, cwd := newProfileManager(t, &memorySessions{saved: map[string]SessionRecord{}}), t.TempDir()
	seedSession(t, m, cwd, "sess-1")
	res, err := m.Continue(context.Background(), Request{Owner: 1, Cwd: cwd, SessionID: "sess-1", Prompt: "go", Effort: types.EffortLow})
	if err != nil || !strings.Contains(res.Text, "--settings /env.json") {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestContinueFailsRatherThanSwitchProfile(t *testing.T) {
	for name, sessions := range map[string]*memorySessions{
		"deleted profile": {saved: map[string]SessionRecord{"sess-1": {Profile: "deleted"}}},
		"database error":  {saved: map[string]SessionRecord{}, err: errors.New("db down")},
	} {
		m, cwd := newProfileManager(t, sessions), t.TempDir()
		seedSession(t, m, cwd, "sess-1")
		if res, err := m.Continue(context.Background(), Request{Owner: 1, Cwd: cwd, SessionID: "sess-1", Prompt: "go"}); err == nil {
			t.Errorf("%s: continued with %+v", name, res)
		}
	}
}

func TestProfileEditsReachNewSessionsOnly(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()
	m := newProfileManager(t, &memorySessions{saved: map[string]SessionRecord{}})
	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Profile: "work", Model: "work-model"})
	if err != nil {
		t.Fatal(err)
	}
	seedSession(t, m, cwd, res.SessionID)
	m.cfg.ProfileSettings = func(string) (string, error) { return "/edited.json", nil }

	// Another effort restarts the process.
	kept, err := m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go", Effort: types.EffortHigh})
	if err != nil || !strings.Contains(kept.Text, "--settings /work.json") || !strings.Contains(kept.Text, "--model work-model") {
		t.Fatalf("existing session: %+v, err = %v", kept, err)
	}
	fresh, err := newProfileManagerWith(t, m.cfg.ProfileSettings).Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Profile: "work"})
	if err != nil || !strings.Contains(fresh.Text, "--settings /edited.json") {
		t.Fatalf("new session: %+v, err = %v", fresh, err)
	}
}

func newProfileManagerWith(t *testing.T, settings func(string) (string, error)) *Manager {
	t.Helper()
	m := newProfileManager(t, &memorySessions{saved: map[string]SessionRecord{}})
	m.cfg.ProfileSettings = settings
	return m
}

func TestSessionWithoutProfileFollowsEnvironment(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()
	for name, tc := range map[string]struct{ model, settings, want string }{
		"default model":                    {"", "/new.json", "new-model"},
		"explicit model, new provider":     {"mine", "/new.json", "new-model"},
		"explicit model, same environment": {"mine", "/env.json", "mine"},
	} {
		sessions := &memorySessions{saved: map[string]SessionRecord{}}
		res, err := newProfileManager(t, sessions).Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Model: tc.model})
		if err != nil {
			t.Fatal(err)
		}
		m := newProfileManager(t, sessions)
		m.cfg.Settings, m.cfg.Model = tc.settings, "new-model"
		seedSession(t, m, cwd, res.SessionID)
		res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go"})
		if err != nil || !strings.Contains(res.Text, "--settings "+tc.settings) || !strings.Contains(res.Text, "--model "+tc.want) {
			t.Errorf("%s: %+v, err = %v", name, res, err)
		}
	}
}

func TestLiveSessionStopsOnceProfileIsDeleted(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()
	m := newProfileManager(t, &memorySessions{saved: map[string]SessionRecord{}})
	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Profile: "work"})
	if err != nil {
		t.Fatal(err)
	}
	next := Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go"}
	if _, err := m.Continue(ctx, next); err != nil {
		t.Fatalf("before deletion: %v", err)
	}
	m.cfg.ProfileSettings = func(string) (string, error) { return "", errors.New("gone") }
	if _, err := m.Continue(ctx, next); err == nil {
		t.Fatal("continued on a deleted profile")
	}
}
