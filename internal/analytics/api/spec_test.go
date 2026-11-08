package api_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
)

// openEnum is a string schema whose known values are listed in
// x-extensible-enum rather than enum, so that a client generated from it
// accepts a value added after it was built.
type openEnum struct {
	Type  string   `yaml:"type"`
	Enum  []string `yaml:"enum"`
	Known []string `yaml:"x-extensible-enum"`
}

func readSchema(t *testing.T, name string, into any) {
	t.Helper()

	raw, err := os.ReadFile("openapi/components/schemas/" + name)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, into))
}

// The specification lists the traffic sources as an open set, so no
// generated constant holds them. models.TrafficSources are the sources the
// rollup attributes views to, so they must be exactly the set the
// specification documents.
func TestSpecificationListsEveryTrafficSource(t *testing.T) {
	var report struct {
		Properties struct {
			Items struct {
				Items struct {
					Properties struct {
						Source openEnum `yaml:"source"`
					} `yaml:"properties"`
				} `yaml:"items"`
			} `yaml:"items"`
		} `yaml:"properties"`
	}
	readSchema(t, "TrafficSources.yaml", &report)
	source := report.Properties.Items.Items.Properties.Source

	assert.Equal(t, "string", source.Type)
	assert.Empty(t, source.Enum, "a closed enum fails a client on a source it does not know")

	want := make([]string, len(models.TrafficSources))
	for i, s := range models.TrafficSources {
		want[i] = string(s)
	}
	assert.Equal(t, want, source.Known)
}

// A view is attributed to the surface of the click that led to it, so a
// surface a beacon may carry that is not a known source would reach the
// report undocumented.
func TestEveryBeaconSurfaceIsATrafficSource(t *testing.T) {
	var beacon struct {
		Properties struct {
			Surface openEnum `yaml:"surface"`
		} `yaml:"properties"`
	}
	readSchema(t, "Beacon.yaml", &beacon)

	require.NotEmpty(t, beacon.Properties.Surface.Enum, "a beacon's surface is a closed set")
	for _, surface := range beacon.Properties.Surface.Enum {
		assert.Contains(t, models.TrafficSources, models.TrafficSource(surface))
	}
}
