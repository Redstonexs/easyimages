package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSetDefaultsSetsSiteIcon(t *testing.T) {
	cfg := &Config{}
	setDefaults(cfg)

	if cfg.SiteIcon != "/favicon.ico" {
		t.Fatalf("SiteIcon = %q, want /favicon.ico", cfg.SiteIcon)
	}
}

func TestSetDefaultsAddsLocalStorageSource(t *testing.T) {
	cfg := &Config{}
	setDefaults(cfg)

	if cfg.DefaultStorageSource != "local" {
		t.Fatalf("DefaultStorageSource = %q", cfg.DefaultStorageSource)
	}
	source, ok := cfg.StorageSourceByID("")
	if !ok || source.ID != "local" || source.Type != "local" {
		t.Fatalf("default source = %+v, ok=%v", source, ok)
	}
}

func TestDefaultConfigEnablesPrivateUploadMode(t *testing.T) {
	cfg := getDefaultConfig()

	if cfg.MustLogin != 1 {
		t.Fatalf("MustLogin = %d, want 1", cfg.MustLogin)
	}
}

func TestSetDefaultsFallsBackWhenCapIsIncomplete(t *testing.T) {
	// Selecting Cap without a reachable instance must degrade to the builtin
	// captcha rather than leaving login unprotected.
	newCap := func() *Config {
		return &Config{
			Captcha:        1,
			CaptchaType:    3,
			CapInstanceURL: "https://cap.example.com",
			CapSiteKey:     "a1b2c3d4e5",
			CapSecretKey:   "sk-x",
		}
	}

	cases := map[string]func(*Config){
		"no instance": func(c *Config) { c.CapInstanceURL = "" },
		"no site key": func(c *Config) { c.CapSiteKey = "" },
		"no secret":   func(c *Config) { c.CapSecretKey = "" },
	}
	for name, drop := range cases {
		cfg := newCap()
		drop(cfg)
		setDefaults(cfg)
		if cfg.CaptchaType != 0 {
			t.Errorf("%s: captcha type = %d, want 0 (builtin fallback)", name, cfg.CaptchaType)
		}
	}

	complete := newCap()
	setDefaults(complete)
	if complete.CaptchaType != 3 {
		t.Errorf("fully configured Cap was downgraded to type %d", complete.CaptchaType)
	}
}

func TestConfigUpdateDoesNotMutateLiveConfigWhenSaveFails(t *testing.T) {
	t.Chdir(t.TempDir())
	// Create a regular file at "config" so Save("config/config.json") fails.
	if err := os.WriteFile("config", []byte("blocker"), 0644); err != nil {
		t.Fatalf("create blocker file: %v", err)
	}

	cfg := &Config{
		Title:                "Original",
		MustLogin:            1,
		DefaultStorageSource: "local",
		StorageSources:       []StorageSourceConfig{{ID: "local", Name: "本地存储", Type: "local", Enabled: true}},
	}

	err := Update(cfg, func(next *Config) error {
		next.Title = "Updated"
		next.MustLogin = 0
		next.StorageSources = append(next.StorageSources, StorageSourceConfig{ID: "s3-1", Type: "s3", Enabled: true})
		return nil
	})
	if err == nil {
		t.Fatal("Update() error = nil, want save failure")
	}
	if cfg.Title != "Original" || cfg.MustLogin != 1 || len(cfg.StorageSources) != 1 {
		t.Fatalf("live config was mutated after failed save: %+v", cfg)
	}
}

func TestConfigUpdateAndSnapshotConcurrentRace(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("config", 0755); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}

	cfg := &Config{
		Title:                "v0",
		MustLogin:            1,
		DefaultStorageSource: "local",
		StorageSources:       []StorageSourceConfig{{ID: "local", Name: "本地存储", Type: "local", Enabled: true}},
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					snap := Snapshot(cfg)
					_ = snap.Title
					_ = snap.MustLogin
					_ = len(snap.StorageSources)
					if len(snap.StorageSources) > 0 {
						_ = snap.StorageSources[0].ID
					}
				}
			}
		}()
	}

	for i := 1; i <= 25; i++ {
		err := Update(cfg, func(next *Config) error {
			next.Title = fmt.Sprintf("v%d", i)
			next.MustLogin = i % 2
			next.StorageSources = append(next.StorageSources[:1], StorageSourceConfig{
				ID:      fmt.Sprintf("s3-%d", i),
				Type:    "s3",
				Enabled: true,
			})
			return nil
		})
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Update(%d) error = %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	final := Snapshot(cfg)
	if final.Title != "v25" || len(final.StorageSources) != 2 {
		t.Fatalf("final snapshot = %+v, want Title=v25 and 2 storage sources", final)
	}
	if cfg.Title != "v0" {
		t.Fatalf("base cfg was mutated in place: Title=%q", cfg.Title)
	}
}

func TestHasInstalledOrCustomizedGoConfigIgnoresInstallLock(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("config", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("config", "install.lock"), []byte("installed"), 0644); err != nil {
		t.Fatal(err)
	}
	if HasInstalledOrCustomizedGoConfig() {
		t.Fatal("HasInstalledOrCustomizedGoConfig() = true with only install.lock, want false")
	}

	if err := Save(getDefaultConfig()); err != nil {
		t.Fatal(err)
	}
	if HasInstalledOrCustomizedGoConfig() {
		t.Fatal("HasInstalledOrCustomizedGoConfig() = true with default config.json + install.lock, want false")
	}

	for name, mutate := range map[string]func(*Config){
		"custom domain":   func(c *Config) { c.Domain = "https://img.example.com" },
		"custom user":     func(c *Config) { c.User = "alice" },
		"custom password": func(c *Config) { c.Password = "$2a$10$customhash" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := getDefaultConfig()
			mutate(cfg)
			if err := Save(cfg); err != nil {
				t.Fatal(err)
			}
			if !HasInstalledOrCustomizedGoConfig() {
				t.Fatalf("HasInstalledOrCustomizedGoConfig() = false for %s, want true", name)
			}
		})
	}
}
