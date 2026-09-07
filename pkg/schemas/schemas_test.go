package schemas_test

import (
	"encoding/json"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

// The identifier a client queries by has to reach the wire as a plain UUID
// string under "id". The Go type comes from an x-go-type annotation in
// pkg/schemas/openapi.yaml; regenerating without it would silently produce a
// different type, and pull back the dependency the standard library replaced.
func TestTimeStampedModelExposesItsID(t *testing.T) {
	id := uuid.NewV7()
	stamp := time.Date(2026, time.September, 7, 8, 0, 0, 0, time.UTC)

	encoded, err := json.Marshal(schemas.TimeStampedModel{
		ID:        id,
		CreatedAt: stamp,
		UpdatedAt: stamp,
	})
	require.NoError(t, err)

	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))

	assert.Equal(t, id.String(), fields["id"])
	assert.NotContains(t, fields, "deletedAt", "an unset deletion time is omitted")

	var decoded schemas.TimeStampedModel
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, id, decoded.ID, "the identifier must survive a round trip")
}

// Model is the base the timestamped one composes, and carries the same field.
func TestModelExposesItsID(t *testing.T) {
	id := uuid.NewV7()

	encoded, err := json.Marshal(schemas.Model{ID: id})
	require.NoError(t, err)

	assert.JSONEq(t, `{"id":"`+id.String()+`"}`, string(encoded))
}
