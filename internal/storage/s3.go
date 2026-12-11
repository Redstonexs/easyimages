package storage

import (
	"context"
	"fmt"
	"io"
	"mime"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"easyimage/config"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type S3Client interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPart(context.Context, *s3.UploadPartInput, ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	CompleteMultipartUpload(context.Context, *s3.CompleteMultipartUploadInput, ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

type S3Store struct {
	source config.StorageSourceConfig
	client S3Client
}

var s3StoreCache sync.Map // map[config.StorageSourceConfig]*S3Store

func NewS3Store(ctx context.Context, source config.StorageSourceConfig) (*S3Store, error) {
	source.S3Bucket = strings.TrimSpace(source.S3Bucket)
	source.S3Endpoint = strings.TrimSpace(source.S3Endpoint)
	source.S3Region = strings.TrimSpace(source.S3Region)
	if source.S3Bucket == "" {
		return nil, fmt.Errorf("s3 bucket is required")
	}
	if source.S3Endpoint == "" {
		if source.S3Region == "" || strings.EqualFold(source.S3Region, "auto") {
			return nil, fmt.Errorf("s3 region is required when using AWS default endpoint (cannot be empty or %q)", "auto")
		}
	} else if source.S3Region == "" {
		source.S3Region = "auto"
	}
	if cached, ok := s3StoreCache.Load(source); ok {
		return cached.(*S3Store), nil
	}
	cfg := aws.Config{
		Region:      source.S3Region,
		Credentials: credentials.NewStaticCredentialsProvider(source.S3AccessKeyID, source.S3AccessKeySecret, ""),
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = source.S3ForcePathStyle
		if source.S3Endpoint != "" {
			o.BaseEndpoint = aws.String(source.S3Endpoint)
			// Third-party S3 endpoints may not support the SDK's optional
			// checksum headers or streaming trailers on uploads.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	})
	store := &S3Store{source: source, client: client}
	actual, _ := s3StoreCache.LoadOrStore(source, store)
	return actual.(*S3Store), nil
}

func NewS3StoreWithClient(source config.StorageSourceConfig, client S3Client) *S3Store {
	return &S3Store{source: source, client: client}
}

func ObjectKey(source config.StorageSourceConfig, relativePath string) (string, error) {
	clean := path.Clean("/" + strings.TrimLeft(relativePath, "/"))
	if clean == "/" || strings.Contains(clean, "../") {
		return "", fmt.Errorf("invalid object path")
	}
	key := strings.TrimPrefix(clean, "/")
	if strings.HasPrefix(key, "i/") {
		key = strings.TrimPrefix(key, "i/")
	}
	prefix := strings.Trim(source.S3Prefix, "/")
	if prefix != "" {
		key = prefix + "/" + key
	}
	return key, nil
}

func PublicURL(source config.StorageSourceConfig, key string) string {
	base := strings.TrimRight(strings.TrimSpace(source.PublicBaseURL), "/")
	bucket := strings.TrimSpace(source.S3Bucket)
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(source.S3Endpoint), "/")
		if base != "" && bucket != "" {
			if source.S3ForcePathStyle {
				base += "/" + bucket
			} else {
				base = strings.Replace(base, "://", "://"+bucket+".", 1)
			}
		}
	}
	if base == "" && bucket != "" {
		region := strings.TrimSpace(source.S3Region)
		host := "s3.amazonaws.com"
		if region != "" && !strings.EqualFold(region, "auto") {
			domain := "amazonaws.com"
			if strings.HasPrefix(strings.ToLower(region), "cn-") {
				domain = "amazonaws.com.cn"
			}
			host = "s3." + region + "." + domain
		}
		if source.S3ForcePathStyle || strings.Contains(bucket, ".") {
			base = "https://" + host + "/" + bucket
		} else {
			base = "https://" + bucket + "." + host
		}
	}
	if base == "" {
		return ""
	}
	return base + "/" + strings.TrimLeft(key, "/")
}

func ContentType(filename string) string {
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func (s *S3Store) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.source.S3Bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
		ContentType:   aws.String(contentType),
	})
	return err
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.source.S3Bucket), Key: aws.String(key)})
	return err
}

func (s *S3Store) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      aws.String(s.source.S3Bucket),
		Key:         aws.String(key),
		ContentType: aws.String(contentType),
	})
	if err != nil {
		return "", err
	}
	if out.UploadId == nil || *out.UploadId == "" {
		return "", fmt.Errorf("s3 multipart upload id is empty")
	}
	return *out.UploadId, nil
}

func (s *S3Store) UploadPart(ctx context.Context, key, uploadID string, partNumber int32, body io.Reader, size int64) (string, error) {
	out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(s.source.S3Bucket),
		Key:           aws.String(key),
		UploadId:      aws.String(uploadID),
		PartNumber:    aws.Int32(partNumber),
		Body:          body,
		ContentLength: aws.Int64(size),
	})
	if err != nil {
		return "", err
	}
	if out.ETag == nil || *out.ETag == "" {
		return "", fmt.Errorf("s3 multipart etag is empty")
	}
	return *out.ETag, nil
}

func (s *S3Store) CompleteMultipart(ctx context.Context, key, uploadID string, parts map[int32]string) error {
	partNumbers := make([]int, 0, len(parts))
	for n := range parts {
		partNumbers = append(partNumbers, int(n))
	}
	sort.Ints(partNumbers)
	completed := make([]types.CompletedPart, 0, len(parts))
	for _, n := range partNumbers {
		pn := int32(n)
		completed = append(completed, types.CompletedPart{PartNumber: aws.Int32(pn), ETag: aws.String(parts[pn])})
	}
	_, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(s.source.S3Bucket),
		Key:             aws.String(key),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	return err
}

func (s *S3Store) AbortMultipart(ctx context.Context, key, uploadID string) error {
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.source.S3Bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	return err
}
