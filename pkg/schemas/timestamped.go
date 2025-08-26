package schemas

import "time"

// TimeStampedModel extends Model to include timestamp fields.
type TimeStampedModel struct {
	Model
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"UpdatedAt"`
	DeletedAt time.Time `json:"DeletedAt"`
}
