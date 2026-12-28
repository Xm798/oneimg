package database

import (
	"errors"
	"math"

	"gorm.io/gorm"
	"oneimg/backend/models"
)

func ReserveUsage(tx *gorm.DB, bucketID int, amount int64) (bool, error) {
	if amount < 0 {
		return false, errors.New("storage size out of range")
	}
	result := tx.Model(&models.Buckets{}).
		Where("id = ? AND usage >= 0 AND usage <= ? AND (capacity = 0 OR capacity - usage >= ?)", bucketID, math.MaxInt64-amount, amount).
		UpdateColumn("usage", gorm.Expr("usage + ?", amount))
	return result.RowsAffected == 1, result.Error
}

func StorageBytes(sizes ...int64) (int64, error) {
	var total int64
	for _, size := range sizes {
		if size < 0 || total > math.MaxInt64-size {
			return 0, errors.New("storage size out of range")
		}
		total += size
	}
	return total, nil
}
