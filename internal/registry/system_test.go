package registry

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func newSystemTestService(t *testing.T) (*Service, *Store) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(Models()...); err != nil {
		t.Fatal(err)
	}
	store := NewStore(emptyRegistry())
	service, err := NewService(db, store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return service, store
}

func TestEnablingProviderSwitchesWithinProtocol(t *testing.T) {
	t.Setenv("HEPHAESTUS_TEST_API_KEY", "secret")
	service, store := newSystemTestService(t)
	var published int
	store.OnPublish(func(*Registry) { published++ })
	for _, p := range []*LLMProvider{
		{Name: "a", Enabled: true, Protocol: "anthropic", BaseURL: "https://a.example/", APIKeyEnv: "HEPHAESTUS_TEST_API_KEY"},
		{Name: "local", Enabled: true, Protocol: "openai", BaseURL: "http://127.0.0.1:1/v1"},
		{Name: "b", Enabled: true, Protocol: "anthropic", BaseURL: "https://b.example"},
	} {
		if err := service.Create(KindLLMProvider, p); err != nil {
			t.Fatal(err)
		}
	}
	var enabled []string
	for _, p := range store.Current().EnabledLLMProviders() {
		enabled = append(enabled, p.Name)
	}
	if strings.Join(enabled, ",") != "b,local" || published != 3 {
		t.Fatalf("enabled = %v, published = %d", enabled, published)
	}
	if a := store.Current().LLMProviders["a"]; a.BaseURL != "https://a.example" || a.Models == nil {
		t.Fatalf("not normalized: %+v", a)
	}
}

func TestProviderValidation(t *testing.T) {
	service, _ := newSystemTestService(t)
	valid := LLMProvider{Name: "p", Protocol: "anthropic", BaseURL: "https://a.example"}
	for name, edit := range map[string]func(*LLMProvider){
		"protocol":                   func(p *LLMProvider) { p.Protocol = "other" },
		"no url":                     func(p *LLMProvider) { p.BaseURL = "" },
		"scheme":                     func(p *LLMProvider) { p.BaseURL = "file:///etc/passwd" },
		"url credentials":            func(p *LLMProvider) { p.BaseURL = "https://u:p@a.example" },
		"jwt secret":                 func(p *LLMProvider) { p.APIKeyEnv = "HEPHAESTUS_JWT_SECRET" },
		"password":                   func(p *LLMProvider) { p.APIKeyEnv = "HEPHAESTUS_AUTH_PASSWORD" },
		"foreign variable":           func(p *LLMProvider) { p.APIKeyEnv = "AWS_API_KEY" },
		"unset key":                  func(p *LLMProvider) { p.Enabled, p.APIKeyEnv = true, "HEPHAESTUS_UNSET_API_KEY" },
		"models on openai":           func(p *LLMProvider) { p.Protocol, p.Models = "openai", []string{"m"} },
		"deepseek needs key":         func(p *LLMProvider) { p.Protocol = "deepseek" },
		"anthropic with /v1":         func(p *LLMProvider) { p.BaseURL = "https://a.example/v1/" },
		"default model on anthropic": func(p *LLMProvider) { p.DefaultModel = "m" },
		"deepseek with /v1": func(p *LLMProvider) {
			p.Protocol, p.BaseURL, p.APIKeyEnv = "deepseek", "https://a.example/v1/", "HEPHAESTUS_UNSET_API_KEY"
		},
	} {
		p := valid
		edit(&p)
		if err := service.Create(KindLLMProvider, &p); err == nil || !strings.HasPrefix(err.Error(), "registry:") {
			t.Errorf("%s: err = %v, want a registry error", name, err)
		}
	}
	// A disabled provider may be prepared before its key exists.
	p := valid
	p.APIKeyEnv = "HEPHAESTUS_UNSET_API_KEY"
	if err := service.Create(KindLLMProvider, &p); err != nil {
		t.Fatal(err)
	}
}

func TestProviderKeyFoundUnderEitherName(t *testing.T) {
	const name, former = "HEPHAESTUS_DEFAULT_ANTHROPIC_API_KEY", "HEPHAESTUS_ANTHROPIC_API_KEY"
	for set, named := range map[string]string{name: former, former: name} {
		t.Run(named, func(t *testing.T) {
			t.Setenv(named, "")
			t.Setenv(set, "secret")
			service, _ := newSystemTestService(t)
			p := &LLMProvider{Name: "p", Enabled: true, Protocol: "anthropic", BaseURL: "https://a.example", APIKeyEnv: named}
			if err := service.Create(KindLLMProvider, p); err != nil || p.APIKey() != "secret" {
				t.Fatalf("key = %q, err = %v", p.APIKey(), err)
			}
			t.Setenv(named, "own")
			if p.APIKey() != "own" {
				t.Fatalf("named variable does not win: %q", p.APIKey())
			}
		})
	}
}

func TestNewSystemRecordNamesAreTrimmed(t *testing.T) {
	service, store := newSystemTestService(t)
	if err := service.Create(KindClaudeCodeProfile, &ClaudeCodeProfile{Name: " work "}); err != nil {
		t.Fatal(err)
	}
	if err := service.Create(KindLLMProvider, &LLMProvider{Name: " p ", Protocol: "openai", BaseURL: "http://x"}); err != nil {
		t.Fatal(err)
	}
	reg := store.Current()
	if _, ok := reg.ClaudeCodeProfiles["work"]; !ok {
		t.Errorf("profiles = %v", reg.ClaudeCodeProfiles)
	}
	if _, ok := reg.LLMProviders["p"]; !ok {
		t.Errorf("providers = %v", reg.LLMProviders)
	}
	if err := service.Create(KindClaudeCodeProfile, &ClaudeCodeProfile{Name: "work "}); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate after trimming: %v", err)
	}
}

func TestClaudeCodeProfiles(t *testing.T) {
	service, store := newSystemTestService(t)
	settings := filepath.Join(t.TempDir(), "work.json")
	missing := &ClaudeCodeProfile{Name: "work", SettingsPath: settings, IsDefault: true}
	if err := service.Create(KindClaudeCodeProfile, missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing settings file: %v", err)
	}
	if err := os.WriteFile(settings, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := service.Create(KindClaudeCodeProfile, missing); err != nil {
		t.Fatal(err)
	}
	if err := service.Create(KindClaudeCodeProfile, &ClaudeCodeProfile{Name: "bad", DefaultModel: "x", Models: []string{"y"}}); err == nil {
		t.Fatal("unlisted default model accepted")
	}
	if err := service.Create(KindClaudeCodeProfile, &ClaudeCodeProfile{Name: "home", IsDefault: true}); err != nil {
		t.Fatal(err)
	}
	profiles := store.Current().ClaudeCodeProfiles
	if profiles["work"].IsDefault || !profiles["home"].IsDefault {
		t.Fatalf("default did not move: %+v", profiles)
	}
	// Loading must not depend on the file, or removing it would block startup.
	if err := os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDatabase(service.db); err != nil {
		t.Fatalf("load without settings file: %v", err)
	}
}

func TestLoadKeepsLatestOfDuplicateActiveRecords(t *testing.T) {
	service, _ := newSystemTestService(t)
	at := func(minutes int) RecordTimestamps {
		when := time.Now().Add(time.Duration(minutes) * time.Minute)
		return RecordTimestamps{CreatedAt: when, UpdatedAt: when}
	}
	for i, name := range []string{"a", "b", "c"} {
		stamp := at([]int{1, 3, 2}[i])
		if err := service.db.Create(&LLMProvider{RecordTimestamps: stamp, Name: name, Enabled: true, Protocol: "openai", BaseURL: "http://x"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := service.db.Create(&ClaudeCodeProfile{RecordTimestamps: stamp, Name: name, IsDefault: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	reg, err := LoadDatabase(service.db)
	if err != nil {
		t.Fatal(err)
	}
	if enabled := reg.EnabledLLMProviders(); len(enabled) != 1 || enabled[0].Name != "b" {
		t.Errorf("enabled = %+v", enabled)
	}
	for name, profile := range reg.ClaudeCodeProfiles {
		if profile.IsDefault != (name == "b") {
			t.Errorf("profile %s default = %v", name, profile.IsDefault)
		}
	}
}
