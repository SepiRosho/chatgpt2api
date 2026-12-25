package repository

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MuseImageCount is how many images one Muse account generated on one day (ShanghaiDay, like the
// ChatGPT accounts' daily counter). AccountID is the sidecar's account id, "" when it isn't known.
type MuseImageCount struct {
	AccountID string `gorm:"size:64;primaryKey"`
	Day       string `gorm:"size:10;primaryKey"`
	Images    int    `gorm:"not null;default:0"`
}

func (MuseImageCount) TableName() string { return "muse_image_counts" }

// AddMuseImage counts one generated image.
func (r *Repository) AddMuseImage(ctx context.Context, accountID, day string) error {
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "account_id"}, {Name: "day"}},
		DoUpdates: clause.Assignments(map[string]any{"images": gorm.Expr("muse_image_counts.images + 1")}),
	}).Create(&MuseImageCount{AccountID: accountID, Day: day, Images: 1}).Error
}

// MuseImages returns the day's image count per Muse account id.
func (r *Repository) MuseImages(ctx context.Context, day string) (map[string]int, error) {
	var rows []MuseImageCount
	if err := r.db.WithContext(ctx).Where("day = ?", day).Find(&rows).Error; err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		counts[row.AccountID] = row.Images
	}
	return counts, nil
}
