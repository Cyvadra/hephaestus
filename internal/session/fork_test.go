package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/store"
)

// Clients read null as a missing list, so a fork must keep empty lists empty.
func TestCopySettingsKeepsEmptyLists(t *testing.T) {
	encoded, err := json.Marshal(copySettings(store.SessionSettings{Impressions: []string{}, ToolGroups: []string{}, Plugins: []string{}}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "null") {
		t.Fatalf("settings = %s", encoded)
	}
}
