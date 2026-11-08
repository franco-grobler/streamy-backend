package api_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
)

// openEnum is a string schema whose known values are listed in
// x-extensible-enum rather than enum, so that a client generated from it
// accepts a value added after it was built.
type openEnum struct {
	Type  string   `yaml:"type"`
	Enum  []string `yaml:"enum"`
	Known []string `yaml:"x-extensible-enum"`
}

// The specification lists the kinds as an open set, so no generated constant
// holds them. models.Kinds is what the server writes, and all the schema's
// check constraint admits, so it must be exactly the set the specification
// documents: a kind added to one and not the other fails here.
func TestSpecificationListsEveryKind(t *testing.T) {
	raw, err := os.ReadFile("openapi/components/schemas/NotificationKind.yaml")
	require.NoError(t, err)

	var kind openEnum
	require.NoError(t, yaml.Unmarshal(raw, &kind))

	assert.Equal(t, "string", kind.Type)
	assert.Empty(t, kind.Enum, "a closed enum fails a client on a kind it does not know")

	want := make([]string, len(models.Kinds))
	for i, k := range models.Kinds {
		want[i] = string(k)
	}
	assert.Equal(t, want, kind.Known)
}
