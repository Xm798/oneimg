package database

import (
	"errors"
	"fmt"

	"oneimg/backend/models"

	"gorm.io/gorm"
)

// ObjectColumns lists the images columns that name stored objects.
func ObjectColumns() []string { return []string{"url", "thumbnail", "poster"} }

func objectNameIndex(column string) string { return "idx_images_" + column + "_name" }

// ObjectNameIndexes lists the expression indexes, which model tags cannot declare.
func ObjectNameIndexes() []string {
	var names []string
	for _, column := range ObjectColumns() {
		names = append(names, objectNameIndex(column))
	}
	return names
}

// ObjectNameSQL is the last path segment of a storage key that is neither empty
// nor ".", with "\" read as "/". Storage backends resolve keys by collapsing
// exactly these differences, so keys of the same object always share this name,
// however they are spelled. The text must match the index for it to be used.
func ObjectNameSQL(column string) string {
	// Enclosing and doubling the slashes gives every "." segment a "/./" of its
	// own, so that one pass removes them all.
	path := `rtrim(replace(replace(replace('/' || ` + column + ` || '/', '\', '/'), '/', '//'), '/./', ''), '/')`
	return `substr(` + path + `, length(rtrim(` + path + `, replace(` + path + `, '/', ''))) + 1)`
}

func createObjectNameIndexes(tx *gorm.DB) error {
	created := false
	for _, column := range ObjectColumns() {
		name := objectNameIndex(column)
		if tx.Migrator().HasIndex(&models.Image{}, name) {
			continue
		}
		if err := tx.Exec("CREATE INDEX " + name + " ON images ((" + ObjectNameSQL(column) + "))").Error; err != nil {
			return fmt.Errorf("cannot create index %s (%s)", name, ErrorCode(err))
		}
		created = true
	}
	if created && tx.Dialector.Name() == "postgres" {
		// PostgreSQL has no statistics for a new expression and would prefer
		// sequential scans until autovacuum gets to the table.
		if err := tx.Exec("ANALYZE images").Error; err != nil {
			return errors.New("cannot analyze images")
		}
	}
	return nil
}
