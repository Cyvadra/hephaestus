package command

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func testService() *Service {
	reg := &registry.Registry{
		Identities:  map[string]registry.Identity{"default": {Name: "default"}},
		Impressions: map[string]registry.Impression{"concise": {Name: "concise"}},
		ToolGroups:  map[string]registry.ToolGroup{"basic": {Name: "basic"}},
		Concierges:  map[string]registry.Concierge{"default": {Name: "default"}},
	}
	return &Service{
		registries: registry.NewStore(reg),
		lastList:   map[uint]map[Kind][]string{},
		cancels:    map[uint]cancelRegistration{},
	}
}

func TestValidateKindNameRejectsUnknownConfiguredName(t *testing.T) {
	service := testService()
	for _, kind := range []Kind{KindIdentity, KindImpression, KindToolGroup, KindConcierge} {
		if err := validateKindName(service, kind, "missing"); err == nil {
			t.Fatalf("expected unknown %s to be rejected", kind)
		}
	}
}

func TestSteerCommandParsesModesAndCancel(t *testing.T) {
	service := testService()
	var gotText string
	var gotMode steering.Mode
	service.SetSteeringController(func(_ uint, text string, mode steering.Mode) (steering.Outcome, uint, error) {
		gotText, gotMode = text, mode
		return steering.OutcomeQueued, 5, nil
	}, func(_ uint) (bool, error) { return true, nil })

	result, err := service.ExecuteResult(7, "/steer follow the tests")
	if err != nil || result.Response != "Steering queued." || gotText != "follow the tests" || gotMode != steering.ModeNormal {
		t.Fatalf("normal steering = %#v, %v; got %q %q", result, err, gotText, gotMode)
	}
	result, err = service.ExecuteResult(7, "/steer aggressive stop now")
	if err != nil || result.Response != "Steering queued." || gotText != "stop now" || gotMode != steering.ModeAggressive {
		t.Fatalf("aggressive steering = %#v, %v; got %q %q", result, err, gotText, gotMode)
	}
	result, err = service.ExecuteResult(7, "/steer cancel")
	if err != nil || result.Response != "Pending steering cancelled." {
		t.Fatalf("cancel steering = %#v, %v", result, err)
	}
}

func TestCompactCommandInvokesCompactor(t *testing.T) {
	service := testService()
	var gotSessionID uint
	service.SetCompactor(func(_ context.Context, sessionID uint) (string, string, error) {
		gotSessionID = sessionID
		return "Context compacted: 100 -> 40 estimated units.", "the summary", nil
	})

	result, err := service.ExecuteResult(9, "/compact")
	if err != nil {
		t.Fatalf("/compact: %v", err)
	}
	if gotSessionID != 9 || result.Response != "Context compacted: 100 -> 40 estimated units." || result.Summary != "the summary" {
		t.Fatalf("/compact = %q for session %d", result.Response, gotSessionID)
	}
}

func TestCompactCommandRequiresCompactor(t *testing.T) {
	if _, err := testService().ExecuteResult(9, "/compact"); err == nil {
		t.Fatal("expected /compact to fail without a registered compactor")
	}
}

type fakeGoals struct {
	goal    *store.SessionGoal
	busy    bool
	stopped bool
}

func (f *fakeGoals) Get(uint) (*store.SessionGoal, error) { return f.goal, nil }
func (f *fakeGoals) Set(_ uint, condition string) (string, func(*gorm.DB) error, error) {
	accept := func(*gorm.DB) error {
		f.goal = &store.SessionGoal{Condition: condition, Status: store.GoalActive}
		return nil
	}
	if f.busy {
		return "", nil, accept(nil)
	}
	return "start: " + condition, accept, nil
}
func (f *fakeGoals) Clear(uint) (bool, error) {
	had := f.goal != nil
	f.goal = nil
	return had, nil
}
func (f *fakeGoals) Stop(uint) (bool, error) {
	f.stopped = true
	return f.goal != nil && f.goal.Status == store.GoalActive, nil
}

func TestStopReportsPausedGoal(t *testing.T) {
	service := testService()
	service.SetGoals(&fakeGoals{goal: &store.SessionGoal{Status: store.GoalActive}})
	result, err := service.ExecuteResult(9, "/stop")
	if err != nil || result.Response != "Goal paused." {
		t.Fatalf("/stop = %+v, %v", result, err)
	}
}

func TestGoalCommand(t *testing.T) {
	service := testService()
	if _, err := service.ExecuteResult(9, "/goal x"); err == nil {
		t.Fatal("expected /goal to fail without a goal controller")
	}
	goals := &fakeGoals{}
	service.SetGoals(goals)
	for _, step := range []struct{ input, response, start string }{
		{"/goal", "No goal is set. Use /goal <condition> to set one.", ""},
		{"/goal  all  tests\npass ", "", "start: all  tests\npass"},
		{"/goal", "Goal: all  tests\npass\nStatus: active\nTurns: 0", ""},
		{"/goal clear", "Goal cleared.", ""},
		{"/goal clear", "No goal is set.", ""},
	} {
		result, err := service.ExecuteResult(9, step.input)
		if err != nil || result.Response != step.response || result.StartText != step.start {
			t.Fatalf("%q = %+v, %v", step.input, result, err)
		}
		if (result.StartAccept != nil) != (step.start != "") {
			t.Fatalf("%q: start text and accept function do not match", step.input)
		}
		if result.StartAccept != nil {
			if err := result.StartAccept(nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	goals.busy = true
	if result, err := service.ExecuteResult(9, "/goal y"); err != nil || result.StartText != "" || !strings.Contains(result.Response, "when the current task ends") {
		t.Fatalf("busy /goal = %+v, %v", result, err)
	}
	if _, err := service.ExecuteResult(9, "/stop"); err != nil || !goals.stopped {
		t.Fatalf("/stop did not pause the goal: %v", err)
	}
}

func TestBtwCommandInvokesSideQuestioner(t *testing.T) {
	service := testService()
	var gotSessionID uint
	var gotQuestion string
	service.SetSideQuestioner(func(_ context.Context, sessionID uint, question string) (string, error) {
		gotSessionID, gotQuestion = sessionID, question
		return "Because X.", nil
	})

	result, err := service.ExecuteResult(11, "/btw why did we pick X?")
	if err != nil {
		t.Fatalf("/btw: %v", err)
	}
	if gotSessionID != 11 || gotQuestion != "why did we pick X?" {
		t.Fatalf("/btw called side questioner with session %d question %q", gotSessionID, gotQuestion)
	}
	if result.Response != "Because X." {
		t.Fatalf("/btw response = %q", result.Response)
	}
}

func TestBtwCommandRequiresQuestion(t *testing.T) {
	service := testService()
	service.SetSideQuestioner(func(context.Context, uint, string) (string, error) {
		t.Fatal("side questioner must not run for a bare /btw")
		return "", nil
	})
	_, err := service.ExecuteResult(11, "/btw")
	if err == nil || !strings.Contains(err.Error(), "usage: /btw <question>") {
		t.Fatalf("/btw without a question error = %v", err)
	}
}

func TestBtwCommandRequiresSideQuestioner(t *testing.T) {
	if _, err := testService().ExecuteResult(11, "/btw why?"); err == nil {
		t.Fatal("expected /btw to fail without a registered side questioner")
	}
}

func TestBtwCommandIsAdvertised(t *testing.T) {
	if !slices.Contains(Names(), "btw") {
		t.Fatal("Names() omits /btw")
	}
	if !strings.Contains(helpText, "/btw <question>") {
		t.Fatal("help omits /btw usage")
	}
}

func TestEditResendsPreviousUserMessageFromItsParent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}, &store.ChatMessage{}, &store.MessageAttachment{}); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	project := store.Project{Name: "default"}
	if err := db.Create(&project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	sessions := session.New(db)
	sess := store.Session{ProjectID: project.ID, Settings: datatypes.NewJSONType(store.SessionSettings{})}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatalf("create session: %v", err)
	}
	messages, err := sessions.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "answer one"},
		{Role: "user", Content: "second"},
		{Role: "assistant", Content: "answer two"},
	})
	if err != nil {
		t.Fatalf("append messages: %v", err)
	}
	service := testService()
	service.sessions = sessions

	result, err := service.ExecuteResult(sess.ID, "/edit replacement text")
	if err != nil {
		t.Fatalf("edit latest: %v", err)
	}
	if result.Edit == nil || result.Edit.Text != "replacement text" || result.Edit.ParentLeafID == nil || *result.Edit.ParentLeafID != messages[1].ID {
		t.Fatalf("latest edit = %#v, want parent %d", result.Edit, messages[1].ID)
	}

	result, err = service.ExecuteResult(sess.ID, "/edit 2 replacement first")
	if err != nil {
		t.Fatalf("edit second latest: %v", err)
	}
	if result.Edit == nil || result.Edit.Text != "replacement first" || result.Edit.ParentLeafID != nil {
		t.Fatalf("second latest edit = %#v, want root parent", result.Edit)
	}

	result, err = service.ExecuteResult(sess.ID, "/edit 2026 plan")
	if err == nil || result.Edit != nil || !strings.Contains(err.Error(), "user message 2026") {
		t.Fatalf("numeric first argument should be a distance: result %#v, err %v", result.Edit, err)
	}
}

func TestValidateKindNameUsesPublishedRegistry(t *testing.T) {
	service := testService()
	if err := validateKindName(service, KindIdentity, "updated"); err == nil {
		t.Fatal("expected unpublished identity to be rejected")
	}
	service.registries.Publish(&registry.Registry{
		Identities: map[string]registry.Identity{"updated": {Name: "updated"}},
	})
	if err := validateKindName(service, KindIdentity, "updated"); err != nil {
		t.Fatalf("expected published identity to be accepted: %v", err)
	}
}

func TestSaveConciergeSettingsPersistsConciergeAndSettings(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	project := store.Project{Name: "default"}
	if err := db.Create(&project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	sess := store.Session{
		ProjectID:       project.ID,
		SourceConcierge: "default",
		Settings:        datatypes.NewJSONType(store.SessionSettings{Identity: "Default"}),
	}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatalf("create session: %v", err)
	}

	service := &Service{db: db, registries: registry.NewStore(&registry.Registry{})}
	wantSettings := store.SessionSettings{Identity: "Rose"}
	if err := service.saveConciergeSettings(&sess, "rose-initial", wantSettings); err != nil {
		t.Fatalf("save concierge settings: %v", err)
	}

	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if reloaded.SourceConcierge != "rose-initial" {
		t.Fatalf("source concierge = %q, want %q", reloaded.SourceConcierge, "rose-initial")
	}
	if reloaded.Settings.Data().Identity != "Rose" {
		t.Fatalf("identity = %q, want %q", reloaded.Settings.Data().Identity, "Rose")
	}
}

func TestFirstAvailableConciergeUsesProjectOrderAndSkipsMissing(t *testing.T) {
	project := store.Project{AvailableConciergeList: []string{"deleted", "rose-initial", "default"}}
	concierges := map[string]registry.Concierge{
		"default":      {Name: "default"},
		"rose-initial": {Name: "rose-initial", Identity: "Rose"},
	}

	got, ok := firstAvailableConcierge(project, concierges)
	if !ok || got.Name != "rose-initial" {
		t.Fatalf("firstAvailableConcierge() = (%q, %v), want (%q, true)", got.Name, ok, "rose-initial")
	}
}

func TestFirstAvailableConciergeRejectsProjectWithoutRegisteredConcierge(t *testing.T) {
	project := store.Project{AvailableConciergeList: []string{"deleted"}}
	if _, ok := firstAvailableConcierge(project, map[string]registry.Concierge{}); ok {
		t.Fatal("expected no available registered concierge")
	}
}

func TestSwitchProjectCanApproveConciergeSwitch(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	currentProject := store.Project{Name: "current", AvailableConciergeList: []string{"default"}}
	targetProject := store.Project{Name: "lifespace", AvailableConciergeList: []string{"rose-initial"}}
	if err := db.Create(&currentProject).Error; err != nil {
		t.Fatalf("create current project: %v", err)
	}
	if err := db.Create(&targetProject).Error; err != nil {
		t.Fatalf("create target project: %v", err)
	}
	sess := store.Session{
		ProjectID:       currentProject.ID,
		SourceConcierge: "default",
		Settings:        datatypes.NewJSONType(store.SessionSettings{Identity: "Default"}),
	}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatalf("create session: %v", err)
	}
	projects, err := project.New(db, t.TempDir())
	if err != nil {
		t.Fatalf("create project service: %v", err)
	}
	interactions := interaction.NewManager()
	service := &Service{
		db: db, projects: projects, interactions: interactions,
		interactionControls: interaction.LocalControls(interactions),
		registries: registry.NewStore(&registry.Registry{Concierges: map[string]registry.Concierge{
			"default":      {Name: "default", Identity: "Default"},
			"rose-initial": {Name: "rose-initial", Identity: "Rose"},
		}}),
		lastList: map[uint]map[Kind][]string{}, cancels: map[uint]cancelRegistration{},
	}
	events := make(chan interaction.Event, 1)
	ctx := interaction.WithReporter(context.Background(), func(event interaction.Event) { events <- event })

	type commandResult struct {
		result Result
		err    error
	}
	done := make(chan commandResult, 1)
	go func() {
		result, executeErr := service.ExecuteResultContext(ctx, sess.ID, "/switch project lifespace")
		done <- commandResult{result: result, err: executeErr}
	}()

	event := <-events
	if !strings.Contains(event.Request.Details, `"rose-initial"`) {
		t.Fatalf("approval details = %q, want rose-initial", event.Request.Details)
	}
	if err := interactions.Respond(sess.ID, true); err != nil {
		t.Fatalf("approve switch: %v", err)
	}
	got := <-done
	if got.err != nil {
		t.Fatalf("switch project: %v", got.err)
	}
	if !strings.Contains(got.result.Response, `project "lifespace"`) {
		t.Fatalf("response = %q", got.result.Response)
	}

	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if reloaded.ProjectID != targetProject.ID || reloaded.SourceConcierge != "rose-initial" || reloaded.Settings.Data().Identity != "Rose" {
		t.Fatalf("session after switch = project %d, concierge %q, identity %q", reloaded.ProjectID, reloaded.SourceConcierge, reloaded.Settings.Data().Identity)
	}
}

func TestFirstUnavailableRequiresConciergeCapability(t *testing.T) {
	if got := firstUnavailable([]string{"basic", "optional"}, []string{"basic"}); got != "optional" {
		t.Fatalf("firstUnavailable() = %q, want optional", got)
	}
	if got := firstUnavailable([]string{"basic"}, []string{"basic", "optional"}); got != "" {
		t.Fatalf("firstUnavailable() rejected available capability %q", got)
	}
}

func TestResolveNameUsesExplicitListReference(t *testing.T) {
	service := testService()
	service.lastList[7] = map[Kind][]string{KindProject: {"first", "second"}, KindConcierge: {"default"}}

	got, err := service.resolveName(7, KindProject, "#2")
	if err != nil || got != "second" {
		t.Fatalf("resolve #2: got %q, err %v", got, err)
	}
	got, err = service.resolveName(7, KindProject, "2")
	if err != nil || got != "second" {
		t.Fatalf("resolve bare 2: got %q, err %v", got, err)
	}
	got, err = service.resolveName(7, KindConcierge, "1")
	if err != nil || got != "default" {
		t.Fatalf("resolve bare 1: got %q, err %v", got, err)
	}
	got, err = service.resolveName(7, KindProject, "123")
	if err != nil || got != "123" {
		t.Fatalf("numeric literal name without matching list item: got %q, err %v", got, err)
	}
}

func TestResolveSessionIDDistinguishesOrdinalsFromStableIDs(t *testing.T) {
	service := testService()
	service.lastList[7] = map[Kind][]string{KindSession: {"42", "99"}}

	got, err := service.resolveSessionID(7, "2")
	if err != nil || got != 99 {
		t.Fatalf("resolve session ordinal: got %d, err %v", got, err)
	}
	got, err = service.resolveSessionID(7, "#42")
	if err != nil || got != 42 {
		t.Fatalf("resolve stable session ID: got %d, err %v", got, err)
	}
	if _, err := service.resolveSessionID(7, "42"); err == nil {
		t.Fatal("bare session ID must not bypass the latest session list")
	}
	if _, err := service.resolveSessionID(7, "3"); err == nil {
		t.Fatal("out-of-range session ordinal must be rejected")
	}
}

func TestSessionListItemsUseTitleLabelAndStableID(t *testing.T) {
	items := sessionListItems([]store.Session{
		{ID: 42, ProjectID: 1, Project: store.Project{Name: "alpha"}, Title: "Release checklist"},
		{ID: 43, ProjectID: 2, Project: store.Project{Name: "beta"}},
	}, 42)
	if got := items[0]; got.name != "42" || got.label != "* Release checklist (#42)" || got.group != "alpha" {
		t.Fatalf("unexpected titled session item: %#v", got)
	}
	if got := items[1]; got.name != "43" || got.label != "Session #43" || got.group != "beta" {
		t.Fatalf("unexpected untitled session item: %#v", got)
	}
}

func TestSessionListItemsGroupsProjectsByLatestSession(t *testing.T) {
	items := sessionListItems([]store.Session{
		{ID: 30, ProjectID: 2, Project: store.Project{Name: "beta"}},
		{ID: 20, ProjectID: 1, Project: store.Project{Name: "alpha"}},
		{ID: 10, ProjectID: 2, Project: store.Project{Name: "beta"}},
	}, 0)

	got := []string{items[0].name, items[1].name, items[2].name}
	want := []string{"30", "10", "20"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("grouped session order = %v, want %v", got, want)
	}

	wantOutput := "beta:\n1. Session #30\n2. Session #10\nalpha:\n3. Session #20\n"
	if gotOutput := formatList(KindSession, items); gotOutput != wantOutput {
		t.Fatalf("formatted session list = %q, want %q", gotOutput, wantOutput)
	}
}

func TestMarkActiveItemsMarksAllEnabledNamesWithoutChangingOrdinals(t *testing.T) {
	items := markActiveItems(namedItems([]string{"first", "second", "third"}), []string{"first", "third"})

	if got := formatList(KindPlugin, items); got != "1. * first\n2. second\n3. * third\n" {
		t.Fatalf("formatted active list = %q", got)
	}
	if items[0].name != "first" || items[2].name != "third" {
		t.Fatalf("active markers changed list names: %#v", items)
	}
}

func TestSwitchSessionIsNotAdvertisedOrSupported(t *testing.T) {
	if strings.Contains(helpText, "identity|concierge|session|project") {
		t.Fatal("help still advertises a server-side session switch")
	}
}

func TestCommandNamesAndHelpShareDefinitions(t *testing.T) {
	for _, name := range Names() {
		if !strings.Contains(helpText, "/"+name) {
			t.Fatalf("help omits registered command %q", name)
		}
	}
}

func TestParseArchiveArgumentDefaultsToFalse(t *testing.T) {
	for _, test := range []struct {
		args    []string
		want    bool
		wantErr bool
	}{
		{args: nil, want: false},
		{args: []string{"false"}, want: false},
		{args: []string{"true"}, want: true},
		{args: []string{"TRUE"}, wantErr: true},
		{args: []string{"1"}, wantErr: true},
		{args: []string{"true", "false"}, wantErr: true},
	} {
		got, err := parseArchiveArgument("new", test.args)
		if (err != nil) != test.wantErr {
			t.Fatalf("parseArchiveArgument(%v) error = %v, wantErr %v", test.args, err, test.wantErr)
		}
		if err == nil && got != test.want {
			t.Fatalf("parseArchiveArgument(%v) = %v, want %v", test.args, got, test.want)
		}
	}
}

func TestParseHistoryCount(t *testing.T) {
	for _, test := range []struct {
		args    []string
		want    int
		wantErr bool
	}{
		{args: nil, want: 1},
		{args: []string{"3"}, want: 3},
		{args: []string{"0"}, wantErr: true},
		{args: []string{"nope"}, wantErr: true},
		{args: []string{"1", "2"}, wantErr: true},
		{args: []string{"21"}, wantErr: true},
	} {
		got, err := parseHistoryCount("last", test.args)
		if (err != nil) != test.wantErr || (err == nil && got != test.want) {
			t.Fatalf("parseHistoryCount(%v) = %d, %v; want %d, wantErr %v", test.args, got, err, test.want, test.wantErr)
		}
	}
}

func TestReverseReplayedPreservesChronologicalOrder(t *testing.T) {
	messages := []ReplayedMessage{{Content: "newest"}, {Content: "older"}}
	reverseReplayed(messages)
	if messages[0].Content != "older" || messages[1].Content != "newest" {
		t.Fatalf("unexpected replay order: %#v", messages)
	}
}

func TestInteractAutomaticApprovalCommands(t *testing.T) {
	service := testService()
	service.interactions = interaction.NewManager()
	service.SetInteractionControls(interaction.LocalControls(service.interactions))

	if _, err := service.Execute(7, "/interact "+interactionAutoApprove); err != nil {
		t.Fatalf("enable automatic approval: %v", err)
	}
	if !service.AutoApprove(7) {
		t.Fatal("automatic approval should be enabled")
	}
	if service.AutoApprove(8) {
		t.Fatal("automatic approval should remain scoped to its session")
	}
	if _, err := service.Execute(7, "/interact "+interactionCancelAutoApprove); err != nil {
		t.Fatalf("cancel automatic approval: %v", err)
	}
	if service.AutoApprove(7) {
		t.Fatal("automatic approval should be disabled")
	}
	if _, err := service.Execute(7, "/interact auto-deny"); err == nil {
		t.Fatal("deprecated automatic approval command should be rejected")
	}
}

func TestSetAutoApproveSeedsSessionPolicy(t *testing.T) {
	service := testService()
	service.interactions = interaction.NewManager()
	service.SetInteractionControls(interaction.LocalControls(service.interactions))

	if err := service.SetAutoApprove(7, true); err != nil {
		t.Fatalf("set automatic approval: %v", err)
	}
	if !service.AutoApprove(7) {
		t.Fatal("a seeded session should start with automatic approval enabled")
	}
	if service.AutoApprove(8) {
		t.Fatal("automatic approval should remain scoped to its session")
	}

	if err := service.SetAutoApprove(7, false); err != nil {
		t.Fatalf("unset automatic approval: %v", err)
	}
	if service.AutoApprove(7) {
		t.Fatal("automatic approval should be disabled again")
	}

	// Seeding must stay safe for callers without an interaction manager, such
	// as tests that build the service without one.
	if err := (&Service{}).SetAutoApprove(9, true); err != nil {
		t.Fatalf("seed without interaction manager: %v", err)
	}
}

func TestCancelRegistrationCannotBeRemovedByOlderTurn(t *testing.T) {
	service := testService()
	firstID := service.RegisterCancel(4, func() {})
	secondCanceled := false
	secondID := service.RegisterCancel(4, func() { secondCanceled = true })

	service.UnregisterCancel(4, firstID)
	if got := service.stop(4); got != "Stopping current task." {
		t.Fatalf("unexpected stop response: %q", got)
	}
	if !secondCanceled {
		t.Fatal("older turn removed the current cancellation registration")
	}
	service.UnregisterCancel(4, secondID)
	if _, ok := service.cancels[4]; ok {
		t.Fatal("current cancellation registration was not removed")
	}
}

func TestRegisterCancelReturnsMonotonicIDs(t *testing.T) {
	service := testService()
	first := service.RegisterCancel(1, context.CancelFunc(func() {}))
	second := service.RegisterCancel(1, context.CancelFunc(func() {}))
	if second <= first {
		t.Fatalf("registration IDs are not monotonic: %d then %d", first, second)
	}
}

type fakeTasks struct{ stopped uint }

func (*fakeTasks) List(uint) ([]store.ToolTask, error) {
	return []store.ToolTask{{ID: 3, Tool: "shell", Status: store.ToolTaskRunning, Arguments: `{"command":"make"}`, StartedAt: time.Now()}}, nil
}
func (f *fakeTasks) Stop(_, taskID uint) error {
	f.stopped = taskID
	return nil
}

func TestTasksCommand(t *testing.T) {
	service := testService()
	if _, err := service.ExecuteResult(9, "/tasks"); err == nil {
		t.Fatal("expected /tasks to fail without a task service")
	}
	tasks := &fakeTasks{}
	service.SetTasks(tasks)
	result, err := service.ExecuteResult(9, "/tasks")
	if err != nil || !strings.Contains(result.Response, "#3 shell - running") || !strings.Contains(result.Response, "make") {
		t.Fatalf("/tasks = %q, %v", result.Response, err)
	}
	if _, err := service.ExecuteResult(9, "/tasks stop #3"); err != nil || tasks.stopped != 3 {
		t.Fatalf("stopped %d, %v", tasks.stopped, err)
	}
	for _, text := range []string{"/tasks stop", "/tasks stop x", "/tasks kill 3"} {
		if _, err := service.ExecuteResult(9, text); err == nil {
			t.Errorf("%q succeeded", text)
		}
	}
}
