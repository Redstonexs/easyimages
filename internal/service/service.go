package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"easyimage/config"
	"easyimage/internal/imageutil"
	"easyimage/internal/storage"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/hkdf"
)

// ==================== Session 管理 ====================

type Session struct {
	UserID      string
	AuthVersion uint64
	IsAdmin     bool
	CreatedAt   time.Time
}

var (
	sessionStore sync.Map // map[token]Session
)

const sessionMaxAge = 14 * 24 * time.Hour // 14天过期

type thumbLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	thumbnailLocksMu sync.Mutex
	thumbnailLocks   = make(map[string]*thumbLockEntry)

	derivedKeyMu    sync.RWMutex
	derivedKeyCache = make(map[string][]byte)
)

func lockThumbnail(thumbPath string) func() {
	thumbnailLocksMu.Lock()
	entry := thumbnailLocks[thumbPath]
	if entry == nil {
		entry = &thumbLockEntry{}
		thumbnailLocks[thumbPath] = entry
	}
	entry.refs++
	thumbnailLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		thumbnailLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(thumbnailLocks, thumbPath)
		}
		thumbnailLocksMu.Unlock()
	}
}

func init() {
	// 定时清理过期 session（每小时一次），避免在登录路径上遍历整个 sync.Map
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			cleanExpiredSessions()
		}
	}()
}

// generateSessionToken 生成安全的随机 session token
func generateSessionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// cleanExpiredSessions 清理过期 session（在设置新 session 时触发）
func cleanExpiredSessions() {
	now := time.Now()
	sessionStore.Range(func(key, value interface{}) bool {
		if s, ok := value.(Session); ok {
			if now.Sub(s.CreatedAt) > sessionMaxAge {
				sessionStore.Delete(key)
			}
		}
		return true
	})
}

// ==================== 登录速率限制 ====================

type loginAttempt struct {
	Count     int
	FirstTime time.Time
}

var (
	loginAttempts   = make(map[string]*loginAttempt)
	loginAttemptsMu sync.Mutex
)

const (
	maxLoginAttempts   = 5               // 最大尝试次数
	loginLockoutWindow = 5 * time.Minute // 锁定窗口
)

// CheckLoginRateLimit 检查登录速率限制，返回 true 表示允许登录
func CheckLoginRateLimit(ip string) bool {
	loginAttemptsMu.Lock()
	defer loginAttemptsMu.Unlock()

	attempt, exists := loginAttempts[ip]
	if !exists {
		return true
	}

	// 超过窗口时间，重置计数
	if time.Since(attempt.FirstTime) > loginLockoutWindow {
		delete(loginAttempts, ip)
		return true
	}

	return attempt.Count < maxLoginAttempts
}

// RecordFailedLogin 记录登录失败
func RecordFailedLogin(ip string) {
	loginAttemptsMu.Lock()
	defer loginAttemptsMu.Unlock()

	attempt, exists := loginAttempts[ip]
	if !exists || time.Since(attempt.FirstTime) > loginLockoutWindow {
		loginAttempts[ip] = &loginAttempt{
			Count:     1,
			FirstTime: time.Now(),
		}
		return
	}
	attempt.Count++
}

// ResetLoginAttempts 登录成功后重置计数
func ResetLoginAttempts(ip string) {
	loginAttemptsMu.Lock()
	defer loginAttemptsMu.Unlock()
	delete(loginAttempts, ip)
}

func CurrentSession(c *gin.Context) (Session, bool) {
	token, err := c.Cookie("session")
	if err != nil || token == "" {
		return Session{}, false
	}

	value, ok := sessionStore.Load(token)
	if !ok {
		return Session{}, false
	}

	session := value.(Session)
	if time.Since(session.CreatedAt) > sessionMaxAge {
		sessionStore.Delete(token)
		return Session{}, false
	}
	return session, true
}

func IsLoggedIn(c *gin.Context) bool {
	_, ok := CurrentSession(c)
	return ok
}

func IsAdmin(c *gin.Context) bool {
	session, ok := CurrentSession(c)
	return ok && session.IsAdmin
}

func SetSession(c *gin.Context, cfg *config.Config, session Session) error {
	token, err := generateSessionToken()
	if err != nil {
		return err
	}
	if old, err := c.Cookie("session"); err == nil {
		sessionStore.Delete(old)
	}
	session.CreatedAt = time.Now()
	sessionStore.Store(token, session)
	setSessionCookie(c, cfg, token, int(sessionMaxAge.Seconds()))
	return nil
}

func ClearSession(c *gin.Context, cfg *config.Config) {
	if old, err := c.Cookie("session"); err == nil {
		sessionStore.Delete(old)
	}
	setSessionCookie(c, cfg, "", -1)
}

func setSessionCookie(c *gin.Context, cfg *config.Config, value string, maxAge int) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie("session", value, maxAge, "/", "", strings.HasPrefix(cfg.Domain, "https"), true)
}

// HashPasswordStrict 使用 bcrypt 对密码进行哈希，失败时返回明确错误（如超过 72 字节）。
func HashPasswordStrict(password string) (string, error) {
	if password == "" {
		return "", fmt.Errorf("密码不能为空")
	}
	if len(password) > 72 {
		return "", fmt.Errorf("密码长度不能超过 72 字节")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("密码哈希失败: %w", err)
	}
	return string(hash), nil
}

// HashPassword 使用bcrypt对密码进行哈希
func HashPassword(password string) string {
	hash, err := HashPasswordStrict(password)
	if err != nil {
		return ""
	}
	return hash
}

// CheckPassword 检查密码是否匹配
// 支持bcrypt和SHA256（向后兼容PHP版本）
func CheckPassword(password, hashedPassword string) bool {
	if strings.HasPrefix(hashedPassword, "$2") {
		return bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password)) == nil
	}

	// 旧格式验证：用于兼容从PHP版本迁移的密码（SHA256格式）
	legacyHasher := NewLegacyPasswordHasher()
	return legacyHasher.VerifyHash(password, hashedPassword)
}

// ValidateLogin 验证登录并返回详细的错误信息
func ValidateLogin(user, password string, cfg *config.Config) (bool, string) {
	// 统一错误消息，防止用户名枚举
	const failMsg = "用户名或密码错误"

	// 检查用户名（使用常量时间比较防止时序攻击）
	userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(cfg.User)) == 1

	// 总是检查密码，防止时序差异泄露用户名是否存在
	passMatch := CheckPassword(password, cfg.Password)

	if !userMatch || !passMatch {
		return false, failMsg
	}

	return true, "登录成功"
}

// GenerateFileName 生成文件名
func GenerateFileName(source string, imgName string) string {
	switch imgName {
	case "source":
		// source 模式使用原始文件名，但必须清理路径分隔符防止目录穿越
		return sanitizeFilename(source)
	case "date":
		return time.Now().Format("150405")
	case "unix":
		return fmt.Sprintf("%d", time.Now().Unix())
	case "md5":
		hash := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		return hex.EncodeToString(hash[:16])
	case "uuid":
		return generateUUID()
	default:
		// default: 时间+随机数转36进制
		randNum, err := rand.Int(rand.Reader, big.NewInt(9000))
		if err != nil {
			// crypto/rand 失败时降级为仅时间戳
			return time.Now().Format("150405070405")
		}
		return fmt.Sprintf("%s%04d", time.Now().Format("150405"), randNum.Int64()+1000)
	}
}

func generateUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// deriveKey 使用HKDF从密钥材料派生安全的加密密钥，并按 secret+salt 缓存结果。
func deriveKey(secret []byte, salt []byte) ([]byte, error) {
	cacheKey := string(salt) + "\x00" + string(secret)
	derivedKeyMu.RLock()
	if key, ok := derivedKeyCache[cacheKey]; ok {
		derivedKeyMu.RUnlock()
		return key, nil
	}
	derivedKeyMu.RUnlock()

	key := make([]byte, 16) // AES-128需要16字节密钥
	hkdfReader := hkdf.New(sha256.New, secret, salt, []byte("easyimage-encryption-key"))
	if _, err := io.ReadFull(hkdfReader, key); err != nil {
		return nil, fmt.Errorf("failed to derive key: %w", err)
	}

	derivedKeyMu.Lock()
	if len(derivedKeyCache) > 32 {
		clear(derivedKeyCache)
	}
	derivedKeyCache[cacheKey] = key
	derivedKeyMu.Unlock()
	return key, nil
}

const tokenV2Prefix = "v2."

func sealToken(data, secret, purpose string) string {
	salt := []byte("easyimage-url-encrypt")
	key, err := deriveKey([]byte(secret), salt)
	if err != nil {
		return ""
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return ""
	}

	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return ""
	}

	sealed := aead.Seal(nonce, nonce, []byte(data), []byte("easyimage:"+purpose))
	return tokenV2Prefix + base64.RawURLEncoding.EncodeToString(sealed)
}

func openToken(token, secret, purpose string) (string, error) {
	if !strings.HasPrefix(token, tokenV2Prefix) {
		return "", fmt.Errorf("invalid token format")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, tokenV2Prefix))
	if err != nil {
		return "", err
	}

	salt := []byte("easyimage-url-encrypt")
	key, err := deriveKey([]byte(secret), salt)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonceSize := aead.NonceSize()
	if len(raw) < nonceSize+aead.Overhead() {
		return "", fmt.Errorf("token too short")
	}

	plaintext, err := aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte("easyimage:"+purpose))
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

func legacyDecryptCFB(encrypted, secret string) (string, error) {
	salt := []byte("easyimage-url-encrypt")
	key, err := deriveKey([]byte(secret), salt)
	if err != nil {
		return "", err
	}

	ciphertext, err := base64.URLEncoding.DecodeString(encrypted)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	if len(ciphertext) < aes.BlockSize {
		return "", fmt.Errorf("ciphertext too short")
	}

	iv := ciphertext[:aes.BlockSize]
	ciphertext = ciphertext[aes.BlockSize:]

	stream := cipher.NewCFBDecrypter(block, iv)
	stream.XORKeyStream(ciphertext, ciphertext)

	return string(ciphertext), nil
}

// EncryptHash 加密路径
func EncryptHash(data string, secret string) string {
	return sealToken(data, secret, "delete")
}

// DecryptHash 解密路径
func DecryptHash(encrypted string, secret string) (string, error) {
	return openToken(encrypted, secret, "delete")
}

// EncryptHideKey 加密隐藏路径
func EncryptHideKey(path string, hideKey string) string {
	return sealToken(path, hideKey, "hide")
}

// DecryptHideKey 解密隐藏路径
func DecryptHideKey(key string, hideKey string) (string, error) {
	if strings.HasPrefix(key, tokenV2Prefix) {
		return openToken(key, hideKey, "hide")
	}
	return legacyDecryptCFB(key, hideKey)
}

// GetFileList 获取文件列表
func GetFileList(pattern string, sortOrder int) []string {
	files, _ := GetFileListLimited(pattern, sortOrder, 0)
	return files
}

// GetFileListLimited returns matching file names and the total match count.
// It avoids building a full file-name slice when callers only need the first N
// entries, which keeps large public/history directories from dominating memory
// and template render time.
func GetFileListLimited(pattern string, sortOrder, limit int) ([]string, int) {
	if err := validateGlobPattern(pattern); err != nil {
		return nil, 0
	}
	dir, filePattern := filepath.Split(pattern)
	if dir == "" || filePattern == "" {
		return nil, 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0
	}

	files := make([]string, 0)
	if limit > 0 {
		files = make([]string, 0, limit)
	} else {
		files = make([]string, 0, len(entries))
	}
	appendMatch := func(name string) {
		if limit <= 0 || len(files) < limit {
			files = append(files, name)
		}
	}

	total := 0
	if sortOrder == 1 {
		for i := len(entries) - 1; i >= 0; i-- {
			entry := entries[i]
			if entry.IsDir() {
				continue
			}
			matched, err := filepath.Match(filePattern, entry.Name())
			if err != nil {
				return nil, 0
			}
			if matched {
				total++
				appendMatch(entry.Name())
			}
		}
		return files, total
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		matched, err := filepath.Match(filePattern, entry.Name())
		if err != nil {
			return nil, 0
		}
		if matched {
			total++
			appendMatch(entry.Name())
		}
	}
	return files, total
}

// internalDirs 系统内部目录集合，不应出现在文件浏览和 URL 列表中。
// 这些目录由系统自动管理（缩略图缓存、回收站、上传分片等），非用户上传内容。
var internalDirs = map[string]bool{
	"cache":   true,
	"suspic":  true,
	"recycle": true,
	"chunks":  true,
	"admin":   true,
	"webp":    true,
}

// IsInternalStoragePath 检查路径的顶层目录是否为系统内部目录。
// 例如 "cache/thumb_xxx" → true, "2026/05/08/file.jpg" → false
func IsInternalStoragePath(relPath string) bool {
	if internalDirs[relPath] {
		return true
	}
	if i := strings.Index(relPath, "/"); i > 0 {
		return internalDirs[relPath[:i]]
	}
	return false
}

// GetDirList 获取目录列表（排除系统内部目录）
func GetDirList(dirPath string) []string {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil
	}

	dirs := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() && !internalDirs[entry.Name()] {
			dirs = append(dirs, entry.Name()+"/")
		}
	}
	return dirs
}

// GetFileCount 获取匹配模式的文件数量（使用 ReadDir 避免 Glob 排序与全路径分配）
func GetFileCount(pattern string) int {
	if err := validateGlobPattern(pattern); err != nil {
		return 0
	}
	dir, filePattern := filepath.Split(pattern)
	if dir == "" || filePattern == "" {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if matched, err := filepath.Match(filePattern, entry.Name()); err == nil && matched {
			count++
		}
	}
	return count
}

// GetFileCountRecursive 递归获取文件数量
func GetFileCountRecursive(dir string) int {
	count := 0
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			count++
		}
		return nil
	})
	return count
}

// CountFilesByExt 按扩展名统计文件
func CountFilesByExt(dir, ext string) int {
	count := 0
	suffix := "." + strings.ToLower(ext)
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), suffix) {
			count++
		}
		return nil
	})
	return count
}

// imageExts 图片文件扩展名集合（包级变量，避免每次调用 IsImageFile 都分配新 map）
var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true,
	".bmp": true, ".webp": true, ".ico": true, ".jfif": true,
	".tif": true, ".tiff": true, ".tga": true, ".svg": true,
}

// IsImageFile 检查文件是否是图片
func IsImageFile(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	return imageExts[ext]
}

// validateGlobPattern 验证glob模式字符串安全性
func validateGlobPattern(pattern string) error {
	// 检查是否包含路径遍历组件
	if strings.Contains(pattern, "..") {
		return fmt.Errorf("invalid pattern: contains path traversal")
	}
	return nil
}

// GetDirectorySize 获取目录大小
func GetDirectorySize(dir string) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil {
			size += info.Size()
		}
		return nil
	})
	return size
}

// DirStats 目录统计结果
type DirStats struct {
	TotalFiles  int
	TotalSize   int64
	ByExt       map[string]int
	DailyCounts map[string]int
}

// CollectDirStats 单次遍历收集目录的文件数、总大小、按扩展名及按 YYYY/MM/DD 日期统计。
func CollectDirStats(dir string) DirStats {
	stats := DirStats{
		ByExt:       make(map[string]int),
		DailyCounts: make(map[string]int),
	}
	cleanDir := filepath.Clean(dir)
	_ = filepath.WalkDir(cleanDir, func(entryPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if entryPath != cleanDir && internalDirs[d.Name()] {
				rel, relErr := filepath.Rel(cleanDir, entryPath)
				if relErr == nil && IsInternalStoragePath(filepath.ToSlash(rel)) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || !IsImageFile(name) {
			return nil
		}
		stats.TotalFiles++
		if info, infoErr := d.Info(); infoErr == nil {
			stats.TotalSize += info.Size()
		}
		if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
			stats.ByExt[ext]++
		}
		if rel, relErr := filepath.Rel(cleanDir, entryPath); relErr == nil {
			slashRel := filepath.ToSlash(rel)
			if len(slashRel) > 10 && slashRel[4] == '/' && slashRel[7] == '/' && slashRel[10] == '/' {
				stats.DailyCounts[slashRel[:10]]++
			}
		}
		return nil
	})
	return stats
}

// FormatSize 格式化文件大小
func FormatSize(bytes int64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)

	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.2fGB", float64(bytes)/float64(GB))
	case bytes >= MB:
		return fmt.Sprintf("%.2fMB", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.2fKB", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// DeleteFile 删除文件
func DeleteFile(path string) error {
	return DeleteFileWithConfig(path, config.Get())
}

// IsS3Image reports whether path resolves to an S3-backed image in metadata.
func IsS3Image(path string, cfg *config.Config) bool {
	if cfg == nil {
		cfg = config.Get()
	}
	cleanedPath := trimConfiguredOrigins(path, cfg)
	metadata, ok := FindImageMetadata(cleanedPath)
	return ok && metadata.StorageType == "s3"
}

// DeleteFileWithConfig 使用指定配置删除图片及其关联缩略图/WebP 副本。
func DeleteFileWithConfig(path string, cfg *config.Config) error {
	if cfg == nil {
		cfg = config.Get()
	}
	cleanedPath := trimConfiguredOrigins(path, cfg)
	metadata, metadataMonth, hasMetadata := FindImageMetadataWithMonth(cleanedPath)
	if hasMetadata && metadata.StorageType == "s3" {
		source, sourceOK := cfg.StorageSourceByID(metadata.StorageSource)
		if !sourceOK || source.Type != "s3" {
			return fmt.Errorf("storage source not found")
		}
		store, err := storage.NewS3Store(context.Background(), source)
		if err != nil {
			return err
		}
		if err := store.Delete(context.Background(), metadata.ObjectKey); err != nil {
			return err
		}
		DeleteImageMetadataInMonth(metadataMonth, cleanedPath)
		return nil
	}

	// 验证并获取安全路径
	safePath, err := getSafePathWithConfig(cleanedPath, cfg)
	if err != nil {
		return err
	}

	if err := os.Remove(safePath); err != nil {
		return err
	}
	cleanupCompanionFiles(cleanedPath, cfg)
	DeleteLocalImageMetadata(cleanedPath)
	return nil
}

func trimConfiguredOrigins(raw string, cfg *config.Config) string {
	cleaned := raw
	for _, origin := range []string{cfg.Domain, cfg.ImageURL} {
		trimmed := strings.TrimRight(origin, "/")
		if trimmed != "" && strings.HasPrefix(cleaned, trimmed) {
			cleaned = strings.TrimPrefix(cleaned, trimmed)
			break
		}
	}
	return cleaned
}

func cleanupCompanionFiles(userPath string, cfg *config.Config) {
	safePath, err := getSafePathWithConfig(userPath, cfg)
	if err != nil {
		return
	}
	baseDir, err := filepath.Abs(filepath.Join(".", cfg.Path))
	if err != nil {
		return
	}
	relFromBase, err := filepath.Rel(baseDir, safePath)
	if err != nil || strings.HasPrefix(relFromBase, "..") {
		return
	}
	thumbName := sanitizeFilename(strings.ReplaceAll(relFromBase, string(filepath.Separator), "_"))
	encodedThumbPath, rawThumbPath := thumbnailCachePaths(filepath.Join(baseDir, "cache"), thumbName)
	_ = os.Remove(rawThumbPath)
	if encodedThumbPath != rawThumbPath {
		_ = os.Remove(encodedThumbPath)
	}

	slashRel := filepath.ToSlash(relFromBase)
	if !strings.HasPrefix(slashRel, "webp/") && !strings.EqualFold(filepath.Ext(relFromBase), ".webp") {
		webpRel := strings.TrimSuffix(relFromBase, filepath.Ext(relFromBase)) + ".webp"
		webpPath := filepath.Join(baseDir, "webp", webpRel)
		_ = os.Remove(webpPath)
		DeleteLocalImageMetadata(strings.TrimRight(cfg.Path, "/") + "/webp/" + filepath.ToSlash(webpRel))
	}
}

func encodeRecycleName(rel string) string {
	var b strings.Builder
	b.Grow(len(rel))
	for i := 0; i < len(rel); i++ {
		ch := rel[i]
		switch {
		case (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '-':
			b.WriteByte(ch)
		case ch == '/':
			b.WriteByte('_')
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func decodeRecycleName(name string) (string, error) {
	withSlashes := strings.ReplaceAll(name, "_", "/")
	return url.PathUnescape(withSlashes)
}

// MoveToRecycle 移动到回收站
func MoveToRecycle(path string, cfg *config.Config) error {
	if cfg == nil {
		cfg = config.Get()
	}
	// 提取相对路径
	relPath := trimConfiguredOrigins(path, cfg)
	relPath = strings.TrimPrefix(relPath, cfg.Path)

	// 验证相对路径安全性
	if strings.Contains(relPath, "..") {
		return fmt.Errorf("invalid path: contains path traversal")
	}

	// 构建源路径 - 使用getSafePath验证
	safeSrcPath, err := getSafePathWithConfig(cfg.Path+relPath, cfg)
	if err != nil {
		return err
	}

	// 构建目标路径 - 使用可逆安全编码
	fileName := encodeRecycleName(relPath)
	dstPath := filepath.Join(".", cfg.Path, "recycle", fileName)

	// 创建回收站目录
	if err := os.MkdirAll(filepath.Join(".", cfg.Path, "recycle"), 0755); err != nil {
		return fmt.Errorf("failed to create recycle directory: %w", err)
	}

	if err := os.Rename(safeSrcPath, dstPath); err != nil {
		return err
	}
	cleanupCompanionFiles(cfg.Path+relPath, cfg)
	DeleteLocalImageMetadata(cfg.Path + relPath)
	return nil
}

// RestoreFromRecycle 从回收站恢复
func RestoreFromRecycle(name string, cfg *config.Config) error {
	if cfg == nil {
		cfg = config.Get()
	}
	// 验证文件名安全性
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, `\`) || filepath.Base(name) != name || strings.HasPrefix(name, ".") {
		return fmt.Errorf("invalid recycle filename")
	}

	// 还原路径
	relPath, err := decodeRecycleName(name)
	if err != nil || relPath == "" || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, `\`) {
		return fmt.Errorf("invalid recycle filename")
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." {
			return fmt.Errorf("invalid path: contains path traversal")
		}
	}
	if IsInternalStoragePath(relPath) {
		return fmt.Errorf("invalid path: internal storage path")
	}

	// 构建源路径 - 回收站中的文件
	srcPath := filepath.Join(".", cfg.Path, "recycle", name)

	// 构建目标路径 - 使用getSafePath验证
	safeDstPath, err := getSafePathWithConfig(cfg.Path+relPath, cfg)
	if err != nil {
		return err
	}

	// 创建目标目录
	if err := os.MkdirAll(filepath.Dir(safeDstPath), 0755); err != nil {
		return fmt.Errorf("failed to create restore directory: %w", err)
	}

	return os.Rename(srcPath, safeDstPath)
}

// DeleteDirectory 删除目录
func DeleteDirectory(path string) error {
	return DeleteDirectoryWithConfig(path, config.Get())
}

// DeleteDirectoryWithConfig 使用指定配置删除目录。
func DeleteDirectoryWithConfig(path string, cfg *config.Config) error {
	if cfg == nil {
		cfg = config.Get()
	}
	safePath, err := getSafePathWithConfig(path, cfg)
	if err != nil {
		return err
	}
	allowedDir, err := filepath.Abs(filepath.Join(".", cfg.Path))
	if err != nil {
		return fmt.Errorf("invalid config path")
	}
	if safePath == allowedDir {
		return fmt.Errorf("cannot delete storage root directory")
	}

	return os.RemoveAll(safePath)
}

// GetImageInfo 获取图片信息
func GetImageInfo(img string, cfg *config.Config) (map[string]interface{}, error) {
	if metadata, ok := FindImageMetadata(img); ok && metadata.StorageType == "s3" {
		url := metadata.URL
		if url == "" {
			if source, sourceOK := cfg.StorageSourceByID(metadata.StorageSource); sourceOK {
				url = storage.PublicURL(source, metadata.ObjectKey)
			}
		}
		displayName := metadata.OriginalName
		if displayName == "" {
			displayName = metadata.StoredName
		}
		return map[string]interface{}{
			"name":         metadata.StoredName,
			"storedName":   metadata.StoredName,
			"originalName": metadata.OriginalName,
			"displayName":  displayName,
			"path":         img,
			"size":         FormatSize(metadata.Size),
			"modTime":      metadata.UploadedAt,
			"url":          url,
		}, nil
	}

	// 验证并获取安全路径
	safePath, err := getSafePathWithConfig(img, cfg)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(safePath)
	if err != nil {
		return nil, err
	}
	metadata, _ := FindImageMetadata(img)
	displayName := info.Name()
	if metadata.OriginalName != "" {
		displayName = metadata.OriginalName
	}

	return map[string]interface{}{
		"name":         info.Name(),
		"storedName":   info.Name(),
		"originalName": metadata.OriginalName,
		"displayName":  displayName,
		"path":         img,
		"size":         FormatSize(info.Size()),
		"modTime":      info.ModTime().Format("2006-01-02 15:04:05"),
		"url":          cfg.Domain + img,
	}, nil
}

// GenerateThumbnail 生成缩略图
func GenerateThumbnail(img string, cfg *config.Config) (string, error) {
	// 验证并获取安全路径（getSafePathWithConfig 内部使用 Rel+Join 打断污点链）
	cleanPath, err := getSafePathWithConfig(img, cfg)
	if err != nil {
		return "", err
	}

	baseDir, _ := filepath.Abs(filepath.Join(".", cfg.Path))
	cacheDir := filepath.Join(baseDir, "cache")
	relFromBase, _ := filepath.Rel(baseDir, cleanPath)
	thumbName := sanitizeFilename(strings.ReplaceAll(relFromBase, string(filepath.Separator), "_"))
	encodedThumbPath, rawThumbPath := thumbnailCachePaths(cacheDir, thumbName)

	if cached, ok := findCachedThumbnail(encodedThumbPath, rawThumbPath); ok {
		return cached, nil
	}

	unlock := lockThumbnail(rawThumbPath)
	defer unlock()

	// Double-check after acquiring the per-thumbnail lock to avoid cache stampedes.
	if cached, ok := findCachedThumbnail(encodedThumbPath, rawThumbPath); ok {
		return cached, nil
	}
	if err := os.MkdirAll(filepath.Dir(encodedThumbPath), 0755); err != nil {
		return "", fmt.Errorf("failed to create cache directory: %w", err)
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create cache directory: %w", err)
	}

	// 打开原始图片（cleanPath 由 getSafePath 通过 Rel+Join 重建，非污点值）
	srcImg, err := imageutil.Open(cleanPath)
	if err != nil {
		// 如果无法打开（如 SVG、动态 WebP 等），复制原文件
		src, err := os.Open(cleanPath)
		if err != nil {
			return "", err
		}
		defer src.Close()

		dst, err := os.Create(rawThumbPath)
		if err != nil {
			return "", err
		}
		defer dst.Close()

		_, err = io.Copy(dst, src)
		return rawThumbPath, err
	}

	// 生成缩略图 - 居中裁剪
	cropped := imageutil.CropToRatio(srcImg, cfg.ThumbnailW, cfg.ThumbnailH)
	thumbImg := imageutil.Resize(cropped, cfg.ThumbnailW, cfg.ThumbnailH)

	// 保存缩略图（如 WebP 无纯 Go 编码器时以 PNG 保存，避免扩展名与内容不匹配及编码失败）
	err = imageutil.Save(thumbImg, encodedThumbPath, imageutil.EncodeOptions{})
	return encodedThumbPath, err
}

func thumbnailCachePaths(cacheDir, thumbName string) (encodedThumbPath, rawThumbPath string) {
	rawThumbPath = filepath.Join(cacheDir, thumbName)
	if imageutil.CanEncode(rawThumbPath) {
		return rawThumbPath, rawThumbPath
	}
	return filepath.Join(cacheDir, "png", thumbName+".png"), rawThumbPath
}

func findCachedThumbnail(encodedThumbPath, rawThumbPath string) (string, bool) {
	if _, err := os.Stat(encodedThumbPath); err == nil {
		return encodedThumbPath, true
	}
	if rawThumbPath != encodedThumbPath {
		if _, err := os.Stat(rawThumbPath); err == nil {
			return rawThumbPath, true
		}
	}
	return "", false
}

// ValidateURLPath 验证 URL 路径参数的安全性。
// 必须在使用用户提供的路径参数前调用（Download、Filer、ImageURLList 等 handler）。
// path.Clean 规范化 URL 路径，原始路径段检查防止 "..\" 绕过。
func ValidateURLPath(pathStr, requiredPrefix string) (string, error) {
	for _, part := range strings.Split(strings.ReplaceAll(pathStr, "\\", "/"), "/") {
		if part == ".." {
			return "", fmt.Errorf("invalid path: contains path traversal")
		}
	}
	// Use path.Clean (not filepath.Clean) for URL paths — filepath.Clean
	// converts "/" to "\" on Windows, breaking the prefix check below.
	cleaned := path.Clean(pathStr)
	if strings.Contains(cleaned, "..") {
		return "", fmt.Errorf("invalid path: contains path traversal")
	}
	// Ensure trailing slash consistency for prefix matching
	if !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	prefix := requiredPrefix
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if !strings.HasPrefix(cleaned, prefix) {
		return "", fmt.Errorf("invalid path: outside allowed directory")
	}
	return cleaned, nil
}

// getSafePath 验证路径并返回安全的文件系统路径
// 使用 filepath.Rel + filepath.Join 模式打断 CodeQL 污点链：
// 先验证用户路径在允许目录内，再用 Rel 提取相对路径，最后从可信基目录重建。
func getSafePath(userPath string) (string, error) {
	return getSafePathWithConfig(userPath, config.Get())
}

func getSafePathWithConfig(userPath string, cfg *config.Config) (string, error) {
	if cfg == nil || cfg.Path == "" {
		return "", fmt.Errorf("invalid config path")
	}

	// 获取允许目录的绝对路径（可信基目录）
	allowedDir, err := filepath.Abs(filepath.Join(".", cfg.Path))
	if err != nil {
		return "", fmt.Errorf("invalid config path")
	}

	// 构建用户路径的绝对路径
	absPath, err := filepath.Abs(filepath.Join(".", userPath))
	if err != nil {
		return "", fmt.Errorf("invalid path")
	}

	// 使用 filepath.Rel 计算相对路径（产生新的非污点值）
	relPath, err := filepath.Rel(allowedDir, absPath)
	if err != nil {
		return "", fmt.Errorf("invalid path")
	}

	// 确保相对路径没有逃逸到上级目录
	if strings.HasPrefix(relPath, "..") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("invalid path: outside allowed directory")
	}

	// 从可信基目录 + 经验证的相对路径重建完整路径
	// 此路径不再携带用户输入的污点标记
	return filepath.Join(allowedDir, relPath), nil
}

// SanitizePath validates that a constructed filesystem path is within the image storage
// directory and returns a cleaned absolute path. Use on paths built from user-influenced
// components (e.g. uploadId) to break CodeQL taint chains.
func SanitizePath(pathStr string) (string, error) {
	cfg := config.Get()
	return SanitizePathForConfig(pathStr, cfg)
}

// SanitizePathForConfig validates a filesystem path against the storage root
// from the provided config instead of the package-level config singleton.
func SanitizePathForConfig(pathStr string, cfg *config.Config) (string, error) {
	pathPrefix := "/i/"
	if cfg != nil && cfg.Path != "" {
		pathPrefix = cfg.Path
	}
	allowedDir, err := filepath.Abs(storageRootForURLPath(pathPrefix))
	if err != nil {
		return "", fmt.Errorf("invalid config path")
	}
	absPath, err := filepath.Abs(filepath.Clean(pathStr))
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	relPath, err := filepath.Rel(allowedDir, absPath)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	if strings.HasPrefix(relPath, "..") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("invalid path: outside allowed directory")
	}
	return filepath.Join(allowedDir, relPath), nil
}

func storageRootForURLPath(pathPrefix string) string {
	if pathPrefix == "" {
		pathPrefix = "/i/"
	}
	if strings.HasPrefix(pathPrefix, "/") || strings.HasPrefix(pathPrefix, `\`) {
		return "." + pathPrefix
	}
	return filepath.Join(".", pathPrefix)
}

// sanitizeFilename 清理文件名，移除危险字符
func sanitizeFilename(name string) string {
	// 只保留字母、数字、下划线、连字符和点
	var result strings.Builder
	for _, c := range name {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			result.WriteRune(c)
		} else {
			result.WriteRune('_')
		}
	}
	return result.String()
}

// uploadLogEntry 上传日志条目（内存缓冲用）
type uploadLogEntry struct {
	FileName string                 `json:"-"`
	Data     map[string]interface{} `json:"-"`
}

// uploadLogBuf 内存中的上传日志缓冲，定期刷盘。
// 避免每次上传都读写整个月度 JSON 文件。
var (
	uploadLogBuf   []uploadLogEntry
	uploadLogMonth string // 缓冲对应的月份 "2006-01"
	uploadLogMu    sync.Mutex
)

func init() {
	// 启动后台定时刷盘（每 60 秒）
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			flushUploadLog()
		}
	}()
}

// flushUploadLog 将内存中的上传日志写入磁盘
func flushUploadLog() {
	uploadLogMu.Lock()
	defer uploadLogMu.Unlock()
	flushUploadLogLocked()
}

func flushUploadLogLocked() {
	if len(uploadLogBuf) == 0 || uploadLogMonth == "" {
		return
	}
	cfg := config.Get()
	if cfg.UploadLogs == 0 {
		uploadLogBuf = nil
		return
	}

	logDir := "admin/logs/upload"
	if err := os.MkdirAll(logDir, 0755); err != nil {
		log.Printf("[UploadLog] 创建日志目录失败: %v", err)
		return
	}
	logFile := filepath.Join(logDir, uploadLogMonth+".json")

	// 读取现有日志
	logs := make(map[string]interface{})
	if data, err := os.ReadFile(logFile); err == nil {
		if err := json.Unmarshal(data, &logs); err != nil {
			log.Printf("[UploadLog] 解析日志文件失败 %s: %v，将覆盖", logFile, err)
		}
	}

	// 合并缓冲中的条目
	for _, entry := range uploadLogBuf {
		logs[entry.FileName] = entry.Data
	}

	// 写入
	data, err := json.MarshalIndent(logs, "", "  ")
	if err != nil {
		log.Printf("[UploadLog] 序列化日志失败: %v", err)
		return
	}
	if err := os.WriteFile(logFile, data, 0644); err != nil {
		log.Printf("[UploadLog] 写入日志文件失败 %s: %v", logFile, err)
		return
	}
	uploadLogBuf = nil
}

// WriteUploadLog 写入上传日志（缓冲到内存，由后台定时刷盘）
func WriteUploadLog(filePath, sourceName, absolutePath string, fileSize int64, from string) {
	cfg := config.Get()
	if cfg.UploadLogs == 0 {
		return
	}

	now := time.Now()
	month := now.Format("2006-01")

	uploadLogMu.Lock()
	defer uploadLogMu.Unlock()

	// 月份切换时先刷盘旧数据
	if uploadLogMonth != month && uploadLogMonth != "" {
		flushUploadLogLocked()
	}
	uploadLogMonth = month

	uploadLogBuf = append(uploadLogBuf, uploadLogEntry{
		FileName: filepath.Base(filePath),
		Data: map[string]interface{}{
			"source": sourceName,
			"date":   now.Format("2006-01-02 15:04:05"),
			"path":   filePath,
			"size":   FormatSize(fileSize),
			"from":   from,
		},
	})
}

// FlushUploadLogNow 立即将上传日志刷盘（供关机前或需要时调用）
func FlushUploadLogNow() {
	flushUploadLog()
}

// IP 上传计数互斥锁，防止并发读写竞态条件
var ipCountMu sync.Mutex

// ipCountCache 内存缓存，避免每次上传都读写磁盘。
// key = "YYYY-MM-DD"，value = map[string]int (ip -> count)
var (
	ipCountCache    map[string]map[string]int
	ipCountCacheDay string // 当前缓存的日期，用于检测日期切换
)

// ipCountDirty 标记缓存是否有未写入磁盘的变更
var ipCountDirty bool

func init() {
	ipCountCache = make(map[string]map[string]int)
	// 启动后台定时刷盘（每 30 秒）
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			flushIPCounts()
		}
	}()
}

// loadIPCounts 从磁盘加载当日的 IP 计数到缓存（仅在首次访问或日期切换时调用，需持锁）
func loadIPCounts(day string) {
	if ipCountCacheDay == day {
		return
	}
	// 日期切换前先刷盘旧数据
	if ipCountCacheDay != "" {
		flushIPCountsLocked()
	}
	ipCountCacheDay = day
	logDir := "admin/logs/ipcounts"
	logFile := filepath.Join(logDir, day+".json")
	counts := make(map[string]int)
	if data, err := os.ReadFile(logFile); err == nil {
		if err := json.Unmarshal(data, &counts); err != nil {
			log.Printf("[IPCount] 解析IP计数文件失败 %s: %v", logFile, err)
		}
	}
	ipCountCache[day] = counts
}

// flushIPCounts 将缓存写入磁盘（无锁版本，由 flushIPCounts 和后台 goroutine 调用）
func flushIPCountsLocked() {
	if !ipCountDirty || ipCountCacheDay == "" {
		return
	}
	logDir := "admin/logs/ipcounts"
	if err := os.MkdirAll(logDir, 0755); err != nil {
		log.Printf("[IPCount] 创建日志目录失败: %v", err)
		return
	}
	logFile := filepath.Join(logDir, ipCountCacheDay+".json")
	counts := ipCountCache[ipCountCacheDay]
	if counts == nil {
		counts = make(map[string]int)
	}
	data, err := json.MarshalIndent(counts, "", "  ")
	if err != nil {
		log.Printf("[IPCount] 序列化IP计数失败: %v", err)
		return
	}
	if err := os.WriteFile(logFile, data, 0644); err != nil {
		log.Printf("[IPCount] 写入IP计数文件失败 %s: %v", logFile, err)
		return
	}
	ipCountDirty = false
}

// flushIPCounts 刷盘（带锁）
func flushIPCounts() {
	ipCountMu.Lock()
	defer ipCountMu.Unlock()
	flushIPCountsLocked()
}

// CheckIPUploadCount 检查IP上传次数（内存缓存，避免每次读写磁盘）
func CheckIPUploadCount(ip string, limit int) bool {
	if limit <= 0 {
		return true
	}

	ipCountMu.Lock()
	defer ipCountMu.Unlock()

	today := time.Now().Format("2006-01-02")
	loadIPCounts(today)

	counts := ipCountCache[today]
	if counts == nil {
		return true
	}
	return counts[ip] < limit
}

// IncrementIPUploadCount 增加IP上传次数（写入内存缓存，由后台定时刷盘）
func IncrementIPUploadCount(ip string) {
	ipCountMu.Lock()
	defer ipCountMu.Unlock()

	today := time.Now().Format("2006-01-02")
	loadIPCounts(today)

	counts := ipCountCache[today]
	if counts == nil {
		counts = make(map[string]int)
		ipCountCache[today] = counts
	}
	counts[ip]++
	ipCountDirty = true
}

// FlushIPCountsNow 立即将 IP 计数刷盘（供关机前或需要时调用）
func FlushIPCountsNow() {
	flushIPCounts()
}
