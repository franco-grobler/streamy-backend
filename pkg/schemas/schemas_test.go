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

// Every identifier in every module's API refers to this schema rather than
// declaring `format: uuid` itself. The alias is what makes that worth doing: a
// regeneration that dropped the x-go-type annotation would map the format to
// openapi_types.UUID — github.com/google/uuid — and reintroduce as a direct
// dependency the package the standard library replaced. Asserting the alias
// holds fails that regeneration here rather than in a module nobody is looking
// at.
func TestUUIDAliasesTheStandardLibraryType(t *testing.T) {
	id := uuid.NewV7()

	var aliased schemas.UUID = id //nolint:staticcheck // The explicit type is what is under test.
	assert.Equal(t, id, aliased, "schemas.UUID must be an alias, not a distinct type")

	encoded, err := json.Marshal(struct {
		Ref schemas.UUID `json:"ref"`
	}{Ref: id})
	require.NoError(t, err)

	assert.JSONEq(t, `{"ref":"`+id.String()+`"}`, string(encoded),
		"a referenced identifier reaches the wire as a plain UUID string")
}
