// Package schemas adds base schemas for the models.
package schemas

// Model Basic database model with an ID field.
type Model struct {
	ID uint64 `json:"id"`
}
