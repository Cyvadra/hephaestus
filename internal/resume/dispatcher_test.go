package resume

import (
	"path/filepath"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/subagent"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestFormatNotifications(t *testing.T) {
	got := subagent.FormatNotifications([]agent.Notification{
		{ID: 1, Text: "a"},
		{ID: 2, Text: "b"},
	})
	want := "a\n\nb"
	if got != want {
		t.Fatalf("FormatNotifications = %q, want %q", got, want)
	}
}

func TestLimited(t *testing.T) {
	const (
		ok     = store.ChatRunSucceeded
		failed = store.ChatRunFailed
	)
	type run struct {
		kind   store.ChatRunKind
		status store.ChatRunStatus
	}
	resume := func(statuses ...store.ChatRunStatus) (runs []run) {
		for _, status := range statuses {
			runs = append(runs, run{store.ChatRunSubagentResume, status})
		}
		return runs
	}
	human := run{store.ChatRunMessage, ok}
	for _, test := range []struct {
		name string
		max  int
		runs []run
		want bool
	}{
		{"unlimited by default", 0, resume(ok, ok, ok, ok, ok, ok), false},
		{"repeated failures stop", 0, resume(ok, failed, failed, failed), true},
		{"cancellations stop", 0, resume(store.ChatRunCancelled, store.ChatRunCancelled, store.ChatRunCancelled), true},
		{"a success clears failures", 0, resume(failed, failed, ok, failed), false},
		{"configured limit reached", 5, resume(ok, ok, ok, ok, ok), true},
		{"below configured limit", 5, resume(ok, ok, ok, ok), false},
		{"another turn resets the count", 2, append(append(resume(ok, ok), human), resume(ok)...), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "resume.db")), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AutoMigrate(&store.ChatRun{}); err != nil {
				t.Fatal(err)
			}
			for _, r := range test.runs {
				if err := db.Create(&store.ChatRun{SessionID: 1, ProjectID: 1, Kind: r.kind, Status: r.status}).Error; err != nil {
					t.Fatal(err)
				}
			}
			d := &Dispatcher{db: db}
			d.SetMaxResumes(test.max)
			got, err := d.limited(1)
			if err != nil || got != test.want {
				t.Fatalf("limited = %v, %v; want %v", got, err, test.want)
			}
		})
	}
}

type quietSource struct{ released []uint }

func (*quietSource) ClaimNotifications(uint) ([]agent.Notification, error) {
	return []agent.Notification{{ID: 5, Text: "cancelled", Quiet: true}}, nil
}
func (s *quietSource) ReleaseNotifications(ids []uint) error {
	s.released = append(s.released, ids...)
	return nil
}
func (*quietSource) PendingSessionIDs() ([]uint, error) { return nil, nil }

func TestQuietNotificationsStartNoTurn(t *testing.T) {
	source := &quietSource{}
	// Without services, starting a turn would panic.
	New(nil, nil, source, nil, nil).Deliver(7)
	if len(source.released) != 1 || source.released[0] != 5 {
		t.Fatalf("released = %v", source.released)
	}
}
