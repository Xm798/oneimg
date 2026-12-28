package services

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"

	"gorm.io/gorm"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/storageobject"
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

// objectFields returns the fields of image in the order of database.ObjectColumns.
func objectFields(image *models.Image) []*string {
	return []*string{&image.Url, &image.Thumbnail, &image.Poster}
}

// Legacy records can hold blank values, which name no object.
func namesObject(key string) bool { return strings.TrimSpace(key) != "" }

// imageObjects lists the fields of image that name a stored object.
func imageObjects(image *models.Image) []*string {
	return slices.DeleteFunc(objectFields(image), func(field *string) bool { return !namesObject(*field) })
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

// Purged batches can hold more names than one statement should bind.
const objectNameChunkSize = 400

// objectReferences describes the use of a set of objects by records outside of it.
type objectReferences struct {
	used map[string]bool
	// unclear maps an object to a record that has an object of the same name in
	// a location that cannot be determined, and that may therefore use it.
	unclear map[string]int
}

// blocker returns the record that makes it unsafe to decide about the objects in keys.
func (r objectReferences) blocker(keys []string) (imageID int, blocked bool) {
	for _, key := range keys {
		if id, ok := r.unclear[key]; ok && !r.used[key] {
			return id, true
		}
	}
	return 0, false
}

func logUnresolvableImages(bucketID int, imageIDs ...int) {
	log.Printf("无法确定存储 %d 中图片 %v 的文件位置，已保留其文件和记录", bucketID, imageIDs)
}

func logUnclearReference(imageID, blocker int) {
	log.Printf("无法确定记录 %d 的同名文件所在位置，已保留图片 %d 的文件和记录", blocker, imageID)
}

type referenceTarget struct {
	identity    string
	storageType string
	namespace   storage.Namespace
}

// referenceTargets resolves the objects of images, grouped by object name.
func referenceTargets(db *gorm.DB, bucket models.Buckets, images []models.Image) (map[string][]referenceTarget, error) {
	columns := []string{"id"}
	for _, column := range database.ObjectColumns() {
		columns = append(columns, database.ObjectNameSQL(column)+" AS "+column)
	}
	ids := make([]int, 0, len(images))
	for _, image := range images {
		ids = append(ids, image.Id)
	}
	// The database derives the names, so that they compare equal to its index.
	var named []models.Image
	if err := db.Select(strings.Join(columns, ", ")).Where("id IN ?", ids).Find(&named).Error; err != nil {
		return nil, err
	}
	names := make(map[int]models.Image, len(named))
	for _, image := range named {
		names[image.Id] = image
	}

	targets := map[string][]referenceTarget{}
	for _, image := range images {
		imageNames, ok := names[image.Id]
		if !ok {
			return nil, gorm.ErrRecordNotFound
		}
		location := storage.BucketForImage(bucket, image)
		namespace, err := storage.BucketNamespace(location)
		if err != nil {
			return nil, err
		}
		for i, field := range objectFields(&image) {
			if !namesObject(*field) {
				continue
			}
			identity, err := namespace.Identity(*field)
			if err != nil {
				return nil, err
			}
			name := *objectFields(&imageNames)[i]
			targets[name] = append(targets[name], referenceTarget{identity, location.Type, namespace})
		}
	}
	return targets, nil
}

// findObjectReferences looks for other records, in any bucket, that use the
// objects of images. A legacy key may be shared across buckets and columns and
// spelled in many ways, so records are found by object name, which all spellings
// have in common, and then compared by physical identity.
func findObjectReferences(db *gorm.DB, bucket models.Buckets, images []models.Image) (objectReferences, error) {
	references := objectReferences{used: map[string]bool{}, unclear: map[string]int{}}
	targets, err := referenceTargets(db, bucket, images)
	if err != nil {
		return references, err
	}
	var buckets []models.Buckets
	if err := db.Find(&buckets).Error; err != nil {
		return references, err
	}
	owners := make(map[int]models.Buckets, len(buckets))
	for _, owner := range buckets {
		owners[owner.Id] = owner
	}
	own := make(map[int]bool, len(images))
	for _, image := range images {
		own[image.Id] = true
	}

	check := func(record objectRecord) {
		owner, ok := owners[record.BucketID]
		if !ok || own[record.ID] || !namesObject(record.Key) {
			return
		}
		location := storage.BucketForImage(owner, models.Image{Storage: record.Storage})
		namespace, namespaceErr := storage.BucketNamespace(location)
		if namespaceErr != nil && !storage.SameFamily(owner.Type, location.Type) {
			// The bucket has no configuration for the record's storage type, so
			// the record names no object.
			return
		}
		identity, identityErr := namespace.Identity(record.Key)
		for _, target := range targets[record.Name] {
			switch {
			case !storage.SameFamily(target.storageType, location.Type):
			case namespaceErr != nil:
				references.unclear[target.identity] = record.ID
			case !target.namespace.Overlaps(namespace):
			case identityErr != nil:
				references.unclear[target.identity] = record.ID
			case identity == target.identity:
				references.used[identity] = true
			}
		}
	}
	for names := range slices.Chunk(slices.Sorted(maps.Keys(targets)), objectNameChunkSize) {
		for _, column := range database.ObjectColumns() {
			if err := eachRecordNamed(db, column, names, check); err != nil {
				return references, err
			}
		}
	}
	return references, nil
}

type objectRecord struct {
	ID       int
	BucketID int
	Storage  string
	Key      string
	Name     string
}

// eachRecordNamed streams the records whose object in column has one of names.
// Legacy uploads and imports can give thousands of records the same file name.
// A bucket condition could make the planner scan a whole bucket instead of using
// the selective name index, so callers filter buckets themselves.
func eachRecordNamed(db *gorm.DB, column string, names []string, visit func(objectRecord)) error {
	name := database.ObjectNameSQL(column)
	rows, err := db.Model(&models.Image{}).
		Select("id, bucket_id, storage, "+column+" AS key, "+name+" AS name").
		Where(name+" IN ?", names).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var record objectRecord
		if err := db.ScanRows(rows, &record); err != nil {
			return err
		}
		visit(record)
	}
	return rows.Err()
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
	// The main object goes last, so that a deletion that fails before it leaves an
	// image that can still be opened.
	for _, key := range slices.Backward(objects) {
		err := storage.DeleteIdempotent(ctx, store, *key)
		// Thumbnails and posters are derived from the main object, and a restored
		// backup can lack all of them, so only the main object needs proof.
		if key != &image.Url && errors.Is(err, storageobject.ErrAbsenceUnproven) {
			continue
		}
		if err != nil {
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
