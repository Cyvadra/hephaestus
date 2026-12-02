package tools

import "regexp"

// shellDenyPatterns is a small tripwire against a few highly destructive or
// delegating shell invocations, NOT a security boundary. This platform runs
// for a single trusted local user, and any pattern list can be bypassed
// (e.g. via `python -c ...` or by rephrasing the command), so the list only
// catches the most common foot-guns and must never be relied on to protect
// against untrusted users. Matched commands require user confirmation when
// they run through the interactive agent pipeline.
//
// Current patterns (case-insensitive) are intentionally few:
//   - host-affecting commands: shutdown, reboot, poweroff, sudo
//   - fork bombs, e.g. `:(){ :|:& };:`
//   - pipe-to-shell delegation: curl|wget|nc|ncat ... | sh|bash|zsh|dash|cmd|powershell
var shellDenyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(shutdown|reboot|poweroff|sudo)\b`),
	regexp.MustCompile(`:\(\)\s*\{.*\};\s*:`), // fork bomb
	regexp.MustCompile(`(?i)\b(curl|wget|nc|ncat)\b.*\|\s*(sh|bash|zsh|dash|cmd|powershell)\b`),
}

type forbiddenRule struct {
	pattern *regexp.Regexp
	reason  string
}

const (
	rootScanReason   = "expansive scan of the root filesystem is forbidden; narrow the search to a specific directory"
	rootRemoveReason = "recursive removal of the root filesystem is forbidden"
	forkBombReason   = "fork bomb is forbidden"
	infDeviceReason  = "unbounded read of infinite device is forbidden; use head or dd with an explicit byte/count limit"
	blockDevReason   = "direct block device formatting or overwrite is forbidden"
)

// shellForbiddenRules hard-blocks wasteful or catastrophic shell invocations
// (such as root filesystem scans like `find /`) before confirmation or
// execution, even when auto-approve is enabled. Like shellDenyPatterns, this
// is a tripwire for common foot-guns rather than a security sandbox.
var shellForbiddenRules = []forbiddenRule{
	{regexp.MustCompile(`(?i)\bfind\b[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`(?i)\b(?:fd|fdfind)\b[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`(?i)\brg\b[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`(?i)\bgrep\b[^;|&]*(?:-[a-zA-Z]*[rR]|--recursive)[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`\bls\b[^;|&]*(?:-[a-zA-Z]*R|--recursive)[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`(?i)\bdu\b[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`(?i)\btree\b[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootScanReason},
	{regexp.MustCompile(`\brm\b[^;|&]*(?:-[a-zA-Z]*[rR]|--recursive)[^;|&]*\s+/\*?(?:$|[\s;|&)>])`), rootRemoveReason},
	{regexp.MustCompile(`:\(\)\s*\{.*\};\s*:`), forkBombReason},
	{regexp.MustCompile(`(?i)\bcat\b[^;|&]*\s+/dev/(?:zero|random|urandom)\b`), infDeviceReason},
	{regexp.MustCompile(`(?i)(?:\bdd\b[^;|&]*\bof=/dev/(?:sd|nvme|hd|vd|xvd|disk)[^\s;|&]*|\bmkfs(?:\.[a-z0-9]+)?\b)`), blockDevReason},
}

// forbiddenCommand reports whether command is hard-blocked by policy,
// returning a human-readable reason for the rejection.
func forbiddenCommand(command string) (bool, string) {
	for _, rule := range shellForbiddenRules {
		if rule.pattern.MatchString(command) {
			return true, rule.reason
		}
	}
	return false, ""
}

// deniedCommand reports whether command trips the deny policy, returning
// the matching pattern for diagnostics.
func deniedCommand(command string) (bool, string) {
	for _, pattern := range shellDenyPatterns {
		if pattern.MatchString(command) {
			return true, pattern.String()
		}
	}
	return false, ""
}
