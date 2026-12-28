package services

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"gorm.io/gorm"
	"oneimg/backend/models"
	"oneimg/backend/storage"
)

// Endpoint changes must not race a cross-bucket reference snapshot during deletion.
var storageTopology sync.RWMutex

// keyedLocks hands out one lock per key and forgets it once nobody holds it.
type keyedLocks[K comparable] struct {
	sync.Mutex
	entries map[K]*keyedLock
}

type keyedLock struct {
	mu   sync.RWMutex
	refs int
}

var (
	objectLocks = keyedLocks[string]{entries: map[string]*keyedLock{}}
	bucketLocks = keyedLocks[int]{entries: map[int]*keyedLock{}}
)

func (l *keyedLocks[K]) lock(key K, exclusive bool) (unlock func()) {
	l.Lock()
	entry := l.entries[key]
	if entry == nil {
		entry = &keyedLock{}
		l.entries[key] = entry
	}
	entry.refs++
	l.Unlock()
	unlockEntry := entry.mu.RUnlock
	if exclusive {
		entry.mu.Lock()
		unlockEntry = entry.mu.Unlock
	} else {
		entry.mu.RLock()
	}
	return func() {
		unlockEntry()
		l.Lock()
		defer l.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.entries, key)
		}
	}
}

func lockBucket(id int, exclusive bool) (unlock func()) { return bucketLocks.lock(id, exclusive) }

// lockObjects takes the locks in sorted order so that overlapping sets cannot deadlock.
func lockObjects(keys []string) (unlock func()) {
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	releases := make([]func(), 0, len(keys))
	for _, key := range keys {
		releases = append(releases, objectLocks.lock(key, true))
	}
	return func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
}

// imageObjects lists the fields of image that name a stored object. Legacy
// records can hold blank values, which name none.
func imageObjects(image *models.Image) []*string {
	var fields []*string
	for _, field := range []*string{&image.Url, &image.Thumbnail, &image.Poster} {
		if strings.TrimSpace(*field) != "" {
			fields = append(fields, field)
		}
	}
	return fields
}

// imageObjectKeys returns the physical identities of the objects of an image in bucket.
func imageObjectKeys(image models.Image, bucket models.Buckets) ([]string, error) {
	bucket = storage.BucketForImage(bucket, image)
	var keys []string
	for _, field := range imageObjects(&image) {
		key, err := storage.PhysicalIdentity(bucket, *field)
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
		keys, err := imageObjectKeys(img, bucket)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			targetKeySet[key] = true
		}
		storageType := storage.BucketForImage(bucket, img).Type
		for _, field := range imageObjects(&img) {
			targetValues[storageType] = append(targetValues[storageType], *field)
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
	for candChunk := range slices.Chunk(candidateValues, refLookupCandidateChunkSize) {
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

// unreferencedImageObjects reduces image to the objects that no other record
// uses. It checks every column of all logical buckets: a legacy key may be
// shared across owners.
func unreferencedImageObjects(db *gorm.DB, image models.Image, bucket models.Buckets, excluded []int) (models.Image, error) {
	var buckets []models.Buckets
	if err := db.Find(&buckets).Error; err != nil {
		return image, err
	}
	referenced, err := findReferencedPhysicalKeys(db, bucket, []models.Image{image}, excluded, buckets)
	if err != nil {
		return image, err
	}
	return deletionTarget(image, bucket, func(key string) bool { return referenced[key] })
}

// deletionTarget reduces image to the objects that deleting it removes: each
// distinct object once, except those that are still in use.
func deletionTarget(image models.Image, bucket models.Buckets, inUse func(key string) bool) (models.Image, error) {
	bucket = storage.BucketForImage(bucket, image)
	seen := make(map[string]bool, 3)
	for _, field := range imageObjects(&image) {
		key, err := storage.PhysicalIdentity(bucket, *field)
		if err != nil {
			return image, err
		}
		if seen[key] || inUse(key) {
			*field = ""
		}
		seen[key] = true
	}
	return image, nil
}

// bucketStores keeps the stores opened for one bucket, by storage type, so that
// a purge does not log in again for every image.
type bucketStores map[string]storage.Store

func (s bucketStores) close() {
	for _, store := range s {
		_ = store.Close()
	}
}

func (s bucketStores) deleteImage(ctx context.Context, image models.Image, bucket models.Buckets) error {
	objects := imageObjects(&image)
	if len(objects) == 0 {
		return nil
	}
	bucket = storage.BucketForImage(bucket, image)
	store := s[bucket.Type]
	if store == nil {
		var err error
		if store, err = storage.DefaultFactory.Open(bucket); err != nil {
			return err
		}
		s[bucket.Type] = store
	}
	for _, key := range objects {
		if err := storage.DeleteIdempotent(ctx, store, *key); err != nil {
			return err
		}
	}
	return nil
}

func deleteStoredImage(ctx context.Context, image models.Image, bucket models.Buckets) error {
	stores := bucketStores{}
	defer stores.close()
	return stores.deleteImage(ctx, image, bucket)
}
