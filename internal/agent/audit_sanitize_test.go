package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// Postgres jsonb rejects \u0000, so audit arguments must have NULs stripped
// at every depth, including map keys.
func TestSanitizeAuditValueStripsNUL(t *testing.T) {
	args := map[string]any{
		"command": "printf 'a\x00b'",
		"nested":  map[string]any{"k\x00": []any{"x\x00", 1.0}},
	}
	encoded, err := json.Marshal(sanitizeAuditValue(args))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `\u0000`) {
		t.Fatalf("NUL survived: %s", encoded)
	}
	if args["command"] != "printf 'a\x00b'" {
		t.Fatal("input was mutated")
	}
}
