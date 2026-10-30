// Package models contains base models for timestamped models.
package models

import "time"

// TimeStampedModel Adds timestamped fields to a model
type TimeStampedModel struct {
	Model
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"UpdatedAt"`
	DeletedAt time.Time `json:"DeletedAt"`
}
