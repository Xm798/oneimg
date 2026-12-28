package services

import (
	"errors"
	"maps"
	"slices"
	"sort"
	"sync"

	"gorm.io/gorm"
	"oneimg/backend/models"
	"oneimg/backend/storage"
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

func imageObjectKeys(image models.Image, bucket models.Buckets) ([]string, error) {
	bucket = storage.BucketForImage(bucket, image)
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
	targetValues := make(map[string][]string)
	for _, img := range images {
		effective := storage.BucketForImage(bucket, img)
		for _, value := range []string{img.Url, img.Thumbnail, img.Poster} {
			if value == "" {
				continue
			}
			key, err := physicalIdentity(effective, value)
			if err != nil {
				return nil, err
			}
			targetKeySet[key] = true
			targetValues[effective.Type] = append(targetValues[effective.Type], value)
		}
	}
	referenced := make(map[string]bool)

	var targetNamespaces []storage.Namespace
	candidateSet := make(map[string]struct{})
	for storageType, values := range targetValues {
		target := bucket
		target.Type = storageType
		targetNS, err := storage.BucketNamespace(target)
		if err != nil {
			return nil, err
		}
		targetNamespaces = append(targetNamespaces, targetNS)
		// Local records can sit in a bucket of any type. They all share one
		// namespace, which targetNS covers when the target is local.
		ownerNamespaces := []storage.Namespace{targetNS}
		for _, owner := range allBuckets {
			if !storage.SameFamily(storageType, owner.Type) {
				continue
			}
			ownerNS, nsErr := storage.BucketNamespace(owner)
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
			if targetNS.Overlaps(ownerNS) {
				ownerNamespaces = append(ownerNamespaces, ownerNS)
			}
		}
		for _, ownerNS := range ownerNamespaces {
			for _, value := range values {
				for _, alias := range targetNS.KeyAliases(value, ownerNS) {
					candidateSet[alias] = struct{}{}
				}
			}
		}
	}
	candidateValues := slices.Sorted(maps.Keys(candidateSet))

	bucketByID := make(map[int]models.Buckets, len(allBuckets))
	for _, owner := range allBuckets {
		bucketByID[owner.Id] = owner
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
			query := db.Select("id", "bucket_id", "storage", "url", "thumbnail", "poster").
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
				owner, ok := bucketByID[row.BucketId]
				if !ok {
					continue
				}
				// Unusable buckets of the target's storage family were rejected above.
				// An error here means that the record's bucket has no config for the
				// record's storage type, so the record names no object.
				rowNS, err := storage.BucketNamespace(storage.BucketForImage(owner, row))
				if err != nil || !slices.ContainsFunc(targetNamespaces, rowNS.Overlaps) {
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
	effective := storage.BucketForImage(bucket, image)
	for _, field := range []*string{&target.Url, &target.Thumbnail, &target.Poster} {
		if *field == "" {
			continue
		}
		key, err := physicalIdentity(effective, *field)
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
	bucket = storage.BucketForImage(bucket, image)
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
