package registry

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/Cyvadra/hephaestus/internal/fsutil"
)

// LLMProvider protocols. Model routing has one slot per protocol, so at most
// one provider of each may be enabled.
const (
	ProtocolDeepSeek  = "deepseek"
	ProtocolOpenAI    = "openai"
	ProtocolAnthropic = "anthropic"
)

// LLMProvider is a model backend. While enabled it replaces the one the
// environment configures for the same protocol.
type LLMProvider struct {
	RecordTimestamps

	Name        string `json:"name" gorm:"primaryKey;size:255"`
	Description string `json:"description" gorm:"type:text"`
	Enabled     bool   `json:"enabled"`
	Protocol    string `json:"protocol" gorm:"size:32"`
	// BaseURL may be empty only for deepseek, meaning its official API.
	BaseURL string `json:"base_url" gorm:"type:text"`
	// APIKeyEnv names the environment variable holding the key. The key
	// itself is never stored, because configuration records are returned
	// verbatim by the API.
	APIKeyEnv string `json:"api_key_env" gorm:"size:255"`
	// Workspace and Models apply to anthropic only. Models replaces model
	// discovery for servers without a models endpoint.
	Workspace string   `json:"workspace" gorm:"size:255"`
	Models    []string `json:"models" gorm:"serializer:json;type:jsonb"`
	// DefaultModel applies to deepseek only. It serves requests that name no
	// model: internal calls such as compression, and identities without a
	// preferred model. Empty means DeepSeek's own default, which other servers
	// may not offer.
	DefaultModel string `json:"default_model" gorm:"size:255"`
}

// ClaudeCodeProfile is a named setup for new Claude Code sessions.
type ClaudeCodeProfile struct {
	RecordTimestamps

	Name        string `json:"name" gorm:"primaryKey;size:255"`
	Description string `json:"description" gorm:"type:text"`
	// SettingsPath is the settings JSON passed to the CLI as --settings. Only
	// the path is stored, since such files often contain API keys. Empty
	// leaves the CLI's own settings sources in charge.
	SettingsPath string `json:"settings_path" gorm:"type:text"`
	// DefaultModel is used when a run names no model; empty means the CLI's
	// default. Models, when non-empty, are the only models a run may name.
	DefaultModel string   `json:"default_model" gorm:"size:255"`
	Models       []string `json:"models" gorm:"serializer:json;type:jsonb"`
	// IsDefault selects the profile for runs that name none.
	IsDefault bool `json:"is_default"`
}

// ExpandedSettingsPath returns SettingsPath with a leading ~/ expanded.
func (p ClaudeCodeProfile) ExpandedSettingsPath() (string, error) {
	return fsutil.ExpandHome(p.SettingsPath)
}

// apiKeyEnvPattern limits which variables a provider may send to its base
// URL, so that a record cannot leak the login password, the JWT secret or the
// database URL.
var apiKeyEnvPattern = regexp.MustCompile(`^HEPHAESTUS_([A-Z0-9_]+_)?API_KEY$`)

// renamedAPIKeyEnvs maps the key variables that gained DEFAULT_ in their names
// to their former names.
var renamedAPIKeyEnvs = map[string]string{
	"HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY":    "HEPHAESTUS_DEEPSEEK_API_KEY",
	"HEPHAESTUS_DEFAULT_LOCAL_MODEL_API_KEY": "HEPHAESTUS_LOCAL_MODEL_API_KEY",
	"HEPHAESTUS_DEFAULT_ANTHROPIC_API_KEY":   "HEPHAESTUS_ANTHROPIC_API_KEY",
}

// APIKey returns the value of the variable APIKeyEnv names, or "" when unset.
// A renamed variable is found under either name, so that a record keeps
// working whether or not .env has been migrated.
func (p LLMProvider) APIKey() string {
	if p.APIKeyEnv == "" {
		return ""
	}
	if key := strings.TrimSpace(os.Getenv(p.APIKeyEnv)); key != "" {
		return key
	}
	for name, former := range renamedAPIKeyEnvs {
		switch p.APIKeyEnv {
		case name:
			return strings.TrimSpace(os.Getenv(former))
		case former:
			return strings.TrimSpace(os.Getenv(name))
		}
	}
	return ""
}

// trimNewName trims the name of a record about to be created. Existing names
// are left alone: they are the keys their records are found by.
func trimNewName(value any) {
	switch v := value.(type) {
	case *LLMProvider:
		v.Name = strings.TrimSpace(v.Name)
	case *ClaudeCodeProfile:
		v.Name = strings.TrimSpace(v.Name)
	}
}

func normalizeLLMProvider(v *LLMProvider) error {
	v.Protocol = strings.ToLower(strings.TrimSpace(v.Protocol))
	v.BaseURL = strings.TrimRight(strings.TrimSpace(v.BaseURL), "/")
	v.APIKeyEnv = strings.TrimSpace(v.APIKeyEnv)
	v.Workspace = strings.TrimSpace(v.Workspace)
	v.DefaultModel = strings.TrimSpace(v.DefaultModel)
	v.Models = trimmedUnique(v.Models)

	switch v.Protocol {
	case ProtocolDeepSeek, ProtocolOpenAI, ProtocolAnthropic:
	default:
		return fmt.Errorf("registry: llm provider %q protocol must be deepseek, openai or anthropic", v.Name)
	}
	if v.BaseURL == "" {
		if v.Protocol != ProtocolDeepSeek {
			return fmt.Errorf("registry: llm provider %q requires a base URL", v.Name)
		}
	} else if u, err := url.Parse(v.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("registry: llm provider %q base URL must be a plain http or https URL without credentials", v.Name)
	}
	if v.APIKeyEnv == "" {
		if v.Protocol == ProtocolDeepSeek {
			return fmt.Errorf("registry: llm provider %q requires an API key variable", v.Name)
		}
	} else if !apiKeyEnvPattern.MatchString(v.APIKeyEnv) {
		return fmt.Errorf("registry: llm provider %q API key variable must be named HEPHAESTUS_..._API_KEY", v.Name)
	}
	if v.Protocol != ProtocolAnthropic && (v.Workspace != "" || len(v.Models) > 0) {
		return fmt.Errorf("registry: llm provider %q: workspace and models apply to the anthropic protocol only", v.Name)
	}
	if v.Protocol != ProtocolDeepSeek && v.DefaultModel != "" {
		return fmt.Errorf("registry: llm provider %q: the default model applies to the deepseek protocol only", v.Name)
	}
	return nil
}

// checkLLMProvider rejects a save that could not work.
func checkLLMProvider(v *LLMProvider) error {
	// Interrupted replies continue through <base URL>/beta/chat/completions,
	// where the base URL excludes a trailing /anthropic.
	if v.Protocol == ProtocolDeepSeek && strings.HasSuffix(v.BaseURL, "/v1") {
		return fmt.Errorf("registry: llm provider %q: a deepseek base URL must not end in /v1, because the /beta route is resolved under it; use the openai protocol for servers without /beta", v.Name)
	}
	if v.Protocol == ProtocolAnthropic && strings.HasSuffix(v.BaseURL, "/v1") {
		return fmt.Errorf("registry: llm provider %q: an anthropic base URL must not end in /v1, because /v1 is added to it", v.Name)
	}
	if v.Enabled && v.APIKeyEnv != "" && v.APIKey() == "" {
		return fmt.Errorf("registry: llm provider %q: %s is not set; add it to .env and restart, or save the provider disabled", v.Name, v.APIKeyEnv)
	}
	return nil
}

func normalizeClaudeCodeProfile(v *ClaudeCodeProfile) error {
	v.SettingsPath = strings.TrimSpace(v.SettingsPath)
	v.DefaultModel = strings.TrimSpace(v.DefaultModel)
	v.Models = trimmedUnique(v.Models)
	if v.DefaultModel != "" && len(v.Models) > 0 && !slices.Contains(v.Models, v.DefaultModel) {
		return fmt.Errorf("registry: claude code profile %q default model %q must be one of its models", v.Name, v.DefaultModel)
	}
	return nil
}

// checkClaudeCodeProfile rejects a save whose settings file is unusable.
func checkClaudeCodeProfile(v *ClaudeCodeProfile) error {
	if v.SettingsPath == "" {
		return nil
	}
	path, err := v.ExpandedSettingsPath()
	if err != nil {
		return fmt.Errorf("registry: claude code profile %q settings path: %w", v.Name, err)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("registry: claude code profile %q settings path must be absolute or start with ~/", v.Name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("registry: claude code profile %q settings file: %w", v.Name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("registry: claude code profile %q settings path is not a file", v.Name)
	}
	return nil
}

func trimmedUnique(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

// deactivateSiblings makes saving an active record switch to it: enabling a
// provider disables the others of its protocol, and a new default profile
// replaces the previous one, all in the caller's transaction.
func deactivateSiblings(tx *gorm.DB, value any) error {
	switch v := value.(type) {
	case *LLMProvider:
		if v.Enabled {
			return tx.Model(&LLMProvider{}).
				Where("name <> ? AND protocol = ? AND enabled = ?", v.Name, v.Protocol, true).
				Update("enabled", false).Error
		}
	case *ClaudeCodeProfile:
		if v.IsDefault {
			return tx.Model(&ClaudeCodeProfile{}).
				Where("name <> ? AND is_default = ?", v.Name, true).
				Update("is_default", false).Error
		}
	}
	return nil
}

// EnabledLLMProviders returns the enabled providers in name order.
func (r *Registry) EnabledLLMProviders() []LLMProvider {
	var out []LLMProvider
	for _, name := range sortedMapKeys(r.LLMProviders) {
		if provider := r.LLMProviders[name]; provider.Enabled {
			out = append(out, provider)
		}
	}
	return out
}

// SortedClaudeCodeProfiles returns every profile in name order.
func (r *Registry) SortedClaudeCodeProfiles() []ClaudeCodeProfile {
	out := make([]ClaudeCodeProfile, 0, len(r.ClaudeCodeProfiles))
	for _, name := range sortedMapKeys(r.ClaudeCodeProfiles) {
		out = append(out, r.ClaudeCodeProfiles[name])
	}
	return out
}

// resolveActiveDuplicates keeps only the most recently saved of several enabled
// providers of one protocol, or of several default profiles. Service never
// commits such records, but rows edited directly in the database must not keep
// the process from starting. Saving any of them corrects the database.
func (r *Registry) resolveActiveDuplicates() {
	providers := r.EnabledLLMProviders()
	slices.SortStableFunc(providers, func(a, b LLMProvider) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	kept := map[string]string{} // protocol to provider name
	for _, provider := range providers {
		winner, dup := kept[provider.Protocol]
		if !dup {
			kept[provider.Protocol] = provider.Name
			continue
		}
		log.Printf("registry: llm providers %q and %q are both enabled for protocol %s; using %q", winner, provider.Name, provider.Protocol, winner)
		provider.Enabled = false
		r.LLMProviders[provider.Name] = provider
	}

	profiles := slices.DeleteFunc(r.SortedClaudeCodeProfiles(), func(p ClaudeCodeProfile) bool { return !p.IsDefault })
	slices.SortStableFunc(profiles, func(a, b ClaudeCodeProfile) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	for index, profile := range profiles {
		if index == 0 {
			continue
		}
		log.Printf("registry: claude code profiles %q and %q are both the default; using %q", profiles[0].Name, profile.Name, profiles[0].Name)
		profile.IsDefault = false
		r.ClaudeCodeProfiles[profile.Name] = profile
	}
}
