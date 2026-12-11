package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"easyimage/config"
	"easyimage/internal/imageutil"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestGetFileListLimited(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"001.jpg", "002.png", "003.gif", "note.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0755); err != nil {
		t.Fatalf("create nested dir: %v", err)
	}

	tests := []struct {
		name      string
		pattern   string
		sortOrder int
		limit     int
		wantFiles []string
		wantTotal int
	}{
		{
			name:      "limited ascending keeps total count",
			pattern:   filepath.Join(dir, "*.jpg"),
			sortOrder: 0,
			limit:     1,
			wantFiles: []string{"001.jpg"},
			wantTotal: 1,
		},
		{
			name:      "limited all image-like glob",
			pattern:   filepath.Join(dir, "*.*"),
			sortOrder: 0,
			limit:     2,
			wantFiles: []string{"001.jpg", "002.png"},
			wantTotal: 4,
		},
		{
			name:      "descending returns newest names first",
			pattern:   filepath.Join(dir, "*.*"),
			sortOrder: 1,
			limit:     2,
			wantFiles: []string{"note.txt", "003.gif"},
			wantTotal: 4,
		},
		{
			name:      "zero limit returns all",
			pattern:   filepath.Join(dir, "*.*"),
			sortOrder: 0,
			limit:     0,
			wantFiles: []string{"001.jpg", "002.png", "003.gif", "note.txt"},
			wantTotal: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotFiles, gotTotal := GetFileListLimited(tt.pattern, tt.sortOrder, tt.limit)
			if gotTotal != tt.wantTotal {
				t.Fatalf("total = %d, want %d", gotTotal, tt.wantTotal)
			}
			if !reflect.DeepEqual(gotFiles, tt.wantFiles) {
				t.Fatalf("files = %#v, want %#v", gotFiles, tt.wantFiles)
			}
		})
	}
}

func TestDeleteFileWithConfigCleansCompanionWebPAndThumb(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, rel := range []string{
		"i/2026/05/01/a.png",
		"i/webp/2026/05/01/a.webp",
		"i/cache/2026_05_01_a.png",
	} {
		if err := os.MkdirAll(filepath.Dir(rel), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rel, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &config.Config{
		Domain: "https://img.example.com",
		Path:   "/i/",
	}
	if err := DeleteFileWithConfig("https://img.example.com/i/2026/05/01/a.png", cfg); err != nil {
		t.Fatalf("DeleteFileWithConfig() error = %v", err)
	}

	for _, rel := range []string{
		"i/2026/05/01/a.png",
		"i/webp/2026/05/01/a.webp",
		"i/cache/2026_05_01_a.png",
	} {
		if _, err := os.Stat(rel); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, stat err = %v", rel, err)
		}
	}
}

func TestCollectDirStatsSkipsDotfilesAndNonImages(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		".gitkeep",
		"2026/05/01/.hidden.jpg",
		"2026/05/01/note.txt",
		"2026/05/01/photo.png",
		"webp/2026/05/01/photo.webp",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("1234"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	stats := CollectDirStats(dir)
	if stats.TotalFiles != 1 {
		t.Fatalf("TotalFiles = %d, want 1", stats.TotalFiles)
	}
	if stats.TotalSize != 4 {
		t.Fatalf("TotalSize = %d, want 4", stats.TotalSize)
	}
	if stats.ByExt[".png"] != 1 || len(stats.ByExt) != 1 {
		t.Fatalf("ByExt = %#v, want only .png:1", stats.ByExt)
	}
	if stats.DailyCounts["2026/05/01"] != 1 {
		t.Fatalf("DailyCounts = %#v, want 2026/05/01:1", stats.DailyCounts)
	}
}

func TestDeleteFileWithConfigDeletesCustomFolderS3AcrossMonths(t *testing.T) {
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
		Domain: "https://img.example.com",
		Path:   "/i/",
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

	// Store in a custom folder without YYYY/MM during a past month.
	const relPath = "/i/custom/archive.jpg"
	pastUpload := time.Date(2025, 1, 15, 8, 30, 0, 0, time.UTC)
	SaveImageMetadataWithStorage(
		relPath, "archive.jpg", 42, "web", pastUpload,
		"s3-main", "s3", "custom/archive.jpg",
		s3Server.URL+"/images/custom/archive.jpg",
		s3Server.URL+"/images/custom/archive.jpg",
	)
	if _, err := os.Stat(filepath.Join("admin", "logs", "metadata", "2025-01.json")); err != nil {
		t.Fatalf("expected metadata in 2025-01.json: %v", err)
	}

	if err := DeleteFileWithConfig(relPath, cfg); err != nil {
		t.Fatalf("DeleteFileWithConfig() error = %v", err)
	}
	if deletedPath != "/images/custom/archive.jpg" {
		t.Fatalf("S3 DELETE path = %q, want /images/custom/archive.jpg", deletedPath)
	}
	if _, ok := FindImageMetadata(relPath); ok {
		t.Fatal("custom-folder S3 metadata was not removed from past month file")
	}
}

func TestGenerateThumbnailSupportsLocalWebPAndCleansCache(t *testing.T) {
	t.Chdir(t.TempDir())

	// Minimal valid 4x4 lossless static WebP image.
	validWebP := []byte{
		0x52, 0x49, 0x46, 0x46, 0x1e, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50,
		0x56, 0x50, 0x38, 0x4c, 0x11, 0x00, 0x00, 0x00, 0x2f, 0x03, 0xc0, 0x00,
		0x00, 0x07, 0x50, 0xbc, 0x2a, 0xd4, 0xbc, 0xff, 0x81, 0x88, 0xe8, 0x7f,
		0x00, 0x00,
	}
	srcRel := filepath.Join("i", "2026", "06", "05", "sample.webp")
	if err := os.MkdirAll(filepath.Dir(srcRel), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(srcRel, validWebP, 0644); err != nil {
		t.Fatalf("write webp: %v", err)
	}

	cfg := &config.Config{
		Path:       "/i/",
		Domain:     "https://img.example.com",
		ThumbnailW: 64,
		ThumbnailH: 64,
	}

	thumbPath, err := GenerateThumbnail("/i/2026/06/05/sample.webp", cfg)
	if err != nil {
		t.Fatalf("GenerateThumbnail(webp) error = %v", err)
	}
	if !strings.HasSuffix(thumbPath, ".webp.png") {
		t.Fatalf("thumbPath = %q, want .webp.png suffix", thumbPath)
	}
	decoded, err := imageutil.Open(thumbPath)
	if err != nil {
		t.Fatalf("decode generated thumbnail: %v", err)
	}
	if decoded.Bounds().Dx() != 64 || decoded.Bounds().Dy() != 64 {
		t.Fatalf("thumbnail bounds = %v, want 64x64", decoded.Bounds())
	}

	// Second call hits cache.
	cachedPath, err := GenerateThumbnail("/i/2026/06/05/sample.webp", cfg)
	if err != nil || cachedPath != thumbPath {
		t.Fatalf("cached GenerateThumbnail() = (%q, %v), want %q", cachedPath, err, thumbPath)
	}

	// Deleting the original image cleans up the .webp.png cache file too.
	if err := DeleteFileWithConfig("/i/2026/06/05/sample.webp", cfg); err != nil {
		t.Fatalf("DeleteFileWithConfig(webp) error = %v", err)
	}
	if _, err := os.Stat(thumbPath); !os.IsNotExist(err) {
		t.Fatalf("expected thumbnail %s to be deleted, stat err = %v", thumbPath, err)
	}
}

func TestDeleteCustomFolderS3OnlyRemovesMatchedMonthMetadata(t *testing.T) {
	t.Chdir(t.TempDir())

	var deletedPaths []string
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		deletedPaths = append(deletedPaths, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer s3Server.Close()

	cfg := &config.Config{
		Domain: "https://img.example.com",
		Path:   "/i/",
		StorageSources: []config.StorageSourceConfig{
			{ID: "local", Name: "本地存储", Type: "local", Enabled: true},
			{
				ID: "s3-a", Name: "Bucket A", Type: "s3", Enabled: true,
				S3Endpoint: s3Server.URL, S3Region: "auto", S3Bucket: "bucket-a",
				S3AccessKeyID: "ak", S3AccessKeySecret: "sk", S3ForcePathStyle: true,
			},
			{
				ID: "s3-b", Name: "Bucket B", Type: "s3", Enabled: true,
				S3Endpoint: s3Server.URL, S3Region: "auto", S3Bucket: "bucket-b",
				S3AccessKeyID: "ak", S3AccessKeySecret: "sk", S3ForcePathStyle: true,
			},
		},
	}

	const relPath = "/i/custom/cat.jpg"
	SaveImageMetadataWithStorage(
		relPath, "cat.jpg", 10, "web", time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC),
		"s3-a", "s3", "custom/cat.jpg", s3Server.URL+"/bucket-a/custom/cat.jpg", "",
	)
	SaveImageMetadataWithStorage(
		relPath, "cat.jpg", 20, "web", time.Date(2025, 2, 10, 0, 0, 0, 0, time.UTC),
		"s3-b", "s3", "custom/cat.jpg", s3Server.URL+"/bucket-b/custom/cat.jpg", "",
	)

	// First delete removes newest match (2025-02 -> bucket-b) without erasing 2025-01 -> bucket-a.
	if err := DeleteFileWithConfig(relPath, cfg); err != nil {
		t.Fatalf("first DeleteFileWithConfig() error = %v", err)
	}
	if len(deletedPaths) != 1 || deletedPaths[0] != "/bucket-b/custom/cat.jpg" {
		t.Fatalf("deletedPaths = %v, want [/bucket-b/custom/cat.jpg]", deletedPaths)
	}
	remaining, month, ok := FindImageMetadataWithMonth(relPath)
	if !ok || month != "2025-01" || remaining.StorageSource != "s3-a" {
		t.Fatalf("remaining metadata = (%+v, %q, %v), want 2025-01 / s3-a intact", remaining, month, ok)
	}
}

func TestWebPAndWebPPngThumbnailsDoNotCollide(t *testing.T) {
	t.Chdir(t.TempDir())

	validWebP := []byte{
		0x52, 0x49, 0x46, 0x46, 0x1e, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50,
		0x56, 0x50, 0x38, 0x4c, 0x11, 0x00, 0x00, 0x00, 0x2f, 0x03, 0xc0, 0x00,
		0x00, 0x07, 0x50, 0xbc, 0x2a, 0xd4, 0xbc, 0xff, 0x81, 0x88, 0xe8, 0x7f,
		0x00, 0x00,
	}
	dir := filepath.Join("i", "2026", "06", "05")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	webpFile := filepath.Join(dir, "photo.webp")
	pngFile := filepath.Join(dir, "photo.webp.png")
	if err := os.WriteFile(webpFile, validWebP, 0644); err != nil {
		t.Fatalf("write webp: %v", err)
	}
	// Create a valid PNG named photo.webp.png in the same directory.
	img, err := imageutil.Open(webpFile)
	if err != nil {
		t.Fatalf("open webp: %v", err)
	}
	if err := imageutil.Save(img, pngFile, imageutil.EncodeOptions{}); err != nil {
		t.Fatalf("save photo.webp.png: %v", err)
	}

	cfg := &config.Config{Path: "/i/", Domain: "https://img.example.com", ThumbnailW: 32, ThumbnailH: 32}
	webpThumb, err := GenerateThumbnail("/i/2026/06/05/photo.webp", cfg)
	if err != nil {
		t.Fatalf("GenerateThumbnail(photo.webp) error = %v", err)
	}
	pngThumb, err := GenerateThumbnail("/i/2026/06/05/photo.webp.png", cfg)
	if err != nil {
		t.Fatalf("GenerateThumbnail(photo.webp.png) error = %v", err)
	}
	if webpThumb == pngThumb {
		t.Fatalf("thumbnail cache paths collided: %q", webpThumb)
	}

	// Deleting photo.webp must NOT delete photo.webp.png's cached thumbnail.
	if err := DeleteFileWithConfig("/i/2026/06/05/photo.webp", cfg); err != nil {
		t.Fatalf("DeleteFileWithConfig(photo.webp) error = %v", err)
	}
	if _, err := os.Stat(webpThumb); !os.IsNotExist(err) {
		t.Fatalf("expected webp thumbnail %s to be deleted", webpThumb)
	}
	if _, err := os.Stat(pngThumb); err != nil {
		t.Fatalf("expected photo.webp.png thumbnail %s to remain intact, err = %v", pngThumb, err)
	}
}

func TestMoveToRecyclePreservesS3MetadataInOtherMonths(t *testing.T) {
	t.Chdir(t.TempDir())

	const relPath = "/i/custom/shared.jpg"
	SaveImageMetadataWithStorage(
		relPath, "shared.jpg", 10, "web", time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC),
		"s3-a", "s3", "custom/shared.jpg", "https://bucket-a.example.test/custom/shared.jpg", "",
	)
	SaveImageMetadataWithStorage(
		relPath, "shared.jpg", 20, "web", time.Date(2025, 2, 10, 0, 0, 0, 0, time.UTC),
		"local", "local", "custom/shared.jpg", "", "",
	)

	if err := os.MkdirAll(filepath.Join("i", "custom"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("i", "custom", "shared.jpg"), []byte("local-data"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Domain: "https://img.example.com", Path: "/i/"}
	if err := MoveToRecycle(relPath, cfg); err != nil {
		t.Fatalf("MoveToRecycle() error = %v", err)
	}

	remaining, month, ok := FindImageMetadataWithMonth(relPath)
	if !ok || month != "2025-01" || remaining.StorageType != "s3" || remaining.StorageSource != "s3-a" {
		t.Fatalf("FindImageMetadataWithMonth() = (%+v, %q, %v), want 2025-01 / s3-a preserved", remaining, month, ok)
	}
}

func TestRecycleNameRoundTripWithUnderscoresAndUnicode(t *testing.T) {
	t.Chdir(t.TempDir())

	const rel = "a_b/中文_x.jpg"
	encoded := encodeRecycleName(rel)
	decoded, err := decodeRecycleName(encoded)
	if err != nil || decoded != rel {
		t.Fatalf("decodeRecycleName(%q) = (%q, %v), want %q", encoded, decoded, err, rel)
	}

	srcPath := filepath.Join("i", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(srcPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, []byte("pic"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Domain: "https://img.example.com", Path: "/i/"}
	if err := MoveToRecycle("/i/"+rel, cfg); err != nil {
		t.Fatalf("MoveToRecycle() error = %v", err)
	}
	if err := RestoreFromRecycle(encoded, cfg); err != nil {
		t.Fatalf("RestoreFromRecycle() error = %v", err)
	}
	if _, err := os.Stat(srcPath); err != nil {
		t.Fatalf("expected restored file at %s, err = %v", srcPath, err)
	}
}

func legacyEncryptCFBForTest(data, secret string) string {
	key, _ := deriveKey([]byte(secret), []byte("easyimage-url-encrypt"))
	block, _ := aes.NewCipher(key)
	ciphertext := make([]byte, aes.BlockSize+len(data))
	_, _ = io.ReadFull(rand.Reader, ciphertext[:aes.BlockSize])
	cipher.NewCFBEncrypter(block, ciphertext[:aes.BlockSize]).XORKeyStream(ciphertext[aes.BlockSize:], []byte(data))
	return base64.URLEncoding.EncodeToString(ciphertext)
}

func TestDeleteHashUsesAuthenticatedTokensAndHideKeyKeepsLegacyFallback(t *testing.T) {
	const secret = "test-secret"
	const path = "/i/2026/01/02/pic.jpg"

	token := EncryptHash(path, secret)
	if !strings.HasPrefix(token, "v2.") {
		t.Fatalf("EncryptHash() = %q, want v2. prefix", token)
	}
	got, err := DecryptHash(token, secret)
	if err != nil || got != path {
		t.Fatalf("DecryptHash(valid) = (%q, %v), want %q", got, err, path)
	}

	// Tamper with the token payload.
	tampered := token[:len(token)-2] + "AA"
	if tampered == token {
		tampered = token[:len(token)-2] + "BB"
	}
	if _, err := DecryptHash(tampered, secret); err == nil {
		t.Fatal("DecryptHash(tampered) = nil error, want rejection")
	}

	// Legacy CFB tokens must be rejected for deletion.
	legacyDelete := legacyEncryptCFBForTest(path, secret)
	if _, err := DecryptHash(legacyDelete, secret); err == nil {
		t.Fatal("DecryptHash(legacy CFB) = nil error, want rejection")
	}

	// HideKey accepts both v2 and legacy CFB tokens.
	v2Hide := EncryptHideKey(path, secret)
	if got, err := DecryptHideKey(v2Hide, secret); err != nil || got != path {
		t.Fatalf("DecryptHideKey(v2) = (%q, %v), want %q", got, err, path)
	}
	legacyHide := legacyEncryptCFBForTest(path, secret)
	if got, err := DecryptHideKey(legacyHide, secret); err != nil || got != path {
		t.Fatalf("DecryptHideKey(legacy CFB) = (%q, %v), want %q", got, err, path)
	}
}

func TestBuildUploadTargetProducesUniqueNamesWithinSameSecond(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := &config.Config{
		Path:        "/i/",
		StoragePath: "2026/12/11/",
		ImgName:     "date",
		Extensions:  "jpg,png",
	}
	src := config.StorageSourceConfig{ID: "local", Type: "local"}

	first, err := BuildUploadTarget("photo.jpg", cfg, src)
	if err != nil {
		t.Fatalf("first BuildUploadTarget() error = %v", err)
	}
	second, err := BuildUploadTarget("photo.jpg", cfg, src)
	if err != nil {
		t.Fatalf("second BuildUploadTarget() error = %v", err)
	}
	if first.RelativePath == second.RelativePath {
		t.Fatalf("BuildUploadTarget() collided on %q", first.RelativePath)
	}
}

func TestDeleteDirectoryWithConfigRejectsStorageRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("i", "keep"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Path: "/i/"}
	for _, rootTarget := range []string{"/i/", "/i", "/i/."} {
		if err := DeleteDirectoryWithConfig(rootTarget, cfg); err == nil {
			t.Fatalf("DeleteDirectoryWithConfig(%q) = nil, want error", rootTarget)
		}
	}
	if _, err := os.Stat(filepath.Join("i", "keep")); err != nil {
		t.Fatalf("storage root contents were deleted: %v", err)
	}
}
