package command

import (
	"testing"

	"github.com/Cyvadra/hephaestus/internal/interaction"
)

func TestInteractRoutesOwnerControls(t *testing.T) {
	local, owner := interaction.NewManager(), interaction.NewManager()
	s := testService()
	s.interactions = local
	controls := interaction.LocalControls(owner)
	var approved bool
	controls.RespondPermission = func(id uint, requestID uint64, yes bool) error {
		if id != 7 || requestID != 0 {
			t.Fatalf("session %d request %d", id, requestID)
		}
		approved = yes
		return nil
	}
	s.SetInteractionControls(controls)
	for _, arg := range []string{"auto-approve", "cancel-auto-approve", "approve"} {
		if _, err := s.interact(7, []string{arg}); err != nil {
			t.Fatal(err)
		}
		if arg == "auto-approve" && !owner.AutoApprove(7) {
			t.Fatal("owner not enabled")
		}
		if arg == "cancel-auto-approve" && owner.AutoApprove(7) {
			t.Fatal("owner not disabled")
		}
	}
	if !approved || local.AutoApprove(7) {
		t.Fatal("controls did not route exclusively to owner")
	}
}
