package storage

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easyimage/config"
)

func TestObjectKeyUsesPrefixAndStripsStorageRoot(t *testing.T) {
	source := config.StorageSourceConfig{ID: "s3-main", Type: "s3", S3Prefix: "uploads"}
	key, err := ObjectKey(source, "/i/2026/06/05/photo.jpg")
	if err != nil {
		t.Fatalf("ObjectKey() error = %v", err)
	}
	if key != "uploads/2026/06/05/photo.jpg" {
		t.Fatalf("ObjectKey() = %q", key)
	}
}

func TestPublicURLUsesConfiguredBase(t *testing.T) {
	source := config.StorageSourceConfig{PublicBaseURL: "https://cdn.example.com/images/"}
	url := PublicURL(source, "2026/06/05/photo.jpg")
	if url != "https://cdn.example.com/images/2026/06/05/photo.jpg" {
		t.Fatalf("PublicURL() = %q", url)
	}
}

func TestPublicURLFallsBackToAWSDefaultEndpoint(t *testing.T) {
	tests := []struct {
		name   string
		source config.StorageSourceConfig
		want   string
	}{
		{
			name:   "aws virtual-hosted regional",
			source: config.StorageSourceConfig{S3Bucket: "my-bucket", S3Region: "us-east-1"},
			want:   "https://my-bucket.s3.us-east-1.amazonaws.com/2026/06/05/photo.jpg",
		},
		{
			name:   "aws path-style regional",
			source: config.StorageSourceConfig{S3Bucket: "my-bucket", S3Region: "ap-northeast-1", S3ForcePathStyle: true},
			want:   "https://s3.ap-northeast-1.amazonaws.com/my-bucket/2026/06/05/photo.jpg",
		},
		{
			name:   "aws dotted bucket uses path-style for TLS match",
			source: config.StorageSourceConfig{S3Bucket: "my.bucket", S3Region: "us-east-1"},
			want:   "https://s3.us-east-1.amazonaws.com/my.bucket/2026/06/05/photo.jpg",
		},
		{
			name:   "aws china region",
			source: config.StorageSourceConfig{S3Bucket: "my-bucket", S3Region: "cn-north-1"},
			want:   "https://my-bucket.s3.cn-north-1.amazonaws.com.cn/2026/06/05/photo.jpg",
		},
		{
			name:   "aws global fallback when region omitted or auto",
			source: config.StorageSourceConfig{S3Bucket: "my-bucket", S3Region: "auto"},
			want:   "https://my-bucket.s3.amazonaws.com/2026/06/05/photo.jpg",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PublicURL(tt.source, "2026/06/05/photo.jpg"); got != tt.want {
				t.Fatalf("PublicURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCustomS3EndpointKeepsUploadCompatibility(t *testing.T) {
	const content = "test payload"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/photo.jpg" {
			t.Errorf("unexpected object path: %s", r.URL.Path)
		}
		if r.Header.Get("X-Amz-Checksum-Crc32") != "" || r.Header.Get("X-Amz-Trailer") != "" {
			t.Errorf("custom endpoint received an optional request checksum")
		}
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != content {
				t.Errorf("unexpected object body: %q (%v)", data, err)
			}
			w.Header().Set("ETag", `"fixture-etag"`)
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>fixture-upload</UploadId></InitiateMultipartUploadResult>")
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "fixture-upload":
			fmt.Fprint(w, "<CompleteMultipartUploadResult><ETag>fixture-complete</ETag></CompleteMultipartUploadResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := NewS3Store(t.Context(), config.StorageSourceConfig{
		S3Endpoint: server.URL, S3Bucket: "images", S3AccessKeyID: "fixture", S3AccessKeySecret: "fixture",
		S3Region: "auto", S3ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	const key = "photo.jpg"
	if err := store.Put(t.Context(), key, strings.NewReader(content), int64(len(content)), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	id, err := store.CreateMultipart(t.Context(), key, "image/jpeg")
	if err != nil || id != "fixture-upload" {
		t.Fatalf("initiate multipart = %q, %v", id, err)
	}
	etag, err := store.UploadPart(t.Context(), key, id, 1, strings.NewReader(content), int64(len(content)))
	if err != nil || etag != `"fixture-etag"` {
		t.Fatalf("upload part = %q, %v", etag, err)
	}
	if err := store.CompleteMultipart(t.Context(), key, id, map[int32]string{1: etag}); err != nil {
		t.Fatal(err)
	}
}

func TestNewS3StoreRejectsAutoOrEmptyRegionWithoutEndpoint(t *testing.T) {
	for _, region := range []string{"", "auto", "AUTO"} {
		_, err := NewS3Store(t.Context(), config.StorageSourceConfig{
			S3Bucket: "my-bucket", S3Region: region, S3AccessKeyID: "ak", S3AccessKeySecret: "sk",
		})
		if err == nil {
			t.Fatalf("NewS3Store(region=%q, endpoint=\"\") error = nil, want error", region)
		}
	}

	if _, err := NewS3Store(t.Context(), config.StorageSourceConfig{
		S3Bucket: "my-bucket", S3Region: "us-east-1", S3AccessKeyID: "ak", S3AccessKeySecret: "sk",
	}); err != nil {
		t.Fatalf("NewS3Store(region=us-east-1, endpoint=\"\") error = %v", err)
	}

	if _, err := NewS3Store(t.Context(), config.StorageSourceConfig{
		S3Endpoint: "https://account.r2.cloudflarestorage.com",
		S3Bucket:   "my-bucket", S3Region: "", S3AccessKeyID: "ak", S3AccessKeySecret: "sk",
	}); err != nil {
		t.Fatalf("NewS3Store(custom endpoint, empty region) error = %v", err)
	}
}
