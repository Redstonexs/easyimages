package service

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"easyimage/config"
)

const imageMetadataDir = "admin/logs/metadata"

type ImageMetadata struct {
	Path          string `json:"path"`
	StoredName    string `json:"stored_name"`
	OriginalName  string `json:"original_name"`
	OriginalBase  string `json:"original_base"`
	UploadedAt    string `json:"uploaded_at"`
	Size          int64  `json:"size"`
	From          string `json:"from"`
	StorageSource string `json:"storage_source,omitempty"`
	StorageType   string `json:"storage_type,omitempty"`
	ObjectKey     string `json:"object_key,omitempty"`
	URL           string `json:"url,omitempty"`
	ThumbURL      string `json:"thumb_url,omitempty"`
}

// metadataMonthCacheEntry holds an immutable, pre-normalized monthly metadata map.
// Writers replace the map via copy-on-write so readers can safely inspect cached
// maps without holding imageMetadataMu across iterations or cloning every entry.
type metadataMonthCacheEntry struct {
	exists  bool
	modTime time.Time
	size    int64
	items   map[string]ImageMetadata
}

var (
	imageMetadataMu    sync.RWMutex
	imageMetadataCache = make(map[string]metadataMonthCacheEntry)
)

func SaveImageMetadata(relativePath, originalName string, size int64, from string, uploadedAt time.Time) {
	SaveImageMetadataWithStorage(relativePath, originalName, size, from, uploadedAt, "local", "local", strings.TrimPrefix(relativePath, metadataStoragePrefix()), "", "")
}

func SaveImageMetadataWithStorage(relativePath, originalName string, size int64, from string, uploadedAt time.Time, storageSource, storageType, objectKey, url, thumbURL string) {
	if relativePath == "" || originalName == "" {
		return
	}
	if _, err := ValidateURLPath(relativePath, metadataStoragePrefix()); err != nil {
		log.Printf("[Metadata] invalid image path %q: %v", relativePath, err)
		return
	}
	originalName = OriginalUploadName(originalName)

	metadata := normalizeImageMetadata(ImageMetadata{
		Path:          relativePath,
		StoredName:    filepath.Base(relativePath),
		OriginalName:  originalName,
		OriginalBase:  strings.TrimSuffix(originalName, filepath.Ext(originalName)),
		UploadedAt:    uploadedAt.Format("2006-01-02 15:04:05"),
		Size:          size,
		From:          from,
		StorageSource: storageSource,
		StorageType:   storageType,
		ObjectKey:     objectKey,
		URL:           url,
		ThumbURL:      thumbURL,
	})
	if err := saveImageMetadata(metadata, uploadedAt); err != nil {
		log.Printf("[Metadata] save failed for %s: %v", relativePath, err)
	}
}

func OriginalUploadName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	if name == "." || name == "/" || name == "" {
		return "upload"
	}
	return name
}

func GetImageMetadata(relativePath string) (ImageMetadata, bool) {
	month := metadataMonthFromPath(relativePath)
	metadataPath, err := safeImageMetadataMonthPath(month)
	if err != nil {
		return ImageMetadata{}, false
	}

	items, err := getImageMetadataMonth(metadataPath)
	if err != nil || len(items) == 0 {
		return ImageMetadata{}, false
	}

	metadata, ok := items[relativePath]
	return metadata, ok
}

// FindImageMetadata looks up metadata for relativePath, using the path's
// explicit YYYY/MM month when present or the latest matching monthly record.
func FindImageMetadata(relativePath string) (ImageMetadata, bool) {
	metadata, _, ok := FindImageMetadataWithMonth(relativePath)
	return metadata, ok
}

// FindImageMetadataWithMonth returns the matched metadata entry along with the
// YYYY-MM monthly file it was stored in.
func FindImageMetadataWithMonth(relativePath string) (ImageMetadata, string, bool) {
	if relativePath == "" {
		return ImageMetadata{}, "", false
	}
	if month, explicit := explicitMetadataMonthFromPath(relativePath); explicit {
		if metadataPath, err := safeImageMetadataMonthPath(month); err == nil {
			if items, err := getImageMetadataMonth(metadataPath); err == nil {
				if metadata, ok := items[relativePath]; ok {
					return metadata, month, true
				}
			}
		}
		return ImageMetadata{}, "", false
	}
	return OpenMetadataSnapshot().Lookup(relativePath)
}

// DeleteImageMetadataInMonth removes relativePath only from the specified
// monthly metadata file so same-path entries in other months/buckets remain intact.
func DeleteImageMetadataInMonth(month, relativePath string) {
	if relativePath == "" || month == "" {
		return
	}
	imageMetadataMu.Lock()
	defer imageMetadataMu.Unlock()

	metadataPath, err := safeImageMetadataMonthPath(month)
	if err != nil {
		return
	}
	deleteImageMetadataFromFileLocked(metadataPath, relativePath, nil)
}

// DeleteLocalImageMetadata removes non-S3 metadata entries for relativePath
// without disturbing S3 records in other months that share the same custom path.
func DeleteLocalImageMetadata(relativePath string) {
	deleteImageMetadataWithFilter(relativePath, func(metadata ImageMetadata) bool {
		return metadata.StorageType != "s3"
	})
}

func DeleteImageMetadata(relativePath string) {
	deleteImageMetadataWithFilter(relativePath, nil)
}

func deleteImageMetadataWithFilter(relativePath string, shouldDelete func(ImageMetadata) bool) {
	if relativePath == "" {
		return
	}

	imageMetadataMu.Lock()
	defer imageMetadataMu.Unlock()

	if month, explicit := explicitMetadataMonthFromPath(relativePath); explicit {
		metadataPath, err := safeImageMetadataMonthPath(month)
		if err != nil {
			return
		}
		deleteImageMetadataFromFileLocked(metadataPath, relativePath, shouldDelete)
		return
	}

	files, err := os.ReadDir(imageMetadataDir)
	if err != nil || len(files) == 0 {
		return
	}
	absDir, err := filepath.Abs(imageMetadataDir)
	if err != nil {
		return
	}
	for _, file := range files {
		month, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || !file.Type().IsRegular() || !isValidMetadataMonth(month) {
			continue
		}
		deleteImageMetadataFromFileLocked(filepath.Join(absDir, file.Name()), relativePath, shouldDelete)
	}
}

func deleteImageMetadataFromFileLocked(metadataPath, relativePath string, shouldDelete func(ImageMetadata) bool) {
	items, err := loadImageMetadataMonthLocked(metadataPath)
	if err != nil || len(items) == 0 {
		return
	}
	metadata, ok := items[relativePath]
	if !ok {
		return
	}
	if shouldDelete != nil && !shouldDelete(metadata) {
		return
	}
	next := maps.Clone(items)
	delete(next, relativePath)
	if err := writeImageMetadataMonthLocked(metadataPath, next); err != nil {
		log.Printf("[Metadata] delete failed for %s: %v", relativePath, err)
	}
}

func LoadImageMetadataForDate(datePath string) map[string]ImageMetadata {
	month := metadataMonthFromDatePath(datePath)
	metadataPath, err := safeImageMetadataMonthPath(month)
	if err != nil {
		return map[string]ImageMetadata{}
	}

	items, err := getImageMetadataMonth(metadataPath)
	if err != nil || len(items) == 0 {
		return map[string]ImageMetadata{}
	}

	result := make(map[string]ImageMetadata)
	needle := "/" + strings.Trim(datePath, "/") + "/"
	for p, metadata := range items {
		if strings.Contains(p, needle) {
			result[p] = metadata
		}
	}
	return result
}

func ListImageMetadataForDate(datePath string, sortDesc bool) []ImageMetadata {
	items := LoadImageMetadataForDate(datePath)
	list := make([]ImageMetadata, 0, len(items))
	for _, metadata := range items {
		list = append(list, metadata)
	}
	sort.Slice(list, func(i, j int) bool {
		if sortDesc {
			return list[i].UploadedAt > list[j].UploadedAt
		}
		return list[i].UploadedAt < list[j].UploadedAt
	})
	return list
}

// MetadataSnapshot provides lock-free, zero-copy read access across every
// cached monthly metadata file without merging all entries into a new map.
type MetadataSnapshot struct {
	byMonth    map[string]map[string]ImageMetadata
	monthNames []string
}

// OpenMetadataSnapshot collects references to the current immutable monthly
// metadata maps ordered from newest month to oldest.
func OpenMetadataSnapshot() MetadataSnapshot {
	files, err := os.ReadDir(imageMetadataDir)
	if err != nil || len(files) == 0 {
		return MetadataSnapshot{}
	}
	absDir, err := filepath.Abs(imageMetadataDir)
	if err != nil {
		return MetadataSnapshot{}
	}

	snapshot := MetadataSnapshot{
		byMonth:    make(map[string]map[string]ImageMetadata, len(files)),
		monthNames: make([]string, 0, len(files)),
	}
	for _, file := range files {
		month, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || !file.Type().IsRegular() || !isValidMetadataMonth(month) {
			continue
		}
		items, err := getImageMetadataMonth(filepath.Join(absDir, file.Name()))
		if err != nil {
			log.Printf("[Metadata] could not load %s: %v", file.Name(), err)
			continue
		}
		if len(items) == 0 {
			continue
		}
		snapshot.byMonth[month] = items
		snapshot.monthNames = append(snapshot.monthNames, month)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(snapshot.monthNames)))
	return snapshot
}

// Lookup returns the metadata entry and its YYYY-MM month for relativePath.
// Paths with an explicit YYYY/MM segment only check that month; custom paths
// resolve to the newest matching month.
func (s MetadataSnapshot) Lookup(relativePath string) (ImageMetadata, string, bool) {
	if relativePath == "" || len(s.monthNames) == 0 {
		return ImageMetadata{}, "", false
	}
	if month, ok := explicitMetadataMonthFromPath(relativePath); ok {
		if items := s.byMonth[month]; items != nil {
			if metadata, found := items[relativePath]; found {
				return metadata, month, true
			}
		}
		return ImageMetadata{}, "", false
	}
	for _, month := range s.monthNames {
		if metadata, found := s.byMonth[month][relativePath]; found {
			return metadata, month, true
		}
	}
	return ImageMetadata{}, "", false
}

// Get returns the metadata entry for relativePath, matching Lookup semantics.
func (s MetadataSnapshot) Get(relativePath string) (ImageMetadata, bool) {
	metadata, _, ok := s.Lookup(relativePath)
	return metadata, ok
}

// ForEach iterates over metadata entries in descending month order, visiting
// each path at most once with the same record Lookup returns.
func (s MetadataSnapshot) ForEach(fn func(path string, metadata ImageMetadata) bool) {
	if len(s.monthNames) == 0 {
		return
	}
	seen := make(map[string]bool)
	for _, month := range s.monthNames {
		items := s.byMonth[month]
		for p, metadata := range items {
			if explicitMonth, ok := explicitMetadataMonthFromPath(p); ok {
				if explicitMonth != month {
					continue
				}
			} else {
				if seen[p] {
					continue
				}
				seen[p] = true
			}
			if !fn(p, metadata) {
				return
			}
		}
	}
}

// LoadImageMetadata covers every month, including uploads made to custom folders.
func LoadImageMetadata() map[string]ImageMetadata {
	snapshot := OpenMetadataSnapshot()
	total := 0
	for _, month := range snapshot.monthNames {
		total += len(snapshot.byMonth[month])
	}
	result := make(map[string]ImageMetadata, total)
	snapshot.ForEach(func(p string, metadata ImageMetadata) bool {
		result[p] = metadata
		return true
	})
	return result
}

func normalizeImageMetadata(metadata ImageMetadata) ImageMetadata {
	if metadata.StorageSource == "" {
		metadata.StorageSource = "local"
	}
	if metadata.StorageType == "" {
		metadata.StorageType = "local"
	}
	if metadata.ObjectKey == "" {
		metadata.ObjectKey = strings.TrimPrefix(metadata.Path, metadataStoragePrefix())
	}
	return metadata
}

func MetadataMatchesQuery(metadata ImageMetadata, storedName, query string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	return strings.Contains(strings.ToLower(storedName), query) ||
		strings.Contains(strings.ToLower(metadata.StoredName), query) ||
		strings.Contains(strings.ToLower(metadata.OriginalName), query) ||
		strings.Contains(strings.ToLower(metadata.OriginalBase), query)
}

func saveImageMetadata(metadata ImageMetadata, uploadedAt time.Time) error {
	month := metadataMonthForSave(metadata.Path, uploadedAt)
	metadataPath, err := safeImageMetadataMonthPath(month)
	if err != nil {
		return err
	}

	imageMetadataMu.Lock()
	defer imageMetadataMu.Unlock()

	items, err := loadImageMetadataMonthLocked(metadataPath)
	if err != nil {
		return err
	}
	next := make(map[string]ImageMetadata, len(items)+1)
	maps.Copy(next, items)
	next[metadata.Path] = metadata
	return writeImageMetadataMonthLocked(metadataPath, next)
}

// getImageMetadataMonth returns a cached immutable monthly metadata map using
// RLock on hits, validating against file stat so out-of-band updates or test
// chdir are always observed without re-parsing the JSON on every lookup.
func getImageMetadataMonth(metadataPath string) (map[string]ImageMetadata, error) {
	info, statErr := os.Stat(metadataPath)
	exists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, statErr
	}

	imageMetadataMu.RLock()
	cached, ok := imageMetadataCache[metadataPath]
	if ok {
		if !exists && !cached.exists {
			imageMetadataMu.RUnlock()
			return nil, nil
		}
		if exists && cached.exists && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
			imageMetadataMu.RUnlock()
			return cached.items, nil
		}
	}
	imageMetadataMu.RUnlock()

	imageMetadataMu.Lock()
	defer imageMetadataMu.Unlock()
	return loadImageMetadataMonthLocked(metadataPath)
}

func loadImageMetadataMonthLocked(metadataPath string) (map[string]ImageMetadata, error) {
	info, statErr := os.Stat(metadataPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			imageMetadataCache[metadataPath] = metadataMonthCacheEntry{exists: false}
			return nil, nil
		}
		return nil, statErr
	}

	if cached, ok := imageMetadataCache[metadataPath]; ok && cached.exists && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return cached.items, nil
	}

	data, err := os.ReadFile(metadataPath)
	if err != nil {
		if os.IsNotExist(err) {
			imageMetadataCache[metadataPath] = metadataMonthCacheEntry{exists: false}
			return nil, nil
		}
		return nil, err
	}
	items := make(map[string]ImageMetadata)
	if len(data) > 0 {
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, err
		}
		for p, metadata := range items {
			items[p] = normalizeImageMetadata(metadata)
		}
	}
	imageMetadataCache[metadataPath] = metadataMonthCacheEntry{
		exists:  true,
		modTime: info.ModTime(),
		size:    info.Size(),
		items:   items,
	}
	return items, nil
}

func writeImageMetadataMonthLocked(metadataPath string, items map[string]ImageMetadata) error {
	if err := os.MkdirAll(filepath.Dir(metadataPath), 0755); err != nil {
		return err
	}
	if len(items) == 0 {
		if err := os.Remove(metadataPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		imageMetadataCache[metadataPath] = metadataMonthCacheEntry{exists: false}
		return nil
	}
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	if err := os.WriteFile(metadataPath, data, 0644); err != nil {
		return err
	}
	if info, err := os.Stat(metadataPath); err == nil {
		imageMetadataCache[metadataPath] = metadataMonthCacheEntry{
			exists:  true,
			modTime: info.ModTime(),
			size:    info.Size(),
			items:   items,
		}
	} else {
		delete(imageMetadataCache, metadataPath)
	}
	return nil
}

func safeImageMetadataMonthPath(month string) (string, error) {
	if !isValidMetadataMonth(month) {
		return "", fmt.Errorf("invalid metadata month")
	}
	return filepath.Abs(filepath.Join(imageMetadataDir, month+".json"))
}

func explicitMetadataMonthFromPath(relativePath string) (string, bool) {
	parts := strings.Split(strings.Trim(relativePath, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if len(parts[i]) == 4 && len(parts[i+1]) == 2 && isDigits(parts[i]) && isDigits(parts[i+1]) {
			return parts[i] + "-" + parts[i+1], true
		}
	}
	return "", false
}

func metadataMonthForSave(relativePath string, uploadedAt time.Time) string {
	if month, ok := explicitMetadataMonthFromPath(relativePath); ok {
		return month
	}
	if !uploadedAt.IsZero() {
		return uploadedAt.Format("2006-01")
	}
	return time.Now().Format("2006-01")
}

func metadataMonthFromPath(relativePath string) string {
	if month, ok := explicitMetadataMonthFromPath(relativePath); ok {
		return month
	}
	return time.Now().Format("2006-01")
}

func metadataMonthFromDatePath(datePath string) string {
	parts := strings.Split(strings.Trim(datePath, "/"), "/")
	if len(parts) >= 2 && len(parts[0]) == 4 && len(parts[1]) == 2 && isDigits(parts[0]) && isDigits(parts[1]) {
		return parts[0] + "-" + parts[1]
	}
	return ""
}

func isValidMetadataMonth(month string) bool {
	if len(month) != len("2006-01") || month[4] != '-' {
		return false
	}
	if !isDigits(month[:4]) || !isDigits(month[5:]) {
		return false
	}
	monthNumber, err := strconv.Atoi(month[5:])
	return err == nil && monthNumber >= 1 && monthNumber <= 12
}

func metadataStoragePrefix() string {
	cfg := config.Get()
	if cfg != nil && cfg.Path != "" {
		return cfg.Path
	}
	return "/i/"
}

func isDigits(value string) bool {
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return value != ""
}
