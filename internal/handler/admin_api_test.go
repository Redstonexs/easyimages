package handler

import (
	"bytes"
	"easyimage/config"
	"easyimage/internal/middleware"
	"easyimage/internal/service"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestAdminConfigFromConfigDoesNotExposeSecrets(t *testing.T) {
	cfg := &config.Config{
		Title:              "EasyImage",
		Password:           "secret-password-hash",
		User:               "admin",
		HideKey:            "hide-secret",
		TurnstileSiteKey:   "site-key",
		TurnstileSecretKey: "secret-key",
		RecaptchaSecretKey: "recaptcha-secret",
	}

	payload := adminConfigFromConfig(cfg)
	if payload.TurnstileSiteKey != "site-key" {
		t.Fatalf("TurnstileSiteKey = %q", payload.TurnstileSiteKey)
	}
	if !payload.TurnstileSecretSet || !payload.RecaptchaSecretSet {
		t.Fatal("secret presence flags were not set")
	}
	if payload.SiteIcon != cfg.SiteIcon {
		t.Fatalf("SiteIcon = %q, want %q", payload.SiteIcon, cfg.SiteIcon)
	}
}

func TestIndexRedirectsAnonymousToLoginWhenPrivateModeEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/", Index(&config.Config{MustLogin: 1}))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusFound)
	}
	if location := w.Header().Get("Location"); location != "/admin/index?redirect=%2F" {
		t.Fatalf("Location = %q, want login redirect", location)
	}
}

func TestSafeLoginRedirectRejectsExternalTargets(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: "/admin/manager"},
		{name: "relative", raw: "/", want: "/"},
		{name: "absolute url", raw: "https://evil.example/", want: "/admin/manager"},
		{name: "scheme relative", raw: "//evil.example/", want: "/admin/manager"},
		{name: "backslash", raw: "/\\evil", want: "/admin/manager"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := safeLoginRedirect(tt.raw, "/admin/manager"); got != tt.want {
				t.Fatalf("safeLoginRedirect(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestValidateAdminStorageSourcesAcceptsExistingS3Secret(t *testing.T) {
	existing := []config.StorageSourceConfig{{ID: "s3-main", Type: "s3", S3AccessKeySecret: "old-secret"}}
	payloads := []adminStorageSourcePayload{
		{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
		{
			ID:            "s3-main",
			Name:          "S3 主源",
			Type:          "s3",
			Enabled:       true,
			S3Region:      "us-east-1",
			S3Bucket:      "images",
			S3AccessKeyID: "access-key",
		},
	}

	if err := validateAdminStorageSources(existing, payloads, "s3-main"); err != nil {
		t.Fatalf("validateAdminStorageSources() error = %v", err)
	}

	merged := mergeAdminStorageSources(existing, payloads)
	if len(merged) != 2 {
		t.Fatalf("merged length = %d, want 2", len(merged))
	}
	if merged[1].S3AccessKeySecret != "old-secret" {
		t.Fatalf("S3AccessKeySecret = %q, want preserved secret", merged[1].S3AccessKeySecret)
	}
}

func TestValidateAdminStorageSourcesRejectsInvalidDefault(t *testing.T) {
	payloads := []adminStorageSourcePayload{
		{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
		{ID: "s3-main", Name: "S3 主源", Type: "s3", Enabled: false},
	}

	err := validateAdminStorageSources(nil, payloads, "s3-main")
	if err == nil || !strings.Contains(err.Error(), "默认上传源") {
		t.Fatalf("validateAdminStorageSources() error = %v, want invalid default error", err)
	}
}

func TestAdminSiteIconUploadRejectsUnsafeSVG(t *testing.T) {
	tmp := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("change working directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(oldWd); err != nil {
			t.Fatalf("restore working directory: %v", err)
		}
	})

	req := siteIconUploadRequest(t, "evil.svg", `<svg onload="alert(1)"></svg>`)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	AdminSiteIconUploadAPI(&config.Config{Title: "EasyImage", SiteIcon: "/favicon.ico"})(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
	if _, err := os.Stat(filepath.Join("config", "site-icon", "favicon.svg")); !os.IsNotExist(err) {
		t.Fatalf("unsafe SVG was saved, stat error = %v", err)
	}
}

func TestAdminSiteIconUploadSavesIconAndConfig(t *testing.T) {
	tmp := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("change working directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(oldWd); err != nil {
			t.Fatalf("restore working directory: %v", err)
		}
	})
	if err := os.MkdirAll("config", 0755); err != nil {
		t.Fatalf("create config dir: %v", err)
	}

	cfg := &config.Config{Title: "EasyImage", SiteIcon: "/favicon.ico"}
	req := siteIconUploadRequest(t, "favicon.png", "png-bytes")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	AdminSiteIconUploadAPI(cfg)(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.HasPrefix(config.Snapshot(cfg).SiteIcon, "/favicon.ico?v=") {
		t.Fatalf("SiteIcon = %q, want cache-busted favicon URL", config.Snapshot(cfg).SiteIcon)
	}
	if _, err := os.Stat(filepath.Join("config", "site-icon", "favicon.png")); err != nil {
		t.Fatalf("uploaded icon was not saved: %v", err)
	}
	if _, err := os.Stat(filepath.Join("config", "config.json")); err != nil {
		t.Fatalf("config was not saved: %v", err)
	}
}

func siteIconUploadRequest(t *testing.T, filename, content string) *http.Request {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("icon", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest("POST", "/admin/api/site-icon", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestAdminFilerPayloadReturnsEmptyDirsForLeafDirectory(t *testing.T) {
	tmp := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("change working directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(oldWd); err != nil {
			t.Fatalf("restore working directory: %v", err)
		}
	})

	leafDir := filepath.Join("i", "2026", "06", "05")
	if err := os.MkdirAll(leafDir, 0755); err != nil {
		t.Fatalf("create leaf dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(leafDir, "leaf.jpg"), []byte("x"), 0644); err != nil {
		t.Fatalf("write image: %v", err)
	}

	req := httptest.NewRequest("GET", "/admin/api/filer?path=/i/2026/06/05/", nil)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	payload, err := adminFilerPayload(c, &config.Config{Path: "/i/", Domain: "https://img.example.com"})
	if err != nil {
		t.Fatalf("adminFilerPayload() error = %v", err)
	}
	if payload.Dirs == nil {
		t.Fatal("Dirs is nil, want empty slice")
	}
	if len(payload.Dirs) != 0 {
		t.Fatalf("Dirs length = %d, want 0", len(payload.Dirs))
	}
	if len(payload.Files) != 1 {
		t.Fatalf("Files length = %d, want 1", len(payload.Files))
	}
}

func TestAdminConfigSaveUpdatesAndPreservesCaptchaSecretsAndTrimsDomain(t *testing.T) {
	cfg := &config.Config{
		Domain:             "https://old.example.com",
		TurnstileSecretKey: "existing-ts-secret",
		RecaptchaSecretKey: "existing-rc-secret",
		CompressRatio:      80,
		WaterPosition:      9,
	}

	applyAdminConfigPayload(cfg, adminConfigPayload{
		Domain:           "https://img.example.com/",
		ImageURL:         "https://cdn.example.com///",
		CompressRatio:    150,
		WaterPosition:    4,
		TurnstileSiteKey: "ts-site",
		RecaptchaSiteKey: "rc-site",
	})

	if cfg.Domain != "https://img.example.com" || cfg.ImageURL != "https://cdn.example.com" {
		t.Fatalf("trimmed origins = %q / %q", cfg.Domain, cfg.ImageURL)
	}
	if cfg.CompressRatio != 100 || cfg.WaterPosition != 4 {
		t.Fatalf("CompressRatio=%d WaterPosition=%d", cfg.CompressRatio, cfg.WaterPosition)
	}
	if cfg.TurnstileSecretKey != "existing-ts-secret" || cfg.RecaptchaSecretKey != "existing-rc-secret" {
		t.Fatal("existing secrets were overwritten by empty payload values")
	}

	applyAdminConfigPayload(cfg, adminConfigPayload{
		TurnstileSecretKey: "new-ts-secret",
		RecaptchaSecretKey: "new-rc-secret",
	})
	if cfg.TurnstileSecretKey != "new-ts-secret" || cfg.RecaptchaSecretKey != "new-rc-secret" {
		t.Fatal("explicit secret updates were not applied")
	}
	if payload := adminConfigFromConfig(cfg); !payload.TurnstileSecretSet || !payload.RecaptchaSecretSet || payload.TurnstileSecretKey != "" {
		t.Fatalf("secret leaked or flags missing: %+v", payload)
	}
}

func TestFilerRedirectsToWorkspaceFilesTab(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/admin/filer", Filer(&config.Config{}))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/filer", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusFound)
	}
	if got := w.Header().Get("Location"); got != "/admin/workspace?tab=files" {
		t.Fatalf("Location = %q, want /admin/workspace?tab=files", got)
	}
}

func TestAdminConfigSaveFailureDoesNotMutateLiveConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	// Blocking "config" with a regular file makes config.Save fail cleanly.
	if err := os.WriteFile("config", []byte("not-a-dir"), 0644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		Title:                "Before",
		MustLogin:            1,
		DefaultStorageSource: "local",
		StorageSources: []config.StorageSourceConfig{
			{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
		},
	}

	body := `{"title":"After","mustLogin":0,"default_storage_source":"local","storage_sources":[{"id":"local","name":"本地存储","type":"local","enabled":true}]}`
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/config", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	AdminConfigSaveAPI(cfg)(c)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d, body = %s", w.Code, http.StatusInternalServerError, w.Body.String())
	}
	if cfg.Title != "Before" || cfg.MustLogin != 1 {
		t.Fatalf("live config was mutated after failed save: Title=%q MustLogin=%d", cfg.Title, cfg.MustLogin)
	}
}

func TestDeleteByHashDeletesS3ImageEvenWhenRecycleEnabled(t *testing.T) {
	t.Chdir(t.TempDir())

	var deletedPath string
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		deletedPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer s3Server.Close()

	cfg := &config.Config{
		Path:         "/i/",
		Domain:       "https://img.example.com",
		Password:     "test-password-hash",
		ImageRecycle: 1,
		StorageSources: []config.StorageSourceConfig{
			{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
			{
				ID:                "s3-main",
				Name:              "S3",
				Type:              "s3",
				Enabled:           true,
				S3Endpoint:        s3Server.URL,
				S3Region:          "auto",
				S3Bucket:          "images",
				S3AccessKeyID:     "ak",
				S3AccessKeySecret: "sk",
				S3ForcePathStyle:  true,
			},
		},
	}

	const relPath = "/i/2026/06/05/remote.jpg"
	service.SaveImageMetadataWithStorage(
		relPath, "remote.jpg", 123, "web",
		time.Date(2026, 6, 5, 10, 0, 0, 0, time.UTC),
		"s3-main", "s3", "2026/06/05/remote.jpg",
		s3Server.URL+"/images/2026/06/05/remote.jpg",
		s3Server.URL+"/images/2026/06/05/remote.jpg",
	)

	hash := service.EncryptHash(relPath, cfg.Password)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/app/del_hash", DeleteByHash(cfg))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/app/del_hash?hash="+hash, nil)
	r.ServeHTTP(w, req)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("resp = %+v, want code 200", resp)
	}
	if deletedPath != "/images/2026/06/05/remote.jpg" {
		t.Fatalf("S3 DELETE path = %q, want /images/2026/06/05/remote.jpg", deletedPath)
	}
	if _, ok := service.FindImageMetadata(relPath); ok {
		t.Fatal("metadata still exists after S3 delete by hash")
	}
}

func TestValidateAdminStorageSourcesRejectsAutoRegionForDefaultAWS(t *testing.T) {
	for _, region := range []string{"", "auto", "AUTO"} {
		payloads := []adminStorageSourcePayload{
			{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
			{
				ID:                "aws-main",
				Name:              "AWS S3",
				Type:              "s3",
				Enabled:           true,
				S3Region:          region,
				S3Bucket:          "images",
				S3AccessKeyID:     "ak",
				S3AccessKeySecret: "sk",
			},
		}
		if err := validateAdminStorageSources(nil, payloads, "local"); err == nil {
			t.Fatalf("expected error for AWS default endpoint with region %q", region)
		}
	}

	// Custom endpoint (e.g. Cloudflare R2) may keep "auto" or omit region.
	customPayloads := []adminStorageSourcePayload{
		{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
		{
			ID:                "r2-main",
			Name:              "R2",
			Type:              "s3",
			Enabled:           true,
			S3Endpoint:        "https://account.r2.cloudflarestorage.com",
			S3Region:          "auto",
			S3Bucket:          "images",
			S3AccessKeyID:     "ak",
			S3AccessKeySecret: "sk",
		},
	}
	if err := validateAdminStorageSources(nil, customPayloads, "r2-main"); err != nil {
		t.Fatalf("custom endpoint with auto region failed: %v", err)
	}
}

func TestInstallActionRejectsOverlongOrEmptyPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for name, password := range map[string]string{
		"empty":         "",
		"over 72 bytes": strings.Repeat("a", 73),
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.MkdirAll("config", 0755); err != nil {
				t.Fatalf("mkdir config: %v", err)
			}

			cfg := &config.Config{
				Domain:   "http://127.0.0.1:8080",
				User:     "admin",
				Password: "default-sha256-hash",
			}

			form := url.Values{
				"domain":   {"https://img.example.com"},
				"user":     {"root"},
				"password": {password},
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/install/", strings.NewReader(form.Encode()))
			c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			InstallAction(cfg)(c)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
			}
			if _, err := os.Stat(filepath.Join("config", "config.json")); !os.IsNotExist(err) {
				t.Fatalf("config.json should not be created on rejected password, stat err = %v", err)
			}
			if snap := config.Snapshot(cfg); snap.Password != "default-sha256-hash" || snap.User != "admin" {
				t.Fatalf("config should remain untouched after failed install: %+v", snap)
			}
		})
	}
}

func TestConcurrentConfigSaveAndMiddlewareReads(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("config", 0755); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{
		Title:                "Initial",
		Domain:               "https://img.example.com",
		MustLogin:            0,
		HotlinkProtect:       1,
		HotlinkDomains:       "example.com",
		DefaultStorageSource: "local",
		StorageSources: []config.StorageSourceConfig{
			{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
		},
	}

	checkLogin := middleware.CheckLogin(cfg)
	hotlink := middleware.HotlinkProtection(cfg)
	getConfig := AdminConfigAPI(cfg)
	saveConfig := AdminConfigSaveAPI(cfg)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					c.Request = httptest.NewRequest(http.MethodGet, "/app/upload", nil)
					checkLogin(c)

					w2 := httptest.NewRecorder()
					c2, _ := gin.CreateTestContext(w2)
					c2.Request = httptest.NewRequest(http.MethodGet, "/i/test.png", nil)
					c2.Request.Header.Set("Referer", "https://example.com/post")
					hotlink(c2)

					w3 := httptest.NewRecorder()
					c3, _ := gin.CreateTestContext(w3)
					c3.Request = httptest.NewRequest(http.MethodGet, "/admin/api/config", nil)
					getConfig(c3)
				}
			}
		}()
	}

	for i := 1; i <= 15; i++ {
		body := fmt.Sprintf(
			`{"title":"T%d","mustLogin":%d,"hotlink_protect":1,"hotlink_domains":"example.com,site%d.test","default_storage_source":"local","storage_sources":[{"id":"local","name":"本地存储","type":"local","enabled":true}]}`,
			i, i%2, i,
		)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/config", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		saveConfig(c)
		if w.Code != http.StatusOK {
			close(stop)
			wg.Wait()
			t.Fatalf("save %d status = %d, body = %s", i, w.Code, w.Body.String())
		}
	}
	close(stop)
	wg.Wait()

	if snap := config.Snapshot(cfg); snap.Title != "T15" || snap.MustLogin != 1 {
		t.Fatalf("final snapshot = %+v", snap)
	}
}

func TestAdminDeleteDelDirRejectsStorageRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("i", "keep"), 0755); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{Path: "/i/"}

	for _, target := range []string{"./", ".", "/i/", "/i/./"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		body := fmt.Sprintf(`{"url":%q,"mode":"delDir"}`, target)
		c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/delete", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		AdminDelete(cfg)(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("delDir(%q) status = %d, want 400; body = %s", target, w.Code, w.Body.String())
		}
	}
	if _, err := os.Stat(filepath.Join("i", "keep")); err != nil {
		t.Fatalf("storage root contents were deleted: %v", err)
	}
}

func TestInstallActionRejectsCustomizedConfigWithoutLock(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("config", 0755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Domain:   "https://already.example.com",
		User:     "admin",
		Password: "$2a$10$existingbcryptpasswordhashvalue",
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	form := url.Values{
		"domain":   {"https://attacker.example.com"},
		"user":     {"evil"},
		"password": {"new-password"},
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/install/", strings.NewReader(form.Encode()))
	c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	InstallAction(cfg)(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("InstallAction() status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
}

func TestInstallActionPersistsConfigWithoutLockAndBlocksReinstall(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("config", 0755); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		Domain:   "http://127.0.0.1:8080",
		User:     "admin",
		Password: "default-sha256-hash",
	}
	r := gin.New()
	r.POST("/install/", InstallAction(cfg))

	form := url.Values{
		"domain":   {"https://img.example.com"},
		"user":     {"root"},
		"password": {"strong-password-123"},
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/install/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("first InstallAction() status = %d, want 302; body = %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join("config", "config.json")); err != nil {
		t.Fatalf("expected config.json to be created: %v", err)
	}
	if _, err := os.Stat(filepath.Join("config", "install.lock")); !os.IsNotExist(err) {
		t.Fatalf("install.lock should not be created, stat err = %v", err)
	}

	// Second install attempt must be rejected with 403.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/install/", strings.NewReader(form.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("second InstallAction() status = %d, want 403; body = %s", w2.Code, w2.Body.String())
	}
}
