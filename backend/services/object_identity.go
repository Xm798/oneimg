package services

import (
	"errors"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gorm.io/gorm"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/ftp"
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/storageobject"
)

// Endpoint changes must not race a cross-bucket reference snapshot during deletion.
var storageTopology sync.RWMutex

type identityLock struct {
	mu   sync.Mutex
	refs int
}

var objectLocks = struct {
	sync.Mutex
	entries map[string]*identityLock
}{entries: map[string]*identityLock{}}

type bucketLock struct {
	mu   sync.RWMutex
	refs int
}

var bucketLocks = struct {
	sync.Mutex
	entries map[int]*bucketLock
}{entries: map[int]*bucketLock{}}

func lockBucket(id int, exclusive bool) func() {
	bucketLocks.Lock()
	entry := bucketLocks.entries[id]
	if entry == nil {
		entry = &bucketLock{}
		bucketLocks.entries[id] = entry
	}
	entry.refs++
	bucketLocks.Unlock()
	if exclusive {
		entry.mu.Lock()
	} else {
		entry.mu.RLock()
	}
	return func() {
		if exclusive {
			entry.mu.Unlock()
		} else {
			entry.mu.RUnlock()
		}
		bucketLocks.Lock()
		defer bucketLocks.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(bucketLocks.entries, id)
		}
	}
}

func lockObjects(keys []string) func() {
	sort.Strings(keys)
	var releases []func()
	last := ""
	for _, key := range keys {
		if key == last {
			continue
		}
		last = key
		objectLocks.Lock()
		entry := objectLocks.entries[key]
		if entry == nil {
			entry = &identityLock{}
			objectLocks.entries[key] = entry
		}
		entry.refs++
		objectLocks.Unlock()
		entry.mu.Lock()
		releases = append(releases, func() {
			entry.mu.Unlock()
			objectLocks.Lock()
			defer objectLocks.Unlock()
			entry.refs--
			if entry.refs == 0 {
				delete(objectLocks.entries, key)
			}
		})
	}
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
}

func physicalIdentity(bucket models.Buckets, key string) (string, error) {
	return storage.PhysicalIdentity(bucket, key)
}

func normalizedPhysicalEndpoint(raw string) (string, error) {
	return storage.NormalizedPhysicalEndpoint(raw)
}

func imageObjectKeys(image models.Image, bucket models.Buckets) ([]string, error) {
	var keys []string
	for _, value := range []string{image.Url, image.Thumbnail, image.Poster} {
		if value == "" {
			continue
		}
		key, err := physicalIdentity(bucket, value)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

const (
	refLookupCandidateChunkSize = 400
	refLookupExcludedSQLMax     = 250
)

type physicalNamespace struct {
	family      string
	endpoint    string
	bucket      string
	basePath    string
	rawBasePath string
}

func sameStorageFamily(a, b string) bool {
	if a == b {
		return true
	}
	return (a == "s3" || a == "r2") && (b == "s3" || b == "r2")
}

func bucketPhysicalNamespace(bucket models.Buckets) (physicalNamespace, error) {
	if bucket.Type == "default" {
		return physicalNamespace{family: "default"}, nil
	}
	get := func(key string) string { return secureconfig.GetString(bucket.Config, key) }
	if bucket.Type == "s3" || bucket.Type == "r2" {
		prefix := bucket.Type
		endpoint, err := normalizedPhysicalEndpoint(get(prefix + "_endpoint"))
		bucketName := get(prefix + "_bucket")
		if err != nil || bucketName == "" {
			return physicalNamespace{}, errors.New("unknown physical bucket identity")
		}
		return physicalNamespace{family: "object", endpoint: endpoint, bucket: bucketName}, nil
	}
	if bucket.Type == "webdav" {
		u, err := url.Parse(get("webdav_url"))
		if err != nil {
			return physicalNamespace{}, err
		}
		endpoint, err := normalizedPhysicalEndpoint(u.Scheme + "://" + u.Host)
		if err != nil {
			return physicalNamespace{}, err
		}
		rawBase := strings.Trim(u.Path, "/")
		return physicalNamespace{
			family:      "webdav",
			endpoint:    endpoint,
			basePath:    path.Clean("/" + rawBase),
			rawBasePath: rawBase,
		}, nil
	}
	if bucket.Type == "ftp" {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(get("ftp_host")), "["), "]"))
		port := secureconfig.GetInt(bucket.Config, "ftp_port")
		if port == 0 {
			port = 21
		}
		if host == "" {
			return physicalNamespace{}, errors.New("unknown FTP identity")
		}
		return physicalNamespace{family: "ftp", endpoint: net.JoinHostPort(host, strconv.Itoa(port))}, nil
	}
	return physicalNamespace{}, errors.New("unsupported physical identity")
}

func (n physicalNamespace) sharesNamespace(other physicalNamespace) bool {
	if n.family != other.family {
		return false
	}
	switch n.family {
	case "default":
		return true
	case "object":
		return n.endpoint == other.endpoint && n.bucket == other.bucket
	case "webdav", "ftp":
		return n.endpoint == other.endpoint
	default:
		return false
	}
}

func candidateColumnValues(targetNS physicalNamespace, targetRaw string, ownerNS physicalNamespace) []string {
	var out []string
	add := func(v string) {
		if v != "" {
			out = append(out, v)
		}
	}
	switch targetNS.family {
	case "default":
		rel, err := storageobject.SafeLocalPath(targetRaw)
		if err == nil {
			clean := filepath.ToSlash(rel)
			add(clean)
			add("/" + clean)
			if strings.HasPrefix(clean, "data/thumbnails/") {
				thumbRel := strings.TrimPrefix(clean, "data/")
				add(thumbRel)
				add("/" + thumbRel)
			}
		}
		add(targetRaw)
	case "object":
		trimmed := strings.TrimPrefix(targetRaw, "/")
		add(trimmed)
		add("/" + trimmed)
		add(targetRaw)
	case "webdav":
		targetFull := path.Clean("/" + targetNS.rawBasePath + "/" + strings.ReplaceAll(targetRaw, "\\", "/"))
		if ownerNS.basePath == "/" {
			rel := strings.TrimPrefix(targetFull, "/")
			if rel != "" {
				add(rel)
				add("/" + rel)
			} else {
				add("/")
			}
		} else if strings.HasPrefix(targetFull, ownerNS.basePath+"/") {
			rel := strings.TrimPrefix(targetFull, ownerNS.basePath+"/")
			add(rel)
			add("/" + rel)
		} else if targetFull == ownerNS.basePath {
			add("/")
		}
		if ownerNS.basePath == targetNS.basePath {
			add(targetRaw)
		}
	case "ftp":
		objPath := ftp.ObjectPath(targetRaw)
		add(objPath)
		add("/" + objPath)
		add(targetRaw)
	}
	return out
}

// findReferencedPhysicalKeys checks whether any non-excluded image row across all matching buckets
// still references the physical objects of images in bucket, using bounded indexed queries.
func findReferencedPhysicalKeys(
	db *gorm.DB,
	bucket models.Buckets,
	images []models.Image,
	excludedIDs []int,
	allBuckets []models.Buckets,
) (map[string]bool, error) {
	targetKeySet := make(map[string]bool, len(images)*3)
	targetValues := make([]string, 0, len(images)*3)
	seenTargetVal := make(map[string]struct{}, len(images)*3)
	for _, img := range images {
		for _, value := range []string{img.Url, img.Thumbnail, img.Poster} {
			if value == "" {
				continue
			}
			key, err := physicalIdentity(bucket, value)
			if err != nil {
				return nil, err
			}
			targetKeySet[key] = true
			if _, ok := seenTargetVal[value]; !ok {
				seenTargetVal[value] = struct{}{}
				targetValues = append(targetValues, value)
			}
		}
	}
	referenced := make(map[string]bool)
	if len(targetKeySet) == 0 {
		return referenced, nil
	}

	targetNS, err := bucketPhysicalNamespace(bucket)
	if err != nil {
		return nil, err
	}

	ownerByID := make(map[int]models.Buckets)
	candidateSet := make(map[string]struct{}, len(targetValues)*4)
	candidateValues := make([]string, 0, len(targetValues)*4)

	for _, owner := range allBuckets {
		if !sameStorageFamily(bucket.Type, owner.Type) {
			continue
		}
		ownerNS, nsErr := bucketPhysicalNamespace(owner)
		if nsErr != nil {
			var probe models.Image
			probeErr := db.Select("id").Where("bucket_id = ?", owner.Id).Limit(1).Take(&probe).Error
			if probeErr == nil {
				return nil, nsErr
			}
			if !errors.Is(probeErr, gorm.ErrRecordNotFound) {
				return nil, probeErr
			}
			continue
		}
		if !targetNS.sharesNamespace(ownerNS) {
			continue
		}
		ownerMatched := false
		for _, rawVal := range targetValues {
			for _, cand := range candidateColumnValues(targetNS, rawVal, ownerNS) {
				ownerMatched = true
				if _, ok := candidateSet[cand]; !ok {
					candidateSet[cand] = struct{}{}
					candidateValues = append(candidateValues, cand)
				}
			}
		}
		if ownerMatched {
			ownerByID[owner.Id] = owner
		}
	}

	if len(ownerByID) == 0 || len(candidateValues) == 0 {
		return referenced, nil
	}

	excludedSet := make(map[int]struct{}, len(excludedIDs))
	for _, id := range excludedIDs {
		excludedSet[id] = struct{}{}
	}
	useSQLExclude := len(excludedIDs) > 0 && len(excludedIDs) <= refLookupExcludedSQLMax

	// Buckets are filtered in Go: a bucket_id condition could make the planner
	// scan a whole bucket instead of using the selective path indexes.
	for cStart := 0; cStart < len(candidateValues); cStart += refLookupCandidateChunkSize {
		cEnd := cStart + refLookupCandidateChunkSize
		if cEnd > len(candidateValues) {
			cEnd = len(candidateValues)
		}
		candChunk := candidateValues[cStart:cEnd]

		for _, column := range []string{"url", "thumbnail", "poster"} {
			var rows []models.Image
			query := db.Select("id", "bucket_id", "url", "thumbnail", "poster").
				Where(column+" IN ?", candChunk)
			if useSQLExclude {
				query = query.Where("id NOT IN ?", excludedIDs)
			}
			if err := query.Find(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				if _, skip := excludedSet[row.Id]; skip {
					continue
				}
				owner, ok := ownerByID[row.BucketId]
				if !ok {
					continue
				}
				keys, err := imageObjectKeys(row, owner)
				if err != nil {
					return nil, err
				}
				for _, key := range keys {
					if targetKeySet[key] {
						referenced[key] = true
					}
				}
			}
		}
	}

	return referenced, nil
}

// Cross-check both columns and all logical buckets: a legacy key may be shared across owners.
func unreferencedImageObjects(db *gorm.DB, image models.Image, bucket models.Buckets, excluded []int) (models.Image, error) {
	var buckets []models.Buckets
	if err := db.Find(&buckets).Error; err != nil {
		return image, err
	}
	referenced, err := findReferencedPhysicalKeys(db, bucket, []models.Image{image}, excluded, buckets)
	if err != nil {
		return image, err
	}
	target := image
	for _, field := range []*string{&target.Url, &target.Thumbnail, &target.Poster} {
		if *field == "" {
			continue
		}
		key, err := physicalIdentity(bucket, *field)
		if err != nil {
			return target, err
		}
		if referenced[key] {
			*field = ""
		}
	}
	return target, nil
}

func distinctDeletionTarget(image models.Image, bucket models.Buckets, seen map[string]bool) (models.Image, error) {
	for _, field := range []*string{&image.Url, &image.Thumbnail, &image.Poster} {
		if *field == "" {
			continue
		}
		key, err := physicalIdentity(bucket, *field)
		if err != nil {
			return image, err
		}
		if seen[key] {
			*field = ""
		} else {
			seen[key] = true
		}
	}
	return image, nil
}

// Report only; never move, copy, rename or deduplicate historical objects automatically.
func CountSharedPhysicalObjects(db *gorm.DB) (int, error) {
	var records []models.Image
	if err := db.Find(&records).Error; err != nil {
		return 0, err
	}
	var buckets []models.Buckets
	if err := db.Find(&buckets).Error; err != nil {
		return 0, err
	}
	byID := map[int]models.Buckets{}
	for _, bucket := range buckets {
		byID[bucket.Id] = bucket
	}
	counts := map[string]int{}
	for _, record := range records {
		keys, err := imageObjectKeys(record, byID[record.BucketId])
		if err != nil {
			continue
		}
		seen := map[string]bool{}
		for _, key := range keys {
			if !seen[key] {
				counts[key]++
				seen[key] = true
			}
		}
	}
	total := 0
	for _, count := range counts {
		if count > 1 {
			total++
		}
	}
	return total, nil
}
