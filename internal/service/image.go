package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"log"
	"mime/multipart"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"easyimage/config"
	"easyimage/internal/imageutil"
	"easyimage/internal/storage"

	"github.com/gin-gonic/gin"
)

type imageProcessJob struct {
	filePath string
	cfg      *config.Config
}

type UploadTarget struct {
	OriginalName string
	BaseName     string
	Ext          string
	StoragePath  string
	FileName     string
	RelativePath string
	ObjectKey    string
	UploadedAt   time.Time
}

var imageProcessQueue = make(chan imageProcessJob, runtime.NumCPU()*64)

var (
	cwebpOnce    sync.Once
	cwebpLogOnce sync.Once
	cwebpPath    string
	cwebpErr     error
)

func init() {
	q := imageProcessQueue
	workers := runtime.NumCPU()
	for i := 0; i < workers; i++ {
		go func(jobs <-chan imageProcessJob) {
			for job := range jobs {
				ProcessImageAfterUpload(job.filePath, job.cfg)
			}
		}(q)
	}
}

// ProcessUpload 处理上传文件
func ProcessUpload(c *gin.Context, fileHeader *multipart.FileHeader, cfg *config.Config, from string) map[string]interface{} {
	sourceID := c.PostForm("storage_source")
	source, _ := cfg.StorageSourceByID(sourceID)
	if source.Type == "s3" {
		return ProcessS3Upload(c.Request.Context(), fileHeader, cfg, source, from)
	}
	return ProcessLocalUpload(c, fileHeader, cfg, from)
}

// ProcessLocalUpload 处理本地上传文件
func ProcessLocalUpload(c *gin.Context, fileHeader *multipart.FileHeader, cfg *config.Config, from string) map[string]interface{} {
	// 检查文件大小
	if fileHeader.Size > cfg.MaxSize {
		return map[string]interface{}{
			"result":  "failed",
			"code":    400,
			"message": fmt.Sprintf("文件大小超过限制: %d bytes", cfg.MaxSize),
		}
	}

	target, targetErr := BuildUploadTarget(fileHeader.Filename, cfg, config.StorageSourceConfig{ID: "local", Type: "local"})
	if targetErr != nil {
		return map[string]interface{}{
			"result":  "failed",
			"code":    400,
			"message": targetErr.Error(),
		}
	}

	// 一次路径消毒得到最终绝对路径，避免对 uploadDir 和 filePath 重复调用 Abs/Rel
	filePath, pathErr := SanitizePathForConfig(filepath.Join(".", cfg.Path, target.StoragePath, target.FileName), cfg)
	if pathErr != nil {
		return map[string]interface{}{
			"result":  "failed",
			"code":    400,
			"message": "无效的文件路径",
		}
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		return map[string]interface{}{
			"result":  "failed",
			"code":    500,
			"message": "创建目录失败: " + err.Error(),
		}
	}

	// 保存文件
	if err := c.SaveUploadedFile(fileHeader, filePath); err != nil {
		return map[string]interface{}{
			"result":  "failed",
			"code":    500,
			"message": "保存文件失败: " + err.Error(),
		}
	}

	// SVG 安全检查：防止 XSS 攻击
	if target.Ext == "svg" {
		if !CheckSVGSecurity(filePath) {
			os.Remove(filePath)
			return map[string]interface{}{
				"result":  "failed",
				"code":    400,
				"message": "SVG文件包含不安全内容，已拒绝上传",
			}
		}
	}

	// 生成访问URL
	relativePath := target.RelativePath
	imageURL := cfg.Domain + relativePath

	// 生成缩略图URL
	thumbURL := cfg.Domain + "/app/thumb?img=" + relativePath

	// 生成删除链接
	delURL := ""
	if cfg.ShowUserHashDel == 1 {
		delHash := EncryptHash(relativePath, cfg.Password)
		delURL = cfg.Domain + "/app/del_hash?hash=" + delHash
	}

	// 如果启用了隐藏路径
	if cfg.HidePath == 1 {
		imageURL = strings.Replace(imageURL, cfg.Path, "/", 1)
	}

	// 如果启用了源图保护
	if cfg.Hide == 1 {
		hideKey := EncryptHideKey(relativePath, cfg.HideKey)
		imageURL = cfg.Domain + "/app/hide?key=" + hideKey
	}

	// 异步处理图片后处理（压缩、水印、格式转换、WebP转换）
	StartImagePostProcess(filePath, cfg)
	SaveImageMetadataWithStorage(relativePath, target.OriginalName, fileHeader.Size, from, target.UploadedAt, "local", "local", target.ObjectKey, imageURL, thumbURL)

	// 生成WebP URL（如果配置了WebP转换）
	// WebP 文件存储在 cfg.Path + "webp/" 下，镜像原始目录结构
	webpURL := ""
	if cfg.WebpConvert == 1 {
		webpRelativePath := cfg.Path + "webp/" + target.StoragePath + target.BaseName + ".webp"
		webpURL = cfg.Domain + webpRelativePath
		if cfg.HidePath == 1 {
			webpURL = strings.Replace(webpURL, cfg.Path, "/", 1)
		}
	}

	return map[string]interface{}{
		"result":         "success",
		"code":           200,
		"url":            imageURL,
		"srcName":        strings.TrimSuffix(target.OriginalName, filepath.Ext(target.OriginalName)),
		"original_name":  target.OriginalName,
		"thumb":          thumbURL,
		"del":            delURL,
		"webp_url":       webpURL,
		"storage_source": "local",
	}
}

func ProcessS3Upload(ctx context.Context, fileHeader *multipart.FileHeader, cfg *config.Config, source config.StorageSourceConfig, from string) map[string]interface{} {
	if fileHeader.Size > cfg.MaxSize {
		return map[string]interface{}{"result": "failed", "code": 400, "message": fmt.Sprintf("文件大小超过限制: %d bytes", cfg.MaxSize)}
	}
	target, err := BuildUploadTarget(fileHeader.Filename, cfg, source)
	if err != nil {
		return map[string]interface{}{"result": "failed", "code": 400, "message": err.Error()}
	}
	file, err := fileHeader.Open()
	if err != nil {
		return map[string]interface{}{"result": "failed", "code": 500, "message": "读取文件失败"}
	}
	defer file.Close()

	var body io.Reader = file
	if target.Ext == "svg" {
		content, err := io.ReadAll(io.LimitReader(file, cfg.MaxSize+1))
		if err != nil || int64(len(content)) > cfg.MaxSize || !IsSafeSVGContent(content) {
			return map[string]interface{}{"result": "failed", "code": 400, "message": "SVG文件包含不安全内容"}
		}
		body = bytes.NewReader(content)
	}

	store, err := storage.NewS3Store(ctx, source)
	if err != nil {
		return map[string]interface{}{"result": "failed", "code": 500, "message": "S3配置无效"}
	}
	if err := store.Put(ctx, target.ObjectKey, body, fileHeader.Size, storage.ContentType(target.FileName)); err != nil {
		return map[string]interface{}{"result": "failed", "code": 500, "message": "上传到S3失败"}
	}

	imageURL := storage.PublicURL(source, target.ObjectKey)
	thumbURL := imageURL
	SaveImageMetadataWithStorage(target.RelativePath, target.OriginalName, fileHeader.Size, from, target.UploadedAt, source.ID, "s3", target.ObjectKey, imageURL, thumbURL)
	delURL := ""
	if cfg.ShowUserHashDel == 1 {
		delURL = cfg.Domain + "/app/del_hash?hash=" + EncryptHash(target.RelativePath, cfg.Password)
	}
	return map[string]interface{}{
		"result":         "success",
		"code":           200,
		"url":            imageURL,
		"srcName":        strings.TrimSuffix(target.OriginalName, filepath.Ext(target.OriginalName)),
		"original_name":  target.OriginalName,
		"thumb":          thumbURL,
		"del":            delURL,
		"storage_source": source.ID,
	}
}

func BuildUploadTarget(originalFilename string, cfg *config.Config, source config.StorageSourceConfig) (UploadTarget, error) {
	originalName := OriginalUploadName(originalFilename)
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(originalName), "."))
	if !IsAllowedExtension(originalName, cfg) {
		return UploadTarget{}, fmt.Errorf("不支持的文件格式: %s", ext)
	}
	now := time.Now()
	storagePath := cfg.StoragePath
	storagePath = strings.Replace(storagePath, "Y", fmt.Sprintf("%04d", now.Year()), 1)
	storagePath = strings.Replace(storagePath, "m", fmt.Sprintf("%02d", now.Month()), 1)
	storagePath = strings.Replace(storagePath, "d", fmt.Sprintf("%02d", now.Day()), 1)
	baseName := GenerateFileName(strings.TrimSuffix(originalName, filepath.Ext(originalName)), cfg.ImgName)
	baseName, fileName, relativePath := reserveUniqueUploadTarget(baseName, ext, storagePath, cfg, now)
	objectKey, err := storage.ObjectKey(source, relativePath)
	if err != nil {
		return UploadTarget{}, err
	}
	return UploadTarget{OriginalName: originalName, BaseName: baseName, Ext: ext, StoragePath: storagePath, FileName: fileName, RelativePath: relativePath, ObjectKey: objectKey, UploadedAt: now}, nil
}

var uploadReservations = struct {
	mu sync.Mutex
	m  map[string]time.Time
}{
	m: make(map[string]time.Time),
}

func reserveUniqueUploadTarget(baseName, ext, storagePath string, cfg *config.Config, now time.Time) (chosenBase, fileName, relativePath string) {
	uploadReservations.mu.Lock()
	defer uploadReservations.mu.Unlock()

	if len(uploadReservations.m) > 512 {
		cutoff := now.Add(-24 * time.Hour)
		for k, ts := range uploadReservations.m {
			if ts.Before(cutoff) {
				delete(uploadReservations.m, k)
			}
		}
	}

	for attempt := 0; attempt < 128; attempt++ {
		switch {
		case attempt == 0:
			chosenBase = baseName
		case attempt < 100:
			chosenBase = fmt.Sprintf("%s-%d", baseName, attempt)
		default:
			var buf [4]byte
			_, _ = rand.Read(buf[:])
			chosenBase = baseName + "-" + hex.EncodeToString(buf[:])
		}
		fileName = chosenBase + "." + ext
		relativePath = cfg.Path + storagePath + fileName
		reservationKey := relativePath
		safePath, pathErr := getSafePathWithConfig(relativePath, cfg)
		if pathErr == nil {
			reservationKey = safePath
		}

		if ts, reserved := uploadReservations.m[reservationKey]; reserved && now.Sub(ts) < 24*time.Hour {
			continue
		}
		if pathErr == nil {
			if _, statErr := os.Lstat(safePath); statErr == nil {
				continue
			}
		}
		if _, exists := FindImageMetadata(relativePath); exists {
			continue
		}
		uploadReservations.m[reservationKey] = now
		return chosenBase, fileName, relativePath
	}

	var buf [4]byte
	_, _ = rand.Read(buf[:])
	chosenBase = baseName + "-" + hex.EncodeToString(buf[:])
	fileName = chosenBase + "." + ext
	relativePath = cfg.Path + storagePath + fileName
	return chosenBase, fileName, relativePath
}

// defaultAllowedExtensions is used when config.Extensions is empty.
var defaultAllowedExtensions = []string{"jpg", "jpeg", "png", "gif", "bmp", "webp", "ico", "jfif", "tif", "tga", "svg"}

// isAllowedExtension 检查扩展名是否允许（忽略大小写、前导点及逗号周围空白）。
func isAllowedExtension(ext, allowedExtensions string) bool {
	ext = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	if allowedExtensions == "" || ext == "" {
		return false
	}
	rest := allowedExtensions
	for rest != "" {
		var item string
		item, rest, _ = strings.Cut(rest, ",")
		candidate := strings.TrimPrefix(strings.TrimSpace(item), ".")
		if candidate != "" && strings.EqualFold(candidate, ext) {
			return true
		}
	}
	return false
}

// AddWatermark 添加水印
func AddWatermark(imgPath string, cfg *config.Config) error {
	if cfg.Watermark == 0 {
		return nil
	}

	// 验证路径安全性
	safePath, err := SanitizePath(imgPath)
	if err != nil {
		return fmt.Errorf("invalid image path: %w", err)
	}
	imgPath = safePath

	// 打开图片
	img, err := imageutil.Open(imgPath)
	if err != nil {
		return err
	}

	switch cfg.Watermark {
	case 1: // 文字水印
		if strings.TrimSpace(cfg.WaterText) == "" {
			return nil
		}
		watermarkImg := createTextWatermark(cfg.WaterText, cfg.TextSize, cfg.TextFont, parseWatermarkColor(cfg.TextColor))

		// 计算水印位置
		bounds := img.Bounds()
		wBounds := watermarkImg.Bounds()
		x, y := calculatePosition(bounds, wBounds, cfg.WaterPosition)

		// 合并图片
		rgba := imageutil.Clone(img)
		draw.Draw(rgba, wBounds.Add(image.Pt(x, y)), watermarkImg, image.Point{}, draw.Over)

		// 保存
		return imageutil.Save(rgba, imgPath, imageutil.EncodeOptions{})

	case 2: // 图片水印
		// 打开水印图片
		watermarkPath := filepath.Join(".", cfg.WaterImg)
		watermark, err := imageutil.Open(watermarkPath)
		if err != nil {
			return err
		}

		// 计算水印位置
		bounds := img.Bounds()
		wBounds := watermark.Bounds()
		x, y := calculatePosition(bounds, wBounds, cfg.WaterPosition)

		// 合并图片
		rgba := imageutil.Clone(img)
		draw.Draw(rgba, wBounds.Add(image.Pt(x, y)), watermark, image.Point{}, draw.Over)

		// 保存
		return imageutil.Save(rgba, imgPath, imageutil.EncodeOptions{})
	}

	return nil
}

// calculatePosition 计算水印位置
func calculatePosition(dst, src image.Rectangle, position int) (int, int) {
	dw := dst.Dx()
	dh := dst.Dy()
	sw := src.Dx()
	sh := src.Dy()

	switch position {
	case 1: // 左上
		return 0, 0
	case 2: // 上中
		return (dw - sw) / 2, 0
	case 3: // 右上
		return dw - sw, 0
	case 4: // 左中
		return 0, (dh - sh) / 2
	case 5: // 居中
		return (dw - sw) / 2, (dh - sh) / 2
	case 6: // 右中
		return dw - sw, (dh - sh) / 2
	case 7: // 左下
		return 0, dh - sh
	case 8: // 下中
		return (dw - sw) / 2, dh - sh
	case 9: // 右下
		return dw - sw, dh - sh
	default:
		return dw - sw, dh - sh
	}
}

// CompressImage 压缩图片
func CompressImage(imgPath string, quality int) error {
	// 验证路径安全性
	safePath, err := SanitizePath(imgPath)
	if err != nil {
		return fmt.Errorf("invalid image path: %w", err)
	}
	imgPath = safePath

	// 打开图片
	file, err := os.Open(imgPath)
	if err != nil {
		return err
	}
	defer file.Close()

	// 解码图片
	img, _, err := image.Decode(file)
	if err != nil {
		return err
	}

	// 获取文件扩展名
	ext := strings.ToLower(filepath.Ext(imgPath))

	// 创建临时文件
	tmpPath := imgPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	defer out.Close()

	// 根据格式压缩
	switch ext {
	case ".jpg", ".jpeg":
		err = jpeg.Encode(out, img, &jpeg.Options{Quality: quality})
	case ".png":
		encoder := png.Encoder{CompressionLevel: png.BestCompression}
		err = encoder.Encode(out, img)
	default:
		// 其他格式不压缩，清理临时文件
		out.Close()
		os.Remove(tmpPath)
		return nil
	}

	if err != nil {
		os.Remove(tmpPath)
		return err
	}

	// 替换原文件
	out.Close()
	return os.Rename(tmpPath, imgPath)
}

// ResizeImage 调整图片大小
func ResizeImage(imgPath string, width, height int) error {
	// 验证路径安全性
	safePath, err := SanitizePath(imgPath)
	if err != nil {
		return fmt.Errorf("invalid image path: %w", err)
	}
	imgPath = safePath

	img, err := imageutil.Open(imgPath)
	if err != nil {
		return err
	}

	// 调整大小
	resized := imageutil.Resize(img, width, height)

	// 保存
	return imageutil.Save(resized, imgPath, imageutil.EncodeOptions{})
}

// CropImage 裁剪图片
func CropImage(imgPath string, width, height int) error {
	safePath, err := SanitizePath(imgPath)
	if err != nil {
		return fmt.Errorf("invalid image path: %w", err)
	}
	imgPath = safePath

	img, err := imageutil.Open(imgPath)
	if err != nil {
		return err
	}

	// 居中裁剪
	cropped := imageutil.CropCenter(img, width, height)

	return imageutil.Save(cropped, imgPath, imageutil.EncodeOptions{})
}

// ConvertImage 转换图片格式
func ConvertImage(imgPath, format string) (string, error) {
	// 验证路径安全性
	safePath, err := SanitizePath(imgPath)
	if err != nil {
		return "", fmt.Errorf("invalid image path: %w", err)
	}
	imgPath = safePath

	// 新文件路径
	newPath := strings.TrimSuffix(imgPath, filepath.Ext(imgPath)) + "." + format

	if format == "webp" {
		// WebP 使用 cwebp CLI 编码。
		cwebpPath, err := getCwebpPath()
		if err != nil {
			return "", fmt.Errorf("cwebp not found, cannot convert to webp: %w", err)
		}
		cmd := exec.Command(cwebpPath, "-q", "90", imgPath, "-o", newPath)
		output, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("webp convert failed: %v (output: %s)", err, string(output))
		}
		return newPath, nil
	}

	img, err := imageutil.Open(imgPath)
	if err != nil {
		return "", err
	}

	// 保存为新格式
	switch format {
	case "jpg", "jpeg":
		err = imageutil.Save(img, newPath, imageutil.EncodeOptions{JPEGQuality: 90})
	case "png":
		err = imageutil.Save(img, newPath, imageutil.EncodeOptions{PNGCompression: png.BestCompression})
	default:
		return "", fmt.Errorf("unsupported format: %s", format)
	}

	if err != nil {
		return "", err
	}

	return newPath, nil
}

// IsGifAnimated 检查GIF是否动态（流式搜索，不将整个文件读入内存）
func IsGifAnimated(path string) bool {
	safePath, err := SanitizePath(path)
	if err != nil {
		return false
	}
	file, err := os.Open(safePath)
	if err != nil {
		return false
	}
	defer file.Close()

	// 读取文件头
	header := make([]byte, 6)
	if _, err := io.ReadFull(file, header); err != nil {
		return false
	}

	// 检查GIF魔数
	if string(header[:3]) != "GIF" {
		return false
	}

	// 流式搜索 NETSCAPE2.0 标记
	// 使用滑动窗口读取，保留前一块的尾部以处理跨块匹配
	const chunkSize = 32 * 1024 // 32KB 块
	buf := make([]byte, chunkSize)
	prev := make([]byte, 0, 12) // 保留上一块末尾最多11字节（NETSCAPE2.0长度）
	for {
		n, readErr := file.Read(buf)
		if n > 0 {
			// 拼接上一块尾部 + 当前块
			search := append(prev, buf[:n]...)
			for i := 0; i < len(search)-12; i++ {
				if search[i] == 0x21 && search[i+1] == 0xff {
					if string(search[i+2:i+13]) == "NETSCAPE2.0" {
						return true
					}
				}
			}
			// 保留末尾最多11字节作为下一块的前缀
			if len(search) > 11 {
				prev = search[len(search)-11:]
			} else {
				prev = search
			}
		}
		if readErr != nil {
			break
		}
	}

	return false
}

// IsAnimatedWebP 检查WebP是否动态（流式搜索 ANMF 标记，不将整个文件读入内存）
func IsAnimatedWebP(path string) bool {
	safePath, err := SanitizePath(path)
	if err != nil {
		return false
	}
	file, err := os.Open(safePath)
	if err != nil {
		return false
	}
	defer file.Close()

	// 流式搜索 "ANMF" 字节序列
	const chunkSize = 32 * 1024
	buf := make([]byte, chunkSize)
	prev := make([]byte, 0, 3) // 保留上一块末尾最多3字节（ANMF长度-1）
	for {
		n, readErr := file.Read(buf)
		if n > 0 {
			search := append(prev, buf[:n]...)
			if bytes.Contains(search, []byte("ANMF")) {
				return true
			}
			if len(search) > 3 {
				prev = search[len(search)-3:]
			} else {
				prev = search
			}
		}
		if readErr != nil {
			break
		}
	}
	return false
}

// GenerateImageHash 生成图片哈希（流式计算，不将整个文件读入内存）
func GenerateImageHash(path string) string {
	safePath, err := SanitizePath(path)
	if err != nil {
		return ""
	}
	f, err := os.Open(safePath)
	if err != nil {
		return ""
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// StartImagePostProcess queues post-processing behind a fixed worker pool.
// This preserves fast upload responses while bounding CPU-heavy image work.
func StartImagePostProcess(filePath string, cfg *config.Config) {
	job := imageProcessJob{filePath: filePath, cfg: cfg}
	select {
	case imageProcessQueue <- job:
	default:
		log.Printf("[PostProcess] queue full, processing asynchronously: %s", filePath)
		go ProcessImageAfterUpload(job.filePath, job.cfg)
	}
}

// ProcessImageAfterUpload 上传后处理图片。
func ProcessImageAfterUpload(filePath string, cfg *config.Config) {

	// 压缩
	if cfg.Compress == 1 {
		if err := CompressImage(filePath, cfg.CompressRatio); err != nil {
			log.Printf("[PostProcess] 压缩失败 %s: %v", filePath, err)
		}
	}

	// 水印
	if cfg.Watermark > 0 {
		if err := AddWatermark(filePath, cfg); err != nil {
			log.Printf("[PostProcess] 水印失败 %s: %v", filePath, err)
		}
	}

	// 格式转换（可能改变文件路径和扩展名）
	if cfg.ImgConvert != "" {
		if newPath, err := ConvertImage(filePath, cfg.ImgConvert); err != nil {
			log.Printf("[PostProcess] 格式转换失败 %s: %v", filePath, err)
		} else if newPath != "" {
			filePath = newPath
		}
	}

	// WebP转换
	if cfg.WebpConvert == 1 {
		if err := ConvertToWebP(filePath, cfg); err != nil {
			log.Printf("[PostProcess] WebP转换失败 %s: %v", filePath, err)
		}
	}
}

// ConvertToWebP 将图片转换为WebP格式并存储到独立文件夹
// 使用 cwebp CLI 工具进行编码（Go 生态无纯 Go WebP 编码器，golang.org/x/image/webp 仅支持解码）。
// 如果 cwebp 不可用，静默跳过（日志提示）。
func ConvertToWebP(imgPath string, cfg *config.Config) error {
	// 跳过已经是webp的文件
	ext := strings.ToLower(filepath.Ext(imgPath))
	if ext == ".webp" {
		return nil
	}

	// 跳过动态图片（gif）
	if ext == ".gif" && IsGifAnimated(imgPath) {
		return nil
	}

	// Upload paths are sanitized to absolute paths; compare absolute paths and
	// derive the mirror path with filepath.Rel to keep the storage boundary check.
	storageDir, err := filepath.Abs("." + cfg.Path)
	if err != nil {
		return fmt.Errorf("invalid storage path %q: %w", cfg.Path, err)
	}
	cleanImgPath, err := filepath.Abs(imgPath)
	if err != nil {
		return fmt.Errorf("invalid image path %q: %w", imgPath, err)
	}
	relToStorage, err := filepath.Rel(storageDir, cleanImgPath)
	if err != nil {
		return fmt.Errorf("image path %q is not under storage path %q: %w", imgPath, storageDir, err)
	}
	if relToStorage == ".." || strings.HasPrefix(relToStorage, ".."+string(filepath.Separator)) || filepath.IsAbs(relToStorage) {
		return fmt.Errorf("image path %q is not under storage path %q", imgPath, storageDir)
	}

	webpDir := filepath.Join(storageDir, "webp")
	webpPath := filepath.Join(webpDir, strings.TrimSuffix(relToStorage, filepath.Ext(relToStorage))+".webp")

	// 确保目录存在
	if err := os.MkdirAll(filepath.Dir(webpPath), 0755); err != nil {
		return err
	}

	quality := cfg.WebpQuality
	if quality == 0 {
		quality = 80
	}

	// 使用 cwebp 命令行工具转换（Go 标准库和 x/image 均无 WebP 编码器）
	// cwebp -q <quality> input -o output
	cwebpPath, lookErr := getCwebpPath()
	if lookErr != nil {
		cwebpLogOnce.Do(func() {
			log.Printf("[WebP] cwebp 未安装，跳过 WebP 转换。请安装 libwebp-tools (apk add libwebp-tools)")
		})
		return fmt.Errorf("cwebp not found: %w", lookErr)
	}
	cmd := exec.Command(cwebpPath, "-q", fmt.Sprintf("%d", quality), imgPath, "-o", webpPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("[WebP] 转换失败 %s → %s: %v (output: %s)", imgPath, webpPath, err, string(output))
		return err
	}

	return nil
}

// GetWebPURL 获取图片的WebP版本URL
// WebP 文件存储在 cfg.Path/webp/ 下，镜像原始目录结构。
// 例如: /i/2026/05/08/xxx.jpg → /i/webp/2026/05/08/xxx.webp
func GetWebPURL(originalPath string, cfg *config.Config) string {
	cleanPath, err := ValidateURLPath(originalPath, cfg.Path)
	if err != nil {
		return ""
	}
	cleanPath = strings.TrimSuffix(cleanPath, "/")
	prefix := cfg.Path
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if !strings.HasPrefix(cleanPath, prefix) {
		return ""
	}

	ext := strings.ToLower(filepath.Ext(cleanPath))
	if ext == ".webp" {
		return cfg.Domain + cleanPath
	}

	webpRelPath, err := safeWebPRelPath(strings.TrimPrefix(cleanPath, prefix))
	if err != nil {
		return ""
	}
	webpFsPath := filepath.Join(storageRootForURLPath(cfg.Path), webpRelPath)
	if info, err := os.Stat(webpFsPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		return cfg.Domain + prefix + filepath.ToSlash(webpRelPath)
	}
	return ""
}

func safeWebPRelPath(relURLPath string) (string, error) {
	parts := strings.Split(relURLPath, "/")
	if len(parts) == 0 {
		return "", fmt.Errorf("invalid webp path")
	}

	webpParts := make([]string, 0, len(parts)+1)
	webpParts = append(webpParts, "webp")
	for i, part := range parts {
		safePart, err := safeWebPPathSegment(part)
		if err != nil {
			return "", err
		}
		if i == len(parts)-1 {
			ext := filepath.Ext(safePart)
			if ext == "" {
				return "", fmt.Errorf("invalid webp path")
			}
			safePart = strings.TrimSuffix(safePart, ext) + ".webp"
		}
		webpParts = append(webpParts, safePart)
	}

	return filepath.Join(webpParts...), nil
}

func safeWebPPathSegment(segment string) (string, error) {
	if segment == "" || segment == "." || segment == ".." {
		return "", fmt.Errorf("invalid webp path")
	}

	var safe strings.Builder
	safe.Grow(len(segment))
	for _, ch := range segment {
		switch {
		case ch >= 'a' && ch <= 'z':
			safe.WriteRune(ch)
		case ch >= 'A' && ch <= 'Z':
			safe.WriteRune(ch)
		case ch >= '0' && ch <= '9':
			safe.WriteRune(ch)
		case ch == '_' || ch == '-' || ch == '.':
			safe.WriteRune(ch)
		default:
			return "", fmt.Errorf("invalid webp path")
		}
	}

	return safe.String(), nil
}

// BatchWebPResult 批量 WebP 转换结果
type BatchWebPResult struct {
	Total     int `json:"total"`     // 扫描到的图片总数
	Skipped   int `json:"skipped"`   // 已有 WebP 或不支持的文件数
	Converted int `json:"converted"` // 成功转换数
	Failed    int `json:"failed"`    // 转换失败数
}

// BatchConvertToWebP 扫描存量图片并批量生成 WebP 版本。
// 跳过已有 WebP 的文件、动态 GIF、SVG 和系统内部目录。
func BatchConvertToWebP(cfg *config.Config) BatchWebPResult {
	var result BatchWebPResult

	// cwebp 不可用时直接返回
	if _, err := getCwebpPath(); err != nil {
		log.Printf("[BatchWebP] cwebp 未安装，无法执行批量转换")
		return result
	}

	storageDir := "." + cfg.Path
	webpDir := filepath.Join(storageDir, "webp")

	// 可转换为 WebP 的扩展名
	convertibleExts := map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true,
		".bmp": true, ".tiff": true, ".tif": true, ".tga": true,
	}

	_ = filepath.WalkDir(storageDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != storageDir && (internalDirs[name] || name == "webp") {
				return filepath.SkipDir
			}
			return nil
		}

		ext := strings.ToLower(filepath.Ext(path))
		if !convertibleExts[ext] {
			return nil
		}

		result.Total++

		// 计算对应的 WebP 路径
		relToStorage, err := filepath.Rel(storageDir, path)
		if err != nil {
			return nil
		}
		webpPath := filepath.Join(webpDir, strings.TrimSuffix(relToStorage, filepath.Ext(relToStorage))+".webp")

		// 已存在则跳过
		if _, err := os.Stat(webpPath); err == nil {
			result.Skipped++
			return nil
		}

		// 跳过动态 GIF
		if ext == ".gif" && IsGifAnimated(path) {
			result.Skipped++
			return nil
		}

		// 转换
		if err := ConvertToWebP(path, cfg); err != nil {
			log.Printf("[BatchWebP] 转换失败 %s: %v", path, err)
			result.Failed++
		} else {
			result.Converted++
		}

		return nil
	})

	return result
}

func getCwebpPath() (string, error) {
	cwebpOnce.Do(func() {
		cwebpPath, cwebpErr = exec.LookPath("cwebp")
	})
	return cwebpPath, cwebpErr
}

// GetAllowedExtensions 获取规范化后的允许扩展名列表（小写、去空白与前导点）。
func GetAllowedExtensions(cfg *config.Config) []string {
	if cfg == nil || strings.TrimSpace(cfg.Extensions) == "" {
		return slices.Clone(defaultAllowedExtensions)
	}
	parts := strings.Split(cfg.Extensions, ",")
	exts := make([]string, 0, len(parts))
	for _, part := range parts {
		ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "."))
		if ext != "" {
			exts = append(exts, ext)
		}
	}
	if len(exts) == 0 {
		return slices.Clone(defaultAllowedExtensions)
	}
	return exts
}

// IsAllowedExtension 检查扩展名是否允许（与首页上传使用同一套大小写与空白处理规则）。
func IsAllowedExtension(filename string, cfg *config.Config) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
	if ext == "" {
		return false
	}
	if cfg == nil || strings.TrimSpace(cfg.Extensions) == "" {
		return slices.Contains(defaultAllowedExtensions, ext)
	}
	return isAllowedExtension(ext, cfg.Extensions)
}

// CheckSVGSecurity 检查SVG安全性，防止XSS攻击
// 直接在字节切片上搜索，避免将整个内容转为 string 产生额外拷贝。
func CheckSVGSecurity(path string) bool {
	safePath, err := SanitizePath(path)
	if err != nil {
		return false
	}
	content, err := os.ReadFile(safePath)
	if err != nil {
		return false
	}
	return IsSafeSVGContent(content)
}

var dangerousSVGPatterns = [][]byte{
	[]byte("<script"),
	[]byte("javascript:"),
	[]byte("vbscript:"),
	[]byte("data:"),
	[]byte("<iframe"),
	[]byte("<embed"),
	[]byte("<object"),
	[]byte("<foreignobject"),
	[]byte("onload"),
	[]byte("onerror"),
	[]byte("onclick"),
	[]byte("onmouseover"),
	[]byte("onfocus"),
	[]byte("onblur"),
	[]byte("onanimationend"),
	[]byte("onbegin"),
	[]byte("<use"),
	[]byte("xlink:href"),
	[]byte("<set"),
	[]byte("<animate"),
}

// IsSafeSVGContent reports whether SVG bytes avoid active-content vectors.
func IsSafeSVGContent(content []byte) bool {
	lower := bytes.ToLower(content)
	return !slices.ContainsFunc(dangerousSVGPatterns, func(pattern []byte) bool {
		return bytes.Contains(lower, pattern)
	})
}
